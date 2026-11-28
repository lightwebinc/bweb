package host

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/lookup"

	"github.com/lightwebinc/bweb/siterec"
)

// Whois is what is known of a URL a node serves: what the node said of it
// (the site, the object's content hash and closure root), and what an
// engine's records say of the site (its owner, its bucket, the races open
// for it, the servers advertising it), with the deny entries that would
// refuse it. It is what a reporter or an operator's staff asks before a
// report or a refusal (1bsv-ops abuse-plan S1). The node's word is the
// node's: the engine's records are the site owner's and the servers' own.
type Whois struct {
	URL    string `json:"url"`
	Host   string `json:"host"`
	Status int    `json:"status,omitempty"`
	// From the node: the site it says it served, the object's content hash
	// (its ETag) and closure root.
	Site   string `json:"site,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	Root   string `json:"root,omitempty"`
	// From the engine: the site's latest token.
	Owner  string   `json:"owner,omitempty"`
	Bucket string   `json:"bucket,omitempty"`
	Hosts  []string `json:"hosts,omitempty"`
	Seq    uint64   `json:"seq,omitempty"`
	Token  string   `json:"token,omitempty"`
	// Named says whether the site's record names the URL's host.
	Named   bool          `json:"named"`
	Races   []WhoisRace   `json:"races,omitempty"`
	Servers []WhoisServer `json:"servers,omitempty"`
	Deny    []string      `json:"deny"`
	Notes   []string      `json:"notes,omitempty"`
}

// WhoisRace is an open race for the site: its terms and hosting output.
type WhoisRace struct {
	Terms    string `json:"terms"`
	Hosting  string `json:"hosting"`
	Satoshis uint64 `json:"satoshis"`
	K        uint64 `json:"k"`
	Term     uint64 `json:"term"`
}

// WhoisServer is a server advertising the site.
type WhoisServer struct {
	Host     string `json:"host"`
	URL      string `json:"url"`
	Location string `json:"location"`
	Country  string `json:"country"`
	Expiry   uint64 `json:"expiry"`
	Ad       string `json:"ad"`
}

// LookupURL asks the node at raw (a HEAD, no redirect followed) and, when
// engine is set, the engine, what is known of raw.
func LookupURL(ctx context.Context, client *http.Client, engine, raw string) (*Whois, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%q is not an http or https URL", raw)
	}
	w := &Whois{URL: raw, Host: strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")}
	hctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	req, err := http.NewRequestWithContext(hctx, http.MethodHead, raw, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	res, err := client.Do(req)
	cancel()
	if err != nil {
		w.Notes = append(w.Notes, "the node did not answer: "+err.Error())
	} else {
		res.Body.Close()
		w.Status = res.StatusCode
		w.Site = strings.ToLower(res.Header.Get("Bweb-Site"))
		if et := strings.Trim(res.Header.Get("Etag"), `"`); isHex32(strings.ToLower(et)) {
			w.SHA256 = strings.ToLower(et)
		}
		if r := strings.ToLower(res.Header.Get("Bweb-Root")); isHex32(r) {
			w.Root = r
		}
	}
	if engine != "" {
		w.fromEngine(ctx, engine)
	}
	w.deny()
	return w, nil
}

// fromEngine fills in what the engine's records say of the site.
func (w *Whois) fromEngine(ctx context.Context, engine string) {
	ask := func(q map[string]string) []lookup.Output {
		qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		answers, err := lookup.Query(qctx, nil, engine, lookup.Question{Service: siterec.LookupService, Query: q})
		if err != nil {
			w.Notes = append(w.Notes, fmt.Sprintf("the engine, asked for %s: %v", q["kind"], err))
			return nil
		}
		if len(answers) == 0 {
			return nil
		}
		return answers[0].Answer.Outputs
	}
	if w.Site == "" && net.ParseIP(w.Host) == nil {
		// The node named no site: the records that claim the URL's host.
		for _, o := range ask(map[string]string{"kind": "host", "host": w.Host}) {
			if tx, err := transaction.NewTransactionFromBEEF(o.Beef); err == nil {
				if rec, _, err := siterec.ReadSite(tx); err == nil {
					w.Site = hex.EncodeToString(rec.Site[:])
					w.Notes = append(w.Notes, "the site is the record that claims the host: the node named none")
					break
				}
			}
		}
	}
	if !isHex32(w.Site) {
		return
	}
	for _, o := range ask(map[string]string{"kind": "site", "site": w.Site}) {
		tx, err := transaction.NewTransactionFromBEEF(o.Beef)
		if err != nil {
			continue
		}
		rec, _, err := siterec.ReadSite(tx)
		if err != nil || hex.EncodeToString(rec.Site[:]) != w.Site {
			continue
		}
		w.Owner, w.Bucket, w.Hosts, w.Seq, w.Token = hex.EncodeToString(rec.Owner), rec.Bucket, rec.Hosts, rec.Seq, tx.TxID().String()
		for _, h := range rec.Hosts {
			w.Named = w.Named || strings.EqualFold(h, w.Host)
		}
	}
	for _, o := range ask(map[string]string{"kind": "terms", "site": w.Site}) {
		tx, err := transaction.NewTransactionFromBEEF(o.Beef)
		if err != nil {
			continue
		}
		if t, _, err := siterec.ReadTerms(tx); err == nil && hex.EncodeToString(t.Owner) == w.Owner {
			w.Races = append(w.Races, WhoisRace{Terms: tx.TxID().String(), Hosting: fmt.Sprintf("%s.%d", tx.TxID(), t.Vout), Satoshis: t.Satoshis, K: t.K, Term: t.Term})
		}
	}
	latest := map[string]WhoisServer{}
	for _, o := range ask(map[string]string{"kind": "ads", "site": w.Site}) {
		tx, err := transaction.NewTransactionFromBEEF(o.Beef)
		if err != nil {
			continue
		}
		ad, err := siterec.ReadAd(tx, o.OutputIndex)
		if err != nil || hex.EncodeToString(ad.Site[:]) != w.Site {
			continue
		}
		s := WhoisServer{Host: hex.EncodeToString(ad.Host), URL: ad.URL, Location: ad.Location, Country: ad.Country, Expiry: ad.Expiry,
			Ad: fmt.Sprintf("%s.%d", tx.TxID(), o.OutputIndex)}
		if cur, ok := latest[s.Host]; !ok || s.Expiry > cur.Expiry {
			latest[s.Host] = s
		}
	}
	for _, s := range latest {
		w.Servers = append(w.Servers, s)
	}
	sort.Slice(w.Servers, func(i, j int) bool { return w.Servers[i].Host < w.Servers[j].Host })
}

// deny is the deny entries that would refuse the URL, narrowest first.
func (w *Whois) deny() {
	w.Deny = []string{}
	if w.Root != "" {
		w.Deny = append(w.Deny, "root:"+w.Root)
	}
	if w.SHA256 != "" {
		w.Deny = append(w.Deny, "sha256:"+w.SHA256)
	}
	if isHex32(w.Site) {
		w.Deny = append(w.Deny, "site:"+w.Site)
	}
	if w.Owner != "" {
		w.Deny = append(w.Deny, "owner:"+w.Owner)
	}
	if w.Host != "" && net.ParseIP(w.Host) == nil {
		w.Deny = append(w.Deny, "host:"+w.Host)
	}
}
