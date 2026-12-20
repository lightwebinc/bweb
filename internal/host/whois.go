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

	"github.com/lightwebinc/bcommon/hostset"
	"github.com/lightwebinc/bcommon/lookup"

	"github.com/lightwebinc/bweb/siterec"
)

// Whois is what is known of a URL a node serves: what the node said of it
// (the site, the object's content hash and closure root), and what an
// engine's records say of the site (its owner, its bucket, the races open
// for it, the servers advertising it), with the deny entries that would
// refuse it. It is what a reporter or an operator's staff asks before a
// report or a refusal. The node's word is the node's. The engine's records
// are read as it answers them, each site record held to its site id (the
// hash of its owner's key and first outpoint) and each race to the site and
// its owner, but their proofs are not checked: ask an engine you trust.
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
	Named bool `json:"named"`
	// NameHashes is how many names a version 2 record holds by hash
	// alone: Hosts is then empty, and Named still says whether the URL's
	// host is among them.
	NameHashes int           `json:"name_hashes,omitempty"`
	Races      []WhoisRace   `json:"races,omitempty"`
	Servers    []WhoisServer `json:"servers,omitempty"`
	Deny       []string      `json:"deny"`
	Notes      []string      `json:"notes,omitempty"`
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
		_ = res.Body.Close()
		w.Status = res.StatusCode
		if site := strings.ToLower(res.Header.Get("Bweb-Site")); isHex32(site) {
			w.Site = site
		} else if site != "" {
			w.Notes = append(w.Notes, "the node named a site that is not a site id")
		}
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
	w.Notes = append(w.Notes, "the engine's records are read as it answers them: their proofs are not checked here, so ask an engine you trust")
	hs := &hostset.Client{MaxBody: 8 << 20}
	ask := func(q map[string]string) []lookup.Output {
		qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		answers, err := lookup.Query(qctx, hs, engine, lookup.Question{Service: siterec.LookupService, Query: q})
		if err != nil {
			w.Notes = append(w.Notes, fmt.Sprintf("the engine, asked for %s: %v", q["kind"], err))
			return nil
		}
		if len(answers) == 0 {
			return nil
		}
		return answers[0].Answer.Outputs
	}
	// A site record holds together when its site id is the hash of its
	// owner's key and its chain's first outpoint: no record can name
	// another owner for this site.
	whole := func(rec *siterec.Site) bool {
		id := siterec.SiteID(rec.Owner, rec.OriginTxid, rec.OriginVout)
		return id == rec.Site
	}
	if w.Site == "" && net.ParseIP(w.Host) == nil {
		// The node named no site: the newest record that claims the URL's
		// host. A claim, not ownership.
		var best *siterec.Site
		for _, o := range ask(map[string]string{"kind": "host", "host": w.Host}) {
			tx, err := transaction.NewTransactionFromBEEF(o.Beef)
			if err != nil {
				continue
			}
			rec, _, err := siterec.ReadSite(tx)
			if err != nil || !whole(rec) || !rec.Answers(w.Host) {
				continue
			}
			if best == nil || rec.Seq > best.Seq {
				best = rec
			}
		}
		if best != nil {
			w.Site = hex.EncodeToString(best.Site[:])
			w.Notes = append(w.Notes, "the site is the newest record that claims the host, a claim and not ownership: the node named none")
		}
	}
	if !isHex32(w.Site) {
		return
	}
	var newest *siterec.Site
	for _, o := range ask(map[string]string{"kind": "site", "site": w.Site}) {
		tx, err := transaction.NewTransactionFromBEEF(o.Beef)
		if err != nil {
			continue
		}
		rec, _, err := siterec.ReadSite(tx)
		if err != nil || hex.EncodeToString(rec.Site[:]) != w.Site || !whole(rec) {
			continue
		}
		if newest == nil || rec.Seq > newest.Seq {
			newest, w.Token = rec, tx.TxID().String()
		}
	}
	if newest == nil {
		w.Notes = append(w.Notes, "the engine answered no record of the site")
		return
	}
	w.Owner, w.Bucket, w.Hosts, w.Seq = hex.EncodeToString(newest.Owner), newest.Bucket, newest.Hosts, newest.Seq
	w.Named = newest.Answers(w.Host)
	w.NameHashes = len(newest.Names)
	for _, o := range ask(map[string]string{"kind": "terms", "site": w.Site}) {
		tx, err := transaction.NewTransactionFromBEEF(o.Beef)
		if err != nil {
			continue
		}
		if t, _, err := siterec.ReadTerms(tx); err == nil && hex.EncodeToString(t.Site[:]) == w.Site && hex.EncodeToString(t.Owner) == w.Owner {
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
