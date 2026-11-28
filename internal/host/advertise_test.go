package host

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bcommon/mint"
	"github.com/lightwebinc/bcommon/nodeapi"
	"github.com/lightwebinc/bcommon/testchain"

	"github.com/lightwebinc/bweb/internal/web"
	"github.com/lightwebinc/bweb/siterec"
)

// engine stands in for the node's engine: it admits what it is sent on a
// site's topic with siterec's own rules against the test chain's headers,
// and answers the terms question as set.
type engine struct {
	t      *testing.T
	chain  *testchain.Chain
	mu     sync.Mutex
	terms  map[string]bool
	took   []string // "<topic> <txid>" of each submission admitted
	held   map[string]map[string]bool
	beefs  map[string][]string // by site: each advertisement held, base64
	tokens map[string]string   // by site: the latest token's BEEF, base64
	kinds  []siterec.Kind      // of each submission admitted
	// by site: the terms and the outcomes held, as beefs holds
	// advertisements; bucket is what ls_bstore answers, base64; first is
	// what ad-chain answers for an advertisement, when set.
	termBeefs map[string][]string
	outcomes  map[string][]string
	bucket    string
	first     map[string]string
	fail      bool
	// deaf answers a submission as an engine that admits nothing does.
	deaf bool
}

func (e *engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	switch r.URL.Path {
	case "/lookup":
		var q struct {
			Service string
			Query   struct{ Kind, Site, Ad string }
		}
		_ = json.Unmarshal(body, &q)
		outs := "[]"
		list := func(beefs []string) string {
			var items []string
			for _, b := range beefs {
				items = append(items, `{"beef":"`+b+`}`)
			}
			return "[" + strings.Join(items, ",") + "]"
		}
		if q.Service == "ls_bstore" {
			if e.bucket != "" {
				outs = `[{"beef":"` + e.bucket + `","outputIndex":0}]`
			}
			_, _ = io.WriteString(w, `{"type":"output-list","outputs":`+outs+`}`)
			return
		}
		if q.Query.Kind == "ad-chain" {
			res := "null"
			if f := e.first[q.Query.Ad]; f != "" {
				res = f
			}
			_, _ = io.WriteString(w, `{"type":"freeform","result":`+res+`}`)
			return
		}
		if q.Query.Kind == "terms" && e.terms[q.Query.Site] {
			outs = `[{"beef":"AA==","outputIndex":0}]`
		}
		if q.Query.Kind == "terms" && len(e.termBeefs[q.Query.Site]) > 0 {
			outs = list(e.termBeefs[q.Query.Site])
		}
		if q.Query.Kind == "outcomes" {
			outs = list(e.outcomes[q.Query.Site])
		}
		if q.Query.Kind == "site" && e.tokens[q.Query.Site] != "" {
			outs = `[{"beef":"` + e.tokens[q.Query.Site] + `","outputIndex":0}]`
		}
		if q.Query.Kind == "ads" {
			var items []string
			for _, b := range e.beefs[q.Query.Site] {
				items = append(items, `{"beef":"`+b+`}`)
			}
			outs = "[" + strings.Join(items, ",") + "]"
		}
		_, _ = io.WriteString(w, `{"type":"output-list","outputs":`+outs+`}`)
	case "/submit":
		if e.fail {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		topic := r.Header.Get("x-topics")
		if e.deaf {
			_, _ = io.WriteString(w, `{"`+topic+`":{"outputsToAdmit":[],"coinsToRetain":[]}}`)
			return
		}
		tx, err := transaction.NewTransactionFromBEEF(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		site, ok := siteOfTopic(tx, topic)
		if !ok {
			http.Error(w, "topic", http.StatusBadRequest)
			return
		}
		// The inputs the topic holds: an advertisement this one renews.
		var held []int
		for i, in := range tx.Inputs {
			if e.held[topic][in.SourceTXID.String()] {
				held = append(held, i)
			}
		}
		adm, err := siterec.Admit(r.Context(), body, held, siterec.Host{Site: site, Headers: e.chain, MaxBEEF: siterec.DefaultMaxBEEF})
		if err != nil {
			e.t.Errorf("the engine refused a submission on %s: %v", topic, err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if want := map[siterec.Kind]int{siterec.KindTerms: 2}[adm.Kind]; len(adm.Outputs) != max(want, 1) {
			e.t.Errorf("admitted %s %v", adm.Kind, adm.Outputs)
		}
		e.kinds = append(e.kinds, adm.Kind)
		if e.held[topic] == nil {
			e.held[topic] = map[string]bool{}
		}
		e.held[topic][tx.TxID().String()] = true
		e.took = append(e.took, topic+" "+tx.TxID().String())
		sx := hex.EncodeToString(site[:])
		entry := base64.StdEncoding.EncodeToString(body) + `","outputIndex":` + strconv.Itoa(adm.Outputs[0])
		switch adm.Kind {
		case siterec.KindSite:
			e.tokens[sx] = base64.StdEncoding.EncodeToString(body)
		case siterec.KindTerms:
			e.termBeefs[sx] = append(e.termBeefs[sx], base64.StdEncoding.EncodeToString(body)+`","outputIndex":`+strconv.Itoa(adm.TermsVout))
			e.terms[sx] = true
		case siterec.KindOutcome:
			e.outcomes[sx] = append(e.outcomes[sx], entry)
		default:
			e.beefs[sx] = append(e.beefs[sx], base64.StdEncoding.EncodeToString(body)+`","outputIndex":`+strconv.Itoa(adm.Outputs[0]))
		}
		_, _ = io.WriteString(w, `{"`+topic+`":{"outputsToAdmit":[`+strconv.Itoa(adm.Outputs[0])+`],"coinsToRetain":[]}}`)
	default:
		http.NotFound(w, r)
	}
}

type rig struct {
	t      *testing.T
	chain  *testchain.Chain
	eng    *engine
	engURL string
	cfg    web.HostConfig
	now    time.Time
	served []string
	logs   []string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	chain := testchain.New(700)
	srv := httptest.NewServer(chain)
	t.Cleanup(srv.Close)
	eng := &engine{t: t, chain: chain, terms: map[string]bool{}, held: map[string]map[string]bool{}, beefs: map[string][]string{}, tokens: map[string]string{},
		termBeefs: map[string][]string{}, outcomes: map[string][]string{}, first: map[string]string{}}
	esrv := httptest.NewServer(eng)
	t.Cleanup(esrv.Close)
	data := filepath.Join(t.TempDir(), "data")
	if _, err := Init(data); err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, chain: chain, eng: eng, engURL: esrv.URL, now: time.Unix(1_800_000_000, 0),
		cfg: web.HostConfig{Data: data, Network: "regtest", Chain: "asset:" + srv.URL, Settle: "arcade:" + srv.URL + "/arcade", Headers: srv.URL,
			URL: "https://node1.example.net", Location: "LAX", Country: "US", Subdivision: "US-CA",
			Advertise: "terms", TermSeconds: 86400, RenewBeforeSeconds: 21600}}
	// Coin for the wallet: mined to its address, matured, taken by a rescan.
	h := r.open()
	addr, err := h.Address()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := chain.Generate(3, addr); err != nil {
		t.Fatal(err)
	}
	if _, err := chain.Generate(testchain.Maturity, "mfWxJ45yp2SFn7UciZyNpvDKrzbhyfKrY8"); err != nil {
		t.Fatal(err)
	}
	if n, err := bwallet.Rescan(context.Background(), h.Wallet.Signer(), h.Wallet.Pool, &nodeapi.Asset{Base: srv.URL}, 700, chain.Height()); err != nil || n != 3 {
		t.Fatalf("rescan: %d %v", n, err)
	}
	h.Close()
	return r
}

func (r *rig) open() *Host {
	r.t.Helper()
	h, err := Open(r.cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	return h
}

// advertiser is a new advertiser over a newly opened host, as a start is.
func (r *rig) advertiser() (*Advertiser, *Host) {
	r.t.Helper()
	h := r.open()
	a, err := NewAdvertiser(context.Background(), h, r.cfg, r.engURL, func() []string { return r.served })
	if err != nil {
		r.t.Fatal(err)
	}
	a.Now = func() time.Time { return r.now }
	a.Logf = func(f string, args ...any) { r.logs = append(r.logs, fmt.Sprintf(f, args...)) }
	a.Wait, a.Poll = 5*time.Second, 20*time.Millisecond
	return a, h
}

const (
	siteA = "5f1c3a9e0b7d42688f2e6a1c9d04b3e75a8c1f60e2d94b7a3c5e8f10926d4b7c"
	siteB = "a04e7c2b915d38f66b0a4e1d7c93f2585e1b6d40c8a72f39d15e0b84c6a9f3e2"
)

func (r *rig) took() []string {
	r.eng.mu.Lock()
	defer r.eng.mu.Unlock()
	return append([]string(nil), r.eng.took...)
}

// The whole life of an advertisement against a chain that checks scripts
// and an engine that applies the admission rules: not minted without
// terms, minted and published with them, left alone while it is fresh,
// renewed before it expires by a successor that spends it, renewed when
// the configuration changes, and not renewed for a site no longer served.
func TestAdvertise(t *testing.T) {
	r := newRig(t)
	a, h := r.advertiser()
	defer h.Close()
	ctx := context.Background()
	r.served = []string{siteA}

	a.Pass(ctx)
	if len(a.Ads()) != 0 || len(r.took()) != 0 {
		t.Fatalf("advertised without terms: %v", a.Ads())
	}

	r.eng.terms[siteA] = true
	before, _ := h.Balance()
	a.Pass(ctx)
	ad, ok := a.Ads()[siteA]
	if !ok || ad.BumpHex == "" || !ad.Published || ad.Coin != nil || ad.Expiry != uint64(r.now.Unix())+86400 {
		t.Fatalf("after a pass with terms: %+v (logs %v)", ad, r.logs)
	}
	if got := r.took(); len(got) != 1 || got[0] != siteTopic(siteA)+" "+ad.Txid {
		t.Fatalf("published %v", got)
	}
	// What the chain mined says what the configuration says, under the
	// host's key.
	rec := adOnChain(t, r.chain, ad.Txid)
	if hex.EncodeToString(rec.Host) != h.Identity() || rec.URL != "https://node1.example.net" || rec.Location != "LAX" || rec.Country != "US" || rec.Subdivision != "US-CA" || hex.EncodeToString(rec.Site[:]) != siteA {
		t.Fatalf("on chain: %+v", rec)
	}
	// The fee coin came back as change: the same number of coins.
	if after, _ := h.Balance(); after != before {
		t.Fatalf("wallet outputs %d, were %d", after, before)
	}

	// Fresh: nothing more, pass after pass.
	a.Pass(ctx)
	r.now = r.now.Add(86400*time.Second - 21601*time.Second)
	a.Pass(ctx)
	if got := a.Ads()[siteA]; got.Txid != ad.Txid || len(r.took()) != 1 {
		t.Fatalf("renewed while fresh: %+v", got)
	}

	// Inside the renewal margin: a successor that spends it.
	r.now = r.now.Add(2 * time.Second)
	a.Pass(ctx)
	ad2 := a.Ads()[siteA]
	if ad2.Txid == ad.Txid || !ad2.Published || ad2.Expiry != uint64(r.now.Unix())+86400 || ad2.Renews != nil {
		t.Fatalf("not renewed: %+v (logs %v)", ad2, r.logs)
	}
	if tx := r.chain.Tx(ad2.Txid); tx == nil || tx.Inputs[0].SourceTXID.String() != ad.Txid || tx.Inputs[0].SourceTxOutIndex != 0 {
		t.Fatal("the renewal does not spend the advertisement it renews")
	}

	// The node moves: renewed at once, saying the new place.
	a.cfg.URL, a.cfg.Location = "https://node1.example.org", "SFO"
	a.Pass(ctx)
	ad3 := a.Ads()[siteA]
	if ad3.Txid == ad2.Txid || adOnChain(t, r.chain, ad3.Txid).URL != "https://node1.example.org" {
		t.Fatalf("not renewed for a new URL: %+v", ad3)
	}

	// A second site is advertised in a transaction of its own; the first,
	// no longer served, is left to run out.
	r.eng.terms[siteB] = true
	r.served = []string{siteB}
	r.now = r.now.Add(80000 * time.Second)
	a.Pass(ctx)
	ads := a.Ads()
	if ads[siteA].Txid != ad3.Txid || !ads[siteB].Published {
		t.Fatalf("after the served set changed: %+v", ads)
	}
	if got := r.took(); len(got) != 4 || !strings.HasPrefix(got[3], siteTopic(siteB)+" ") {
		t.Fatalf("published %v", got)
	}
	r.unspent(h)
}

// unspent fails when the wallet holds a coin the chain shows spent.
func (r *rig) unspent(h *Host) {
	r.t.Helper()
	for _, o := range h.Wallet.Pool.Outputs() {
		by, err := h.View.Chain.Spender(context.Background(), o.TxID, o.Vout)
		// A spender that never mined (a dropped transaction of ours) is none.
		if err != nil || (by != "" && r.chain.Mined(by)) {
			r.t.Fatalf("the wallet holds %s:%d, which the chain shows spent by %q (%v)", o.TxID, o.Vout, by, err)
		}
	}
}

// A renewal the network refuses, because the advertisement it renews was
// spent some other way, is dropped: its coin returns to the wallet, the
// site's advertisement is forgotten, and the next pass mints afresh. The
// same when the refusal meets a new process.
func TestAdvertiseRefused(t *testing.T) {
	for _, restart := range []bool{false, true} {
		r := newRig(t)
		r.cfg.Advertise = "always"
		r.served = []string{siteA}
		ctx := context.Background()
		a, h := r.advertiser()
		a.Pass(ctx)
		ad := a.Ads()[siteA]
		if !ad.Published {
			t.Fatalf("%+v", ad)
		}
		coins, _ := h.Balance()
		r.now = r.now.Add(80000 * time.Second)
		if restart {
			// The settlement leg is down: the renewal reaches the state and
			// not the network, and the process stops.
			h.Close()
			good := r.cfg.Settle
			r.cfg.Settle = "arcade:http://127.0.0.1:1"
			a, h = r.advertiser()
			a.Wait = 200 * time.Millisecond
			a.Pass(ctx)
			if p := a.Ads()[siteA]; p.Renews == nil || p.Coin == nil || p.BumpHex != "" {
				t.Fatalf("restart %t: no pending renewal: %+v (logs %v)", restart, p, r.logs)
			}
			h.Close()
			r.cfg.Settle = good
			a, h = r.advertiser()
		}
		// Spent by a transaction that mined: one of the host's own key,
		// from another copy of its wallet, say.
		other := r.spendAd(h, ad)
		a.Pass(ctx)
		if got, held := a.Ads()[siteA]; held && got.Renews != nil {
			t.Fatalf("restart %t: the refused renewal is still pending: %+v (logs %v)", restart, got, r.logs)
		}
		if after, _ := h.Balance(); after != coins {
			t.Fatalf("restart %t: wallet outputs %d, were %d: the refused renewal's coin was not returned (logs %v)", restart, after, coins, r.logs)
		}
		r.unspent(h)
		// Afresh: an advertisement that renews nothing.
		_ = other
		a.Pass(ctx)
		fresh := a.Ads()[siteA]
		if !fresh.Published || fresh.Txid == ad.Txid {
			t.Fatalf("restart %t: not minted afresh: %+v (logs %v)", restart, fresh, r.logs)
		}
		if tx := r.chain.Tx(fresh.Txid); tx == nil || len(tx.Inputs) != 1 {
			t.Fatalf("restart %t: the fresh advertisement spends %d inputs", restart, len(tx.Inputs))
		}
		r.unspent(h)
		h.Close()
	}
}

// spendAd mines a transaction that spends ad's output under the host's key,
// and returns its txid.
func (r *rig) spendAd(h *Host, ad Ad) string {
	r.t.Helper()
	hold := r.chain.Waiting() > 0
	ctx := context.Background()
	ptx, err := transaction.NewTransactionFromHex(ad.RawHex)
	if err != nil {
		r.t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	tx.AddInputFromTx(ptx, ad.Vout, siterec.ServeDerivation.Unlocker(ctx, h.Wallet, h.Wallet.Originator))
	lock, _ := h.Wallet.Signer().FundScript()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: lock})
	if err := tx.Sign(); err != nil {
		r.t.Fatal(err)
	}
	r.chain.SetHold(false)
	if err := r.chain.Send(tx); err != nil {
		r.t.Fatalf("spending the advertisement: %v", err)
	}
	r.chain.Mine()
	if !r.chain.Mined(tx.TxID().String()) {
		r.t.Fatalf("the spend did not mine (hold was %t)", hold)
	}
	return tx.TxID().String()
}

// An engine that admits nothing and does not list the advertisement has
// not taken it: it stays unpublished and is offered again. One that lists
// it has.
func TestAdvertiseEngineAdmitsNothing(t *testing.T) {
	r := newRig(t)
	r.cfg.Advertise = "always"
	r.served = []string{siteA}
	ctx := context.Background()
	r.eng.deaf = true
	a, h := r.advertiser()
	defer h.Close()
	a.Pass(ctx)
	ad := a.Ads()[siteA]
	if ad.BumpHex == "" || ad.Published {
		t.Fatalf("with an engine that admits nothing: %+v", ad)
	}
	if !strings.Contains(strings.Join(r.logs, "\n"), "BWEB_SITES") {
		t.Fatalf("the operator was not told: %v", r.logs)
	}
	r.eng.deaf = false
	a.Pass(ctx)
	if got := a.Ads()[siteA]; got.Txid != ad.Txid || !got.Published {
		t.Fatalf("once the engine takes it: %+v", got)
	}
	// Offered again to an engine that holds it: it admits nothing, lists
	// it, and that is published.
	a.st.Ads[siteA].Published = false
	r.eng.deaf = true
	a.Pass(ctx)
	if got := a.Ads()[siteA]; !got.Published {
		t.Fatalf("an engine that holds it already: %+v", got)
	}
}

// "always" advertises a served site that has no terms.
func TestAdvertiseAlways(t *testing.T) {
	r := newRig(t)
	r.cfg.Advertise = "always"
	a, h := r.advertiser()
	defer h.Close()
	r.served = []string{siteA}
	a.Pass(context.Background())
	if ad := a.Ads()[siteA]; !ad.Published {
		t.Fatalf("%+v (logs %v)", ad, r.logs)
	}
}

// A stop at any point is finished by the next start: an advertisement
// written to the state and never sent, one sent and not yet mined, and one
// mined and not yet published.
func TestAdvertiseResumes(t *testing.T) {
	r := newRig(t)
	r.cfg.Advertise = "always"
	r.served = []string{siteA}
	ctx := context.Background()

	// Mined, the engine down: held unpublished, published by a later pass
	// of a new process.
	r.eng.fail = true
	a, h := r.advertiser()
	a.Pass(ctx)
	ad := a.Ads()[siteA]
	if ad.BumpHex == "" || ad.Published {
		t.Fatalf("with the engine down: %+v", ad)
	}
	h.Close()
	r.eng.fail = false
	a, h = r.advertiser()
	a.Pass(ctx)
	if got := a.Ads()[siteA]; got.Txid != ad.Txid || !got.Published || len(r.took()) != 1 {
		t.Fatalf("after the engine came back: %+v %v", got, r.took())
	}
	coins, _ := h.Balance()

	// The chain holds what it is sent: the renewal is in the state with
	// its coin and what it renews, unmined, when the process stops.
	r.chain.SetHold(true)
	r.now = r.now.Add(80000 * time.Second)
	a.Wait = 300 * time.Millisecond
	a.Pass(ctx)
	pending := a.Ads()[siteA]
	if pending.Txid == ad.Txid || pending.BumpHex != "" || pending.Coin == nil || pending.Renews == nil || pending.Renews.Txid != ad.Txid {
		t.Fatalf("held by the chain: %+v", pending)
	}
	h.Close()

	// A new process: the same transaction is sent again, mines, its change
	// is taken and it is published. No second renewal is minted.
	r.chain.SetHold(false)
	r.chain.Mine()
	a, h = r.advertiser()
	defer h.Close()
	a.Pass(ctx)
	done := a.Ads()[siteA]
	if done.Txid != pending.Txid || done.BumpHex == "" || !done.Published || done.Coin != nil || done.Renews != nil {
		t.Fatalf("after the restart: %+v (logs %v)", done, r.logs)
	}
	if got := r.took(); len(got) != 2 || !strings.HasSuffix(got[1], pending.Txid) {
		t.Fatalf("published %v", got)
	}
	if after, _ := h.Balance(); after != coins {
		t.Fatalf("wallet outputs %d after the restart, were %d: the change or the coin was lost", after, coins)
	}
	a.Pass(ctx)
	if got := a.Ads()[siteA]; got.Txid != pending.Txid {
		t.Fatalf("minted again: %+v", got)
	}
}

// A wallet with no coin says where to pay, and mints nothing.
func TestAdvertiseNoCoin(t *testing.T) {
	r := newRig(t)
	r.cfg.Advertise = "always"
	a, h := r.advertiser()
	defer h.Close()
	for _, o := range h.Wallet.Pool.Outputs() {
		if _, err := h.Wallet.Pool.Remove(o); err != nil {
			t.Fatal(err)
		}
	}
	r.served = []string{siteA}
	var said []string
	a.Logf = func(f string, args ...any) {
		said = append(said, f+" "+strings.TrimSpace(strings.Join(strs(args), " ")))
	}
	a.Pass(context.Background())
	if len(a.Ads()) != 0 || len(said) == 0 || !strings.Contains(strings.Join(said, "\n"), "bweb fund") {
		t.Fatalf("%v %v", a.Ads(), said)
	}
}

func strs(args []any) []string {
	out := make([]string, len(args))
	for i, a := range args {
		if s, ok := a.(string); ok {
			out[i] = s
		}
	}
	return out
}

func adOnChain(t *testing.T, c *testchain.Chain, txid string) *siterec.Advertisement {
	t.Helper()
	tx := c.Tx(txid)
	if tx == nil {
		t.Fatalf("%s is not on the chain", txid)
	}
	fields := pushdropFields(t, tx.Outputs[0])
	rec, err := siterec.DecodeAdvertisement(fields[1])
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func pushdropFields(t *testing.T, o *transaction.TransactionOutput) [][]byte {
	t.Helper()
	to, ok := chaintoken.ReadOutput(o, 0, 2)
	if !ok {
		t.Fatal("output 0 is not a token output of two fields")
	}
	return to.Fields
}

// sites are n site ids, each its own.
func sites(n int) []string {
	out := make([]string, n)
	for i := range out {
		// Distinct in their leading digits: a topic carries the first 56.
		out[i] = fmt.Sprintf("%08x%056x", 0xb0b0_0000+i, 0)
	}
	return out
}

// Every advertisement due at one time shares a transaction: the first of
// several sites, their renewals (each spending the one it renews, in the
// order of the outputs), and a site added later beside them.
func TestAdvertiseBatch(t *testing.T) {
	r := newRig(t)
	r.cfg.Advertise = "always"
	all := sites(6)
	r.served = all[:5]
	ctx := context.Background()
	a, h := r.advertiser()
	defer h.Close()
	coins, _ := h.Balance()

	a.Pass(ctx)
	ads := a.Ads()
	first := ads[all[0]].Txid
	for i, s := range r.served {
		ad := ads[s]
		if ad.Txid != first || ad.Vout != uint32(i) || ad.BumpHex == "" || !ad.Published || ad.Coin != nil {
			t.Fatalf("site %d: %+v (logs %v)", i, ad, r.logs)
		}
	}
	tx := r.chain.Tx(first)
	if tx == nil || len(tx.Inputs) != 1 || len(tx.Outputs) != 6 {
		t.Fatalf("the first transaction: %d inputs, %d outputs", len(tx.Inputs), len(tx.Outputs))
	}
	got := r.took()
	if len(got) != 5 {
		t.Fatalf("published %v", got)
	}
	for i, s := range r.served {
		if got[i] != siteTopic(s)+" "+first {
			t.Fatalf("published %v", got)
		}
	}
	if after, _ := h.Balance(); after != coins {
		t.Fatalf("wallet outputs %d, were %d", after, coins)
	}

	// Inside the renewal margin, with a sixth site: one transaction that
	// spends the five it renews, then the coin.
	r.served = all
	r.now = r.now.Add(80000 * time.Second)
	a.Pass(ctx)
	ads = a.Ads()
	second := ads[all[0]].Txid
	if second == first {
		t.Fatalf("not renewed (logs %v)", r.logs)
	}
	tx = r.chain.Tx(second)
	if tx == nil || len(tx.Inputs) != 6 || len(tx.Outputs) != 7 {
		t.Fatalf("the renewal: %d inputs, %d outputs", len(tx.Inputs), len(tx.Outputs))
	}
	for i, s := range all {
		ad := ads[s]
		if ad.Txid != second || ad.Vout != uint32(i) || !ad.Published || ad.Renews != nil {
			t.Fatalf("site %d after the renewal: %+v (logs %v)", i, ad, r.logs)
		}
		if i < 5 && (tx.Inputs[i].SourceTXID.String() != first || tx.Inputs[i].SourceTxOutIndex != uint32(i)) {
			t.Fatalf("input %d does not spend the advertisement site %d renews", i, i)
		}
	}
	if len(r.took()) != 11 {
		t.Fatalf("published %v", r.took())
	}
	if after, _ := h.Balance(); after != coins {
		t.Fatalf("wallet outputs %d after the renewal, were %d", after, coins)
	}
	// Fresh: nothing more.
	a.Pass(ctx)
	if a.Ads()[all[3]].Txid != second || len(r.took()) != 11 {
		t.Fatal("minted again while fresh")
	}
	r.unspent(h)
}

// A renewal of several that the network refuses, because one of the
// advertisements it renews was spent some other way, is dropped whole: the
// coin returns, the others' advertisements stand, and the next pass renews
// them and mints that one afresh. The same when the refusal meets a new
// process.
func TestAdvertiseBatchRefused(t *testing.T) {
	for _, restart := range []bool{false, true} {
		r := newRig(t)
		r.cfg.Advertise = "always"
		r.served = sites(3)
		ctx := context.Background()
		a, h := r.advertiser()
		a.Pass(ctx)
		old := a.Ads()
		coins, _ := h.Balance()
		r.now = r.now.Add(80000 * time.Second)
		if restart {
			h.Close()
			good := r.cfg.Settle
			r.cfg.Settle = "arcade:http://127.0.0.1:1"
			a, h = r.advertiser()
			a.Wait = 200 * time.Millisecond
			a.Pass(ctx)
			for _, s := range r.served {
				if p := a.Ads()[s]; p.Renews == nil || p.Coin == nil || p.BumpHex != "" {
					t.Fatalf("restart: no pending renewal for %s: %+v (logs %v)", s, p, r.logs)
				}
			}
			h.Close()
			r.cfg.Settle = good
			a, h = r.advertiser()
		}
		r.spendAd(h, old[r.served[1]])
		a.Pass(ctx)
		ads := a.Ads()
		if _, held := ads[r.served[1]]; held {
			t.Fatalf("restart %t: the site whose advertisement was spent still holds one: %+v (logs %v)", restart, ads[r.served[1]], r.logs)
		}
		for _, i := range []int{0, 2} {
			if got := ads[r.served[i]]; got.Txid != old[r.served[i]].Txid || got.Renews != nil || got.BumpHex == "" {
				t.Fatalf("restart %t: site %d's advertisement does not stand: %+v (logs %v)", restart, i, got, r.logs)
			}
		}
		if after, _ := h.Balance(); after != coins {
			t.Fatalf("restart %t: wallet outputs %d, were %d: the refused renewal's coin was not returned (logs %v)", restart, after, coins, r.logs)
		}
		r.unspent(h)
		// The next pass: two renewed, one afresh, one transaction.
		a.Pass(ctx)
		ads = a.Ads()
		txid := ads[r.served[0]].Txid
		tx := r.chain.Tx(txid)
		if tx == nil || len(tx.Inputs) != 3 || txid == old[r.served[0]].Txid {
			t.Fatalf("restart %t: after the drop: %+v (logs %v)", restart, ads, r.logs)
		}
		for i, s := range r.served {
			if ad := ads[s]; ad.Txid != txid || ad.Vout != uint32(i) || !ad.Published {
				t.Fatalf("restart %t: site %d: %+v", restart, i, ad)
			}
		}
		r.unspent(h)
		h.Close()
	}
}

// A transaction of several advertisements that the process left unmined is
// finished by the next one: sent again, its change taken, each published
// once, nothing minted twice.
func TestAdvertiseBatchResumes(t *testing.T) {
	r := newRig(t)
	r.cfg.Advertise = "always"
	r.served = sites(4)
	ctx := context.Background()
	a, h := r.advertiser()
	coins, _ := h.Balance()
	r.chain.SetHold(true)
	a.Wait = 300 * time.Millisecond
	a.Pass(ctx)
	pending := a.Ads()
	for _, s := range r.served {
		if p := pending[s]; p.Txid != pending[r.served[0]].Txid || p.BumpHex != "" || p.Coin == nil {
			t.Fatalf("held by the chain: %+v", p)
		}
	}
	// A pass while it waits mints nothing more.
	a.Pass(ctx)
	if got := a.Ads()[r.served[2]]; got.Txid != pending[r.served[2]].Txid {
		t.Fatalf("minted again while unmined: %+v", got)
	}
	h.Close()
	r.chain.SetHold(false)
	r.chain.Mine()
	a, h = r.advertiser()
	defer h.Close()
	a.Pass(ctx)
	for i, s := range r.served {
		done := a.Ads()[s]
		if done.Txid != pending[s].Txid || done.Vout != uint32(i) || done.BumpHex == "" || !done.Published || done.Coin != nil {
			t.Fatalf("after the restart, site %d: %+v (logs %v)", i, done, r.logs)
		}
	}
	if len(r.took()) != 4 {
		t.Fatalf("published %v", r.took())
	}
	if after, _ := h.Balance(); after != coins {
		t.Fatalf("wallet outputs %d after the restart, were %d: the change or the coin was lost", after, coins)
	}
	r.unspent(h)
}

// A wallet whose coins cannot each pay for every advertisement due pays
// for as many as one coin covers, and for the rest with its next coin.
func TestAdvertiseBatchSmallCoins(t *testing.T) {
	r := newRig(t)
	r.cfg.Advertise = "always"
	r.served = sites(4)
	ctx := context.Background()
	a, h := r.advertiser()
	defer h.Close()
	// A rate at which a coin has room for two advertisements and not for
	// four: an advertisement adds some 260 bytes to the 1,000 a
	// transaction is allowed, and room is twice the fee.
	a.fees = mint.Fees{Rate: mint.Rate{Sats: testchain.CoinbaseValue / 3500, Bytes: 1}, Floor: 1, Dust: 1}
	a.Pass(ctx)
	ads := a.Ads()
	per := map[string]int{}
	for i, s := range r.served {
		ad, ok := ads[s]
		if !ok || !ad.Published {
			t.Fatalf("site %d not advertised: %+v (logs %v)", i, ad, r.logs)
		}
		per[ad.Txid]++
	}
	if len(per) != 2 {
		t.Fatalf("%d transaction(s) for four advertisements, want two of two: %v", len(per), per)
	}
	for txid, n := range per {
		if n != 2 {
			t.Fatalf("transaction %s carries %d", txid, n)
		}
	}
	r.unspent(h)
}

// A transaction that renews some sites and first advertises others, left
// unmined when the process stops, is rebuilt by the next one with each
// input's source in its place.
func TestAdvertiseBatchResumesMixed(t *testing.T) {
	r := newRig(t)
	r.cfg.Advertise = "always"
	all := sites(5)
	r.served = []string{all[0], all[2], all[4]}
	ctx := context.Background()
	a, h := r.advertiser()
	a.Pass(ctx)
	coins, _ := h.Balance()
	h.Close()

	// Two more sites, sorted between the three; the settlement leg down.
	r.served = all
	r.now = r.now.Add(80000 * time.Second)
	good := r.cfg.Settle
	r.cfg.Settle = "arcade:http://127.0.0.1:1"
	a, h = r.advertiser()
	a.Wait = 200 * time.Millisecond
	a.Pass(ctx)
	pending := a.Ads()
	for i, s := range all {
		p := pending[s]
		if p.BumpHex != "" || p.Coin == nil || p.Vout != uint32(i) || (p.Renews == nil) != (i%2 == 1) {
			t.Fatalf("site %d pending: %+v (logs %v)", i, p, r.logs)
		}
	}
	h.Close()
	r.cfg.Settle = good
	a, h = r.advertiser()
	defer h.Close()
	a.Pass(ctx)
	txid := pending[all[0]].Txid
	tx := r.chain.Tx(txid)
	if tx == nil || len(tx.Inputs) != 4 || len(tx.Outputs) != 6 {
		t.Fatalf("after the restart the transaction is not on the chain as built (logs %v)", r.logs)
	}
	for i, s := range all {
		if ad := a.Ads()[s]; ad.Txid != txid || ad.BumpHex == "" || !ad.Published || ad.Coin != nil || ad.Renews != nil {
			t.Fatalf("site %d after the restart: %+v (logs %v)", i, ad, r.logs)
		}
	}
	if after, _ := h.Balance(); after != coins {
		t.Fatalf("wallet outputs %d, were %d", after, coins)
	}
	r.unspent(h)
}

// A refused renewal of several, one of whose advertisements is spent by a
// transaction not yet mined: the chain cannot say yet what became of that
// one, so its site waits; the other sites' advertisements stand at once
// and are renewed at the next pass without it. When the spend mines, the
// site that waited is advertised afresh.
func TestAdvertiseBatchRefusedOneUnknown(t *testing.T) {
	r := newRig(t)
	r.cfg.Advertise = "always"
	r.served = sites(3)
	ctx := context.Background()
	a, h := r.advertiser()
	defer h.Close()
	a.Pass(ctx)
	old := a.Ads()
	r.now = r.now.Add(80000 * time.Second)

	// The middle site's advertisement is spent by a transaction the chain
	// holds unmined.
	r.chain.SetHold(true)
	ptx, err := transaction.NewTransactionFromHex(old[r.served[1]].RawHex)
	if err != nil {
		t.Fatal(err)
	}
	spend := transaction.NewTransaction()
	spend.AddInputFromTx(ptx, old[r.served[1]].Vout, siterec.ServeDerivation.Unlocker(ctx, h.Wallet, h.Wallet.Originator))
	lock, _ := h.Wallet.Signer().FundScript()
	spend.AddOutput(&transaction.TransactionOutput{Satoshis: 0, LockingScript: lock})
	if err := spend.Sign(); err != nil {
		t.Fatal(err)
	}
	if err := r.chain.Send(spend); err != nil {
		t.Fatal(err)
	}
	a.Wait = 300 * time.Millisecond
	a.Pass(ctx)
	ads := a.Ads()
	if w := ads[r.served[1]]; w.Renews == nil || w.BumpHex != "" {
		t.Fatalf("the site the chain cannot answer for did not keep its place: %+v (logs %v)", w, r.logs)
	}
	for _, i := range []int{0, 2} {
		if got := ads[r.served[i]]; got.Txid != old[r.served[i]].Txid || got.Renews != nil {
			t.Fatalf("site %d waits with it: %+v (logs %v)", i, got, r.logs)
		}
	}
	// The next pass renews the two; the third still waits.
	a.Pass(ctx)
	ads = a.Ads()
	if ads[r.served[0]].Txid == old[r.served[0]].Txid || ads[r.served[0]].Txid != ads[r.served[2]].Txid {
		t.Fatalf("the two were not renewed together: %+v (logs %v)", ads, r.logs)
	}
	if w := ads[r.served[1]]; w.Renews == nil {
		t.Fatalf("the waiting site moved before the chain answered: %+v", w)
	}
	// The spend mines (with the two's renewal): the third is advertised
	// afresh, and everything settles.
	r.chain.SetHold(false)
	r.chain.Mine()
	for i := 0; i < 4; i++ {
		a.Pass(ctx)
	}
	ads = a.Ads()
	for i, s := range r.served {
		if ad := ads[s]; ad.BumpHex == "" || !ad.Published || ad.Renews != nil || ad.Coin != nil {
			t.Fatalf("site %d at the end: %+v (logs %v)", i, ad, r.logs)
		}
	}
	if tx := r.chain.Tx(ads[r.served[1]].Txid); tx == nil || len(tx.Inputs) != 1 {
		t.Fatalf("the site that waited was not advertised afresh")
	}
	r.unspent(h)
}

// With Submit set (an overlay bridge's facade), the advertisement is
// published there and not to the engine directly; the engine is still what
// it is asked about.
func TestAdvertiseSubmitElsewhere(t *testing.T) {
	r := newRig(t)
	a, h := r.advertiser()
	defer h.Close()
	ctx := context.Background()
	r.served = []string{siteA}
	r.eng.terms[siteA] = true
	target, _ := url.Parse(r.engURL)
	var hits atomic.Int32
	proxy := httputil.NewSingleHostReverseProxy(target)
	facade := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/submit" {
			hits.Add(1)
		}
		proxy.ServeHTTP(w, q)
	}))
	defer facade.Close()
	a.Submit = facade.URL
	a.Pass(ctx)
	ad, ok := a.Ads()[siteA]
	if !ok || !ad.Published {
		t.Fatalf("not published: %+v (logs %v)", ad, r.logs)
	}
	if hits.Load() != 1 {
		t.Fatalf("%d submissions through the facade, want 1", hits.Load())
	}
}

// siteOfTopic finds the site a submission's topic names: a topic carries
// only a prefix of the site id (siterec.TopicIDHex), and every bweb record
// carries the full id, so the id is the 32 bytes of an output whose topic
// is the one submitted to. A test engine's shortcut: a real one is told
// its sites.
func siteOfTopic(tx *transaction.Transaction, topic string) ([32]byte, bool) {
	for _, o := range tx.Outputs {
		if o.LockingScript == nil {
			continue
		}
		b := []byte(*o.LockingScript)
		for i := 0; i+32 <= len(b); i++ {
			if c := [32]byte(b[i : i+32]); siterec.Topic(c) == topic {
				return c, true
			}
		}
	}
	return [32]byte{}, false
}

// A published advertisement its engine no longer lists (the engine lost
// its state, or the site's topic changed) is published again after a
// restart, not left until its renewal; one the engine lists is not.
func TestAdvertiseRepublishesWhatTheEngineLost(t *testing.T) {
	r := newRig(t)
	a, h := r.advertiser()
	ctx := context.Background()
	r.served = []string{siteA}
	r.eng.terms[siteA] = true
	a.Pass(ctx)
	ad, ok := a.Ads()[siteA]
	if !ok || !ad.Published || len(r.took()) != 1 {
		t.Fatalf("first pass: %+v %v", ad, r.took())
	}
	h.Close()
	a2, h2 := r.advertiser() // a restart, the engine still holding it
	a2.Pass(ctx)
	if n := len(r.took()); n != 1 {
		t.Fatalf("republished what the engine lists: %d submissions", n)
	}
	h2.Close()
	r.eng.beefs[siteA] = nil // the engine lost it
	a3, h3 := r.advertiser()
	defer h3.Close()
	a3.Pass(ctx)
	if got := r.took(); len(got) != 2 || got[1] != siteTopic(siteA)+" "+ad.Txid {
		t.Fatalf("not published again: %v (logs %v)", got, r.logs)
	}
	a3.Pass(ctx)
	if n := len(r.took()); n != 2 {
		t.Fatalf("published again on a later pass: %d", n)
	}
}

// At a start, an advertisement past its expiry is left alone: it is no
// candidate anywhere, so it is not checked at the engine or published
// again, for a site no longer served as for one served.
func TestAdvertiseLeavesExpired(t *testing.T) {
	r := newRig(t)
	r.eng.terms[siteA] = true
	r.served = []string{siteA}
	a, h := r.advertiser()
	defer h.Close()
	a.Pass(context.Background())
	if ad := a.Ads()[siteA]; !ad.Published {
		t.Fatalf("not advertised: %+v", ad)
	}
	// Stopped, the site dropped and the engine's state lost; started again
	// after the advertisement ran out.
	h.Close()
	r.served = nil
	r.eng.mu.Lock()
	r.eng.beefs[siteA], r.eng.held = nil, map[string]map[string]bool{}
	r.eng.mu.Unlock()
	r.now = r.now.Add(48 * time.Hour)
	took := len(r.took())
	a, h = r.advertiser()
	a.Pass(context.Background())
	if len(r.took()) != took || strings.Contains(strings.Join(r.logs, "\n"), "publishing it again") {
		t.Fatalf("an expired advertisement was published again: %v", r.logs)
	}
}
