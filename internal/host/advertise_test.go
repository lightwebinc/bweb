package host

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bcommon/nodeapi"
	"github.com/lightwebinc/bcommon/testchain"

	"github.com/lightwebinc/bweb/internal/web"
	"github.com/lightwebinc/bweb/siterec"
)

// engine stands in for the node's engine: it admits what it is sent on a
// site's topic with siterec's own rules against the test chain's headers,
// and answers the terms question as set.
type engine struct {
	t     *testing.T
	chain *testchain.Chain
	mu    sync.Mutex
	terms map[string]bool
	took  []string // "<topic> <txid>" of each submission admitted
	held  map[string]map[string]bool
	fail  bool
}

func (e *engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	switch r.URL.Path {
	case "/lookup":
		var q struct {
			Query struct{ Kind, Site string }
		}
		_ = json.Unmarshal(body, &q)
		outs := "[]"
		if q.Query.Kind == "terms" && e.terms[q.Query.Site] {
			outs = `[{"beef":"AA==","outputIndex":0}]`
		}
		_, _ = io.WriteString(w, `{"type":"output-list","outputs":`+outs+`}`)
	case "/submit":
		if e.fail {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		topic := r.Header.Get("x-topics")
		site, ok := siterec.TopicSite(topic)
		if !ok {
			http.Error(w, "topic", http.StatusBadRequest)
			return
		}
		tx, err := transaction.NewTransactionFromBEEF(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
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
		if adm.Kind != siterec.KindAds || len(adm.Outputs) != 1 {
			e.t.Errorf("admitted %s %v", adm.Kind, adm.Outputs)
		}
		if e.held[topic] == nil {
			e.held[topic] = map[string]bool{}
		}
		e.held[topic][tx.TxID().String()] = true
		e.took = append(e.took, topic+" "+tx.TxID().String())
		_, _ = io.WriteString(w, `{"`+topic+`":{"outputsToAdmit":[0],"coinsToRetain":[]}}`)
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
	eng := &engine{t: t, chain: chain, terms: map[string]bool{}, held: map[string]map[string]bool{}}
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
	a.Logf = func(f string, args ...any) { r.logs = append(r.logs, f) }
	a.payer.Timeout = 5 * time.Second
	a.payer.Poll = 20 * time.Millisecond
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
	if got := r.took(); len(got) != 1 || got[0] != "tm_bweb_"+siteA+" "+ad.Txid {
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
	if got := r.took(); len(got) != 4 || !strings.HasPrefix(got[3], "tm_bweb_"+siteB+" ") {
		t.Fatalf("published %v", got)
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
	a.payer.Timeout = 300 * time.Millisecond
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
