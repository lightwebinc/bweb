package host

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/funding"
	"github.com/lightwebinc/bcommon/mint"
	"github.com/lightwebinc/bcommon/nodeapi"
	"github.com/lightwebinc/bcommon/testchain"
	"github.com/lightwebinc/bstore/storerec"

	"github.com/lightwebinc/bweb/challenge"
	"github.com/lightwebinc/bweb/internal/web"
	"github.com/lightwebinc/bweb/siterec"
)

// content is a site's objects, by key.
type content map[string][]byte

func etagOf(b []byte) string {
	h := sha256.Sum256(b)
	return `"` + hex.EncodeToString(h[:8]) + `"`
}

// siteContent is a small site with one object large enough to be sampled
// by range.
func siteContent() content {
	big := make([]byte, 7<<20) // above a challenge's 4 MiB whole read
	for i := range big {
		big[i] = byte(i*7 + i>>11)
	}
	return content{"index.html": []byte("<h1>home</h1>"), "404.html": []byte("<h1>not here</h1>"), "css/site.css": []byte("body{}"),
		"js/app.js": []byte("console.log(1)"), "about/index.html": []byte("<h1>about</h1>"), "media/film.bin": big}
}

// store is the publisher's store over content: a Reference that pages two
// keys at a time and answers one byte range.
type store struct {
	objs     content
	fail     bool
	bad      map[string]bool // keys listed and not served
	failOnce map[string]int  // keys whose next reads fail, so many times
}

func (s *store) List(_ context.Context, _, after string) ([]web.Object, bool, error) {
	if s.fail {
		return nil, false, errors.New("store down")
	}
	var keys []string
	for k := range s.objs {
		if k > after {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	more := len(keys) > 2
	if more {
		keys = keys[:2]
	}
	var out []web.Object
	for _, k := range keys {
		out = append(out, web.Object{Key: k, ETag: etagOf(s.objs[k]), Size: uint64(len(s.objs[k]))})
	}
	return out, more, nil
}

func (s *store) Read(_ context.Context, _, key string, head bool, cond http.Header) (*web.Answer, error) {
	if s.fail || s.bad[key] {
		return nil, errors.New("store down")
	}
	if s.failOnce[key] > 0 {
		s.failOnce[key]--
		return nil, errors.New("store down for a moment")
	}
	b, ok := s.objs[key]
	if !ok {
		return &web.Answer{Status: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	a := &web.Answer{Status: http.StatusOK, Header: http.Header{}}
	a.Header.Set("ETag", etagOf(b))
	if rng := cond.Get("Range"); rng != "" {
		var from, to int
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &from, &to); err != nil || from > to || to >= len(b) {
			return nil, fmt.Errorf("range %q", rng)
		}
		b, a.Status = b[from:to+1], http.StatusPartialContent
	}
	a.Header.Set("Content-Length", fmt.Sprint(len(b)))
	if head {
		b = nil
	}
	a.Body = io.NopCloser(bytes.NewReader(b))
	return a, nil
}

// server is a web server over content, as bweb answers a site: the index
// document at a directory path, the error document with 404 for a key it
// does not hold. Its faults are set by the fields.
type server struct {
	objs    content
	wrong   bool          // every body's first byte is flipped
	noETag  bool          // answers a validator of its own
	delay   time.Duration // before the first byte
	plain   bool          // answers 404 with no error document
	wantHos string
	hits    int
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.hits++
	if s.wantHos != "" && r.Host != s.wantHos {
		http.Error(w, "no such site", http.StatusNotFound)
		return
	}
	time.Sleep(s.delay)
	key := strings.TrimPrefix(r.URL.Path, "/")
	if key == "" || strings.HasSuffix(key, "/") {
		key += "index.html"
	}
	b, ok := s.objs[key]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		if !s.plain {
			_, _ = w.Write(s.objs["404.html"])
		}
		return
	}
	if s.wrong {
		b = append([]byte{b[0] ^ 1}, b[1:]...)
	}
	tag := etagOf(s.objs[key])
	if s.noETag {
		tag = `"mine"`
	}
	w.Header().Set("ETag", tag)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
}

func (r *rig) serve(s *server) string {
	srv := httptest.NewServer(s)
	r.t.Cleanup(srv.Close)
	return srv.URL
}

// wallet makes another funded wallet on the rig's chain and returns its
// data directory.
func (r *rig) wallet() string {
	r.t.Helper()
	data := filepath.Join(r.t.TempDir(), "data")
	if _, err := Init(data); err != nil {
		r.t.Fatal(err)
	}
	cfg := r.cfg
	cfg.Data = data
	h, err := Open(cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	defer h.Close()
	addr, err := h.Address()
	if err != nil {
		r.t.Fatal(err)
	}
	from := r.chain.Height() + 1
	if _, err := r.chain.Generate(3, addr); err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.chain.Generate(testchain.Maturity, "mfWxJ45yp2SFn7UciZyNpvDKrzbhyfKrY8"); err != nil {
		r.t.Fatal(err)
	}
	asset := strings.TrimPrefix(cfg.Chain, "asset:")
	if n, err := bwallet.Rescan(context.Background(), h.Wallet.Signer(), h.Wallet.Pool, &nodeapi.Asset{Base: asset}, from, r.chain.Height()); err != nil || n != 3 {
		r.t.Fatalf("rescan: %d %v", n, err)
	}
	return data
}

// node is a web node of the race tests: its own wallet, advertising
// always at url.
type node struct {
	a   *Advertiser
	h   *Host
	cfg web.HostConfig
}

func (r *rig) node(url string, sites ...string) *node {
	r.t.Helper()
	cfg := r.cfg
	cfg.Data, cfg.URL, cfg.Advertise = r.wallet(), url, "always"
	h, err := Open(cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(h.Close)
	a, err := NewAdvertiser(context.Background(), h, cfg, r.engURL, func() []string { return sites })
	if err != nil {
		r.t.Fatal(err)
	}
	a.Now = func() time.Time { return r.now }
	a.Logf = func(f string, args ...any) { r.logs = append(r.logs, fmt.Sprintf(f, args...)) }
	a.Wait, a.Poll = 5*time.Second, 20*time.Millisecond
	return &node{a: a, h: h, cfg: cfg}
}

// advertise runs a pass and checks the node's advertisement for the site
// is published.
func (n *node) advertise(t *testing.T, site string) Ad {
	t.Helper()
	n.a.Pass(context.Background())
	ad := n.a.Ads()[site]
	if !ad.Published {
		t.Fatalf("node %s did not advertise %s: %+v", n.cfg.URL, site, ad)
	}
	return ad
}

// racing is a publisher with its own wallet, a minted site and a racer
// over the store.
type racing struct {
	r    *rig
	cfg  web.PublisherConfig
	h    *Host
	p    *Publisher
	rc   *Racer
	st   *store
	site string
}

func (r *rig) racing() *racing {
	r.t.Helper()
	c := web.PublisherConfig{HostConfig: r.cfg, Engines: []string{r.engURL}, ChallengePrivate: true}
	c.Data = r.wallet()
	c.URL, c.Location, c.Country, c.Subdivision, c.Advertise, c.TermSeconds, c.RenewBeforeSeconds = "", "", "", "", "", 0, 0
	x := &racing{r: r, cfg: c, st: &store{objs: siteContent()}}
	x.open()
	site, err := x.p.Mint(context.Background(), docs)
	if err != nil {
		r.t.Fatalf("%v (logs %v)", err, r.logs)
	}
	x.site = site
	// What ls_bstore answers for the site's bucket: any proven
	// transaction stands in for the bucket's token.
	r.eng.mu.Lock()
	r.eng.bucket = r.eng.tokens[site]
	r.eng.mu.Unlock()
	return x
}

// open opens the publisher's wallet and a racer over it, as a command
// does.
func (x *racing) open() {
	x.r.t.Helper()
	h, err := OpenPublisher(x.cfg)
	if err != nil {
		x.r.t.Fatal(err)
	}
	p, err := NewPublisher(context.Background(), h, x.cfg)
	if err != nil {
		x.r.t.Fatal(err)
	}
	p.Now = func() time.Time { return x.r.now }
	p.Logf = func(f string, args ...any) { x.r.logs = append(x.r.logs, fmt.Sprintf(f, args...)) }
	p.Wait, p.Poll = 5*time.Second, 20*time.Millisecond
	rc, err := NewRacer(p, x.st)
	if err != nil {
		x.r.t.Fatal(err)
	}
	rc.Private = true
	x.h, x.p, x.rc = h, p, rc
}

func (x *racing) reopen() {
	x.h.Close()
	x.open()
}

var offer = Offer{Satoshis: 9000, T: 1, K: 2, Term: 3600, Deadline: 60, CheckC: 6, FirstByte: 5000}

func (r *rig) kinds(k siterec.Kind) int {
	r.eng.mu.Lock()
	defer r.eng.mu.Unlock()
	n := 0
	for _, x := range r.eng.kinds {
		if x == k {
			n++
		}
	}
	return n
}

func cand(rc Race, host string) *Cand {
	for _, c := range rc.Cands {
		if c.Host == host {
			return c
		}
	}
	return &Cand{}
}

// A whole race on a chain that checks scripts, with an engine that applies
// the admission rules and servers that answer over HTTP: three servers
// advertise in turn, the second serves wrong bytes; the race pays the
// first and the third by rank from the hosting output, publishes an
// outcome for each challenge, and each paid server finds its payment from
// the spend alone and can spend it.
func TestRace(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	objs := x.st.objs
	good1, bad, good2 := &server{objs: objs, wantHos: "www.example.com"}, &server{objs: objs, wrong: true}, &server{objs: objs}
	a := r.node(r.serve(good1), x.site)
	b := r.node(r.serve(bad), x.site)
	c := r.node(r.serve(good2), x.site)
	for _, n := range []*node{a, b, c} {
		n.advertise(t, x.site)
	}

	id, err := x.rc.Open(ctx, x.site, offer)
	if err != nil {
		t.Fatalf("open: %v (logs %v)", err, r.logs)
	}
	if got, ok := x.rc.OpenRace(x.site); !ok || got != id {
		t.Fatalf("the open race: %q %t", got, ok)
	}
	if _, err := x.rc.Open(ctx, x.site, offer); err == nil || !strings.Contains(err.Error(), "race open") {
		t.Fatalf("a second race for the site: %v", err)
	}
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("run: %v (logs %v)", err, r.logs)
	}
	rc, _ := x.rc.Race(id)
	if rc.State != RaceSettled || rc.Settlement == nil || rc.Settlement.Tx.BumpHex == "" || rc.Settlement.Tx.Coin != nil {
		t.Fatalf("after the run: %+v", rc)
	}
	ha, hb, hc := a.h.Identity(), b.h.Identity(), c.h.Identity()
	if ca, cb, cc := cand(rc, ha), cand(rc, hb), cand(rc, hc); ca.Status != CandPassed || cb.Status != CandFailed || cc.Status != CandPassed ||
		ca.Samples != 6 || ca.Passed != 6 || cb.Samples != 6 || cb.Passed >= 6 || cb.Why == "" || ca.Outcome == "" || cb.Outcome == "" || len(cb.OutcomeTaken) != 1 {
		t.Fatalf("candidates: %+v %+v %+v", ca, cb, cc)
	}
	want := storerec.Payouts(offer.Satoshis, 2)
	py := rc.Settlement.Payees
	if len(py) != 2 || py[0].Host != ha || py[0].Rank != 1 || py[0].Satoshis != want[0] || py[1].Host != hc || py[1].Rank != 2 || py[1].Satoshis != want[1] ||
		want[0]+want[1] != offer.Satoshis || want[0] <= want[1] {
		t.Fatalf("payees %+v, want %v", py, want)
	}
	// What a server's scan and its remittance rest on, output for output:
	// the hosting output is input 0; rank i's output is output i-1, of its
	// payout, locked to the key BRC-29 derives for that server under the
	// publisher's key with the race's commitment and the rank.
	stx, err := transaction.NewTransactionFromHex(rc.Settlement.Tx.RawHex)
	if err != nil {
		t.Fatal(err)
	}
	if len(stx.Inputs) != 2 || stx.Inputs[0].SourceTXID.String() != id || stx.Inputs[0].SourceTxOutIndex != hostingVout {
		t.Fatalf("the hosting output is not the settlement's first input")
	}
	cm, err := rc.commitment()
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range py {
		dest, err := x.h.Wallet.Signer().PaymentDestination(ctx, p.Host, storerec.DerivationPrefix(cm), storerec.DerivationSuffix(p.Rank))
		if err != nil {
			t.Fatal(err)
		}
		o := stx.Outputs[p.Vout]
		if p.Vout != uint32(i) || o.Satoshis != want[i] || o.LockingScript.String() != dest.String() {
			t.Fatalf("rank %d: output %d of %d satoshis does not pay its key", p.Rank, p.Vout, o.Satoshis)
		}
	}
	if len(stx.Outputs) > len(py)+1 {
		t.Fatalf("%d outputs for %d payees", len(stx.Outputs), len(py))
	}
	if r.kinds(siterec.KindTerms) != 1 || r.kinds(siterec.KindOutcome) != 3 {
		t.Fatalf("the engine admitted %v", r.eng.kinds)
	}
	if good1.hits == 0 || bad.hits == 0 || good2.hits == 0 {
		t.Fatalf("reads: %d %d %d", good1.hits, bad.hits, good2.hits)
	}
	r.unspent(x.h)

	// Each server finds its payment from the spend, with no message.
	for i, n := range []*node{a, b, c} {
		_, before := n.h.Balance()
		n.a.Pass(ctx)
		_, after := n.h.Balance()
		pays := n.a.Payouts()
		switch i {
		case 1:
			if len(pays) != 0 || after != before || len(n.a.st.Races) != 0 {
				t.Fatalf("the failed server: payouts %v, %d to %d, watching %v", pays, before, after, n.a.st.Races)
			}
		default:
			rank := map[int]int{0: 1, 2: 2}[i]
			if len(pays) != 1 || pays[0].Rank != rank || pays[0].Satoshis != want[rank-1] || pays[0].Race != id || after != before+want[rank-1] || len(n.a.st.Races) != 0 {
				t.Fatalf("server %d: payouts %+v, %d to %d (logs %v)", i, pays, before, after, r.logs)
			}
		}
		// A second pass takes nothing twice.
		n.a.Pass(ctx)
		if _, again := n.h.Balance(); again != after || len(n.a.Payouts()) != len(pays) {
			t.Fatalf("server %d: a second pass moved the balance from %d to %d", i, after, again)
		}
	}
	// The payment is the server's to spend: under the derived key, by the
	// wallet's own unlocker, on a chain that checks scripts.
	var paid *bwallet.Output
	for _, o := range a.h.Wallet.Pool.Outputs() {
		if o.Derivation != nil {
			o := o
			paid = &o
		}
	}
	if paid == nil {
		t.Fatal("the wallet holds no derived output")
	}
	ptx, err := transaction.NewTransactionFromHex(paid.Raw)
	if err != nil {
		t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	tx.AddInputFromTx(ptx, paid.Vout, a.h.Wallet.Signer().DerivedUnlocker(paid.Derivation))
	lock, _ := a.h.Wallet.Signer().FundScript()
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: paid.Satoshis - 200, LockingScript: lock})
	if err := tx.Sign(); err != nil {
		t.Fatal(err)
	}
	if err := r.chain.Send(tx); err != nil {
		t.Fatalf("spending the payment: %v", err)
	}

	// A settled race runs again as nothing, and is not reclaimed.
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := x.rc.Reclaim(ctx, id); err == nil {
		t.Fatal("a settled race was reclaimed")
	}

	// The next race skips the server that failed, unless asked to retry.
	r.now = r.now.Add(time.Hour)
	id2, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 3000, T: 1, K: 3, Term: 3600, Deadline: 60, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	hits := bad.hits
	if err := x.rc.Run(ctx, id2, RunOptions{}); !errors.Is(err, ErrOpen) {
		t.Fatalf("a race with two of three passing: %v (logs %v)", err, r.logs)
	}
	rc2, _ := x.rc.Race(id2)
	if bad.hits != hits || cand(rc2, hb).Status != "" || !strings.Contains(cand(rc2, hb).Why, "last race") || rc2.PassedCount() != 2 {
		t.Fatalf("the second race: %+v, bad server read %d times", cand(rc2, hb), bad.hits-hits)
	}
	bad.wrong = false
	if err := x.rc.Run(ctx, id2, RunOptions{Retry: true}); err != nil {
		t.Fatalf("with -retry: %v (logs %v)", err, r.logs)
	}
	rc2, _ = x.rc.Race(id2)
	if rc2.State != RaceSettled || len(rc2.Settlement.Payees) != 3 || rc2.Settlement.Payees[1].Host != hb {
		t.Fatalf("the second race settled as %+v", rc2.Settlement)
	}
}

// A race that does not fill: it stays open, closes unpaid when fewer than
// t passed, and its bounty comes back only after the deadline.
func TestRaceCloseAndReclaim(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	a := r.node(r.serve(&server{objs: x.st.objs}), x.site)
	a.advertise(t, x.site)
	_, before := x.h.Balance()
	id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 5000, T: 2, K: 2, Term: 3600, Deadline: 6, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if err := x.rc.Run(ctx, id, RunOptions{}); !errors.Is(err, ErrOpen) {
		t.Fatalf("one of two: %v", err)
	}
	if err := x.rc.Reclaim(ctx, id); !errors.Is(err, ErrBeforeDeadline) {
		t.Fatalf("a reclaim before the deadline: %v", err)
	}
	if rc, _ := x.rc.Race(id); rc.Reclaim != nil {
		t.Fatalf("a refused reclaim left %+v", rc.Reclaim)
	}
	if err := x.rc.Run(ctx, id, RunOptions{Close: true}); err != nil {
		t.Fatal(err)
	}
	rc, _ := x.rc.Race(id)
	if rc.State != RaceClosed || rc.Settlement != nil || rc.PassedCount() != 1 {
		t.Fatalf("closed: %+v", rc)
	}
	if _, err := r.chain.Generate(8, "mfWxJ45yp2SFn7UciZyNpvDKrzbhyfKrY8"); err != nil {
		t.Fatal(err)
	}
	if err := x.rc.Reclaim(ctx, id); err != nil {
		t.Fatalf("reclaim: %v (logs %v)", err, r.logs)
	}
	rc, _ = x.rc.Race(id)
	_, after := x.h.Balance()
	if rc.State != RaceReclaimed || before-after > 2000 || after >= before {
		t.Fatalf("reclaimed: %+v, wallet %d to %d", rc, before, after)
	}
	r.unspent(x.h)
	// The server watched the race and finds nothing in the reclaim.
	a.a.Pass(ctx)
	a.a.Pass(ctx)
	if len(a.a.Payouts()) != 0 || len(a.a.st.Races) != 0 {
		t.Fatalf("after a reclaim: %v %v", a.a.Payouts(), a.a.st.Races)
	}

	// An open race past its deadline is not run: it is reclaimed.
	id2, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 5000, T: 2, K: 2, Term: 3600, Deadline: 2, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.chain.Generate(3, "mfWxJ45yp2SFn7UciZyNpvDKrzbhyfKrY8"); err != nil {
		t.Fatal(err)
	}
	if err := x.rc.Run(ctx, id2, RunOptions{Close: true}); !errors.Is(err, ErrLapsed) {
		t.Fatalf("a run past the deadline: %v", err)
	}
	if err := x.rc.Reclaim(ctx, id2); err != nil {
		t.Fatal(err)
	}
}

// Closing with at least t passing pays those that passed; a server whose
// advertisement was canceled after it passed is dropped and not paid.
func TestRaceCloseDropsCanceled(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	a := r.node(r.serve(&server{objs: x.st.objs}), x.site)
	adA := a.advertise(t, x.site)
	id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 5000, T: 1, K: 2, Term: 3600, Deadline: 1000, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if err := x.rc.Run(ctx, id, RunOptions{}); !errors.Is(err, ErrOpen) {
		t.Fatalf("one of two: %v", err)
	}
	// The first server cancels; a second arrives and passes.
	r.spendAd(a.h, adA)
	c := r.node(r.serve(&server{objs: x.st.objs}), x.site)
	c.advertise(t, x.site)
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("%v (logs %v)", err, r.logs)
	}
	rc, _ := x.rc.Race(id)
	if rc.State != RaceSettled || len(rc.Settlement.Payees) != 1 || rc.Settlement.Payees[0].Host != c.h.Identity() || rc.Settlement.Payees[0].Satoshis != 5000 ||
		len(rc.Settlement.Dropped) != 1 || rc.Settlement.Dropped[0] != a.h.Identity() {
		t.Fatalf("settled as %+v", rc.Settlement)
	}
}

// A command stopped at any point is finished by the next: terms sent and
// not mined, and a settlement sent and not mined.
func TestRaceResumes(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	a := r.node(r.serve(&server{objs: x.st.objs}), x.site)
	a.advertise(t, x.site)

	r.chain.SetHold(true)
	x.p.Wait = 300 * time.Millisecond
	id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4000, T: 1, K: 1, Term: 3600, Deadline: 60, CheckC: 3, FirstByte: 5000})
	if err == nil || id == "" || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("with the chain holding: %q %v", id, err)
	}
	if rc, _ := x.rc.Race(id); rc.Terms.Coin == nil || rc.Terms.BumpHex != "" {
		t.Fatalf("with the chain holding: %+v", rc.Terms)
	}
	x.reopen()
	r.chain.SetHold(false)
	r.chain.Mine()
	// The settlement is held next: built, recorded with its coin, unmined.
	r.chain.SetHoldIf(func(tx *transaction.Transaction) bool {
		return len(tx.Inputs) == 2 && len(tx.Outputs) <= 2 && tx.Outputs[0].Satoshis == 4000
	})
	x.p.Wait = 300 * time.Millisecond
	if err := x.rc.Run(ctx, id, RunOptions{}); err == nil || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("with the settlement held: %v (logs %v)", err, r.logs)
	}
	rc, _ := x.rc.Race(id)
	if rc.State != RaceOpen || rc.Settlement == nil || rc.Settlement.Tx.Coin == nil {
		t.Fatalf("with the settlement held: %+v", rc)
	}
	first := rc.Settlement.Tx.Txid
	x.reopen()
	r.chain.SetHoldIf(nil)
	r.chain.Mine()
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("%v (logs %v)", err, r.logs)
	}
	rc, _ = x.rc.Race(id)
	if rc.State != RaceSettled || rc.Settlement.Tx.Txid != first || rc.Settlement.Tx.Coin != nil {
		t.Fatalf("resumed: %+v", rc)
	}
	r.unspent(x.h)
	a.a.Pass(ctx)
	if p := a.a.Payouts(); len(p) != 1 || p[0].Satoshis != 4000 {
		t.Fatalf("payouts %+v", p)
	}
}

// A renewal keeps the first sight of the advertisement its chain began
// with, read from the chain: it ranks its server ahead of one that
// advertised in between. What an engine says of first sight is not asked
// for and changes nothing, whatever it is.
func TestRaceFirstSight(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	a := r.node(r.serve(&server{objs: x.st.objs}), x.site)
	c := r.node(r.serve(&server{objs: x.st.objs}), x.site)
	adA := a.advertise(t, x.site)
	adC := c.advertise(t, x.site)
	// The first server renews: its advertisement is now the newest.
	r.now = r.now.Add(80000 * time.Second)
	renewed := a.advertise(t, x.site)
	if renewed.Txid == adA.Txid || renewed.Height <= adC.Height {
		t.Fatalf("not renewed: %+v", renewed)
	}
	// An engine that lies about the later server, in a claim and in
	// garbage: neither is read.
	r.eng.mu.Lock()
	r.eng.first[fmt.Sprintf("%s.%d", adC.Txid, adC.Vout)] = fmt.Sprintf(`{"ad":"x","first":"%s.0","firstHeight":1}`, strings.Repeat("ab", 32))
	r.eng.first[fmt.Sprintf("%s.%d", renewed.Txid, renewed.Vout)] = `{"first":"zz","firstHeight":1}`
	r.eng.mu.Unlock()
	id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4000, T: 1, K: 1, Term: 3600, Deadline: 60, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("%v (logs %v)", err, r.logs)
	}
	rc, _ := x.rc.Race(id)
	ca, cc := cand(rc, a.h.Identity()), cand(rc, c.h.Identity())
	if p := rc.Settlement.Payees; len(p) != 1 || p[0].Host != a.h.Identity() || cc.Status != "" {
		t.Fatalf("paid %+v", rc.Settlement.Payees)
	}
	if ca.First != adA.Height || ca.FirstAd != fmt.Sprintf("%s.%d", adA.Txid, adA.Vout) || ca.Ad != fmt.Sprintf("%s.%d", renewed.Txid, renewed.Vout) ||
		cc.First != adC.Height || cc.FirstAd != fmt.Sprintf("%s.%d", adC.Txid, adC.Vout) {
		t.Fatalf("first sights: %+v %+v, want blocks %d and %d", ca, cc, adA.Height, adC.Height)
	}
	// A first advertisement recorded by an earlier build that cannot be
	// read is replaced at the next run, not fatal.
	wantFirst := ca.FirstAd
	cand(*x.rc.rf.Races[id], a.h.Identity()).FirstAd = "zz"
	x.rc.rf.Races[id].State, x.rc.rf.Races[id].Settlement = RaceOpen, nil
	x.rc.MaxChallenges = 1
	if _, _, err := x.rc.ranked(x.rc.rf.Races[id], nil); err == nil {
		t.Fatal("an unreadable first advertisement ranked")
	}
	found, err := x.rc.discover(ctx, x.rc.rf.Races[id])
	if err != nil || found[a.h.Identity()].firstAd != wantFirst || found[a.h.Identity()].first != adA.Height {
		t.Fatalf("discover: %+v %v", found[a.h.Identity()], err)
	}
}

// One run challenges a bounded number of servers; the next takes up where
// it stopped.
func TestRaceChallengesPerRun(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	s1, s2 := &server{objs: x.st.objs}, &server{objs: x.st.objs}
	a := r.node(r.serve(s1), x.site)
	c := r.node(r.serve(s2), x.site)
	a.advertise(t, x.site)
	c.advertise(t, x.site)
	x.rc.MaxChallenges = 1
	id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4000, T: 1, K: 2, Term: 3600, Deadline: 60, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if err := x.rc.Run(ctx, id, RunOptions{}); !errors.Is(err, ErrOpen) || s1.hits == 0 || s2.hits != 0 {
		t.Fatalf("the first run: %v, reads %d and %d", err, s1.hits, s2.hits)
	}
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil || s2.hits == 0 {
		t.Fatalf("the second run: %v, reads %d", err, s2.hits)
	}
	if challengesPerRun(1) != 11 || challengesPerRun(64) != 200 {
		t.Fatal("the bound moved")
	}
}

// A settlement or a reclaim the network refuses, because the hosting
// output went elsewhere, is dropped and its coin returned; a reclaim
// stopped before its block is finished by the next command; and a race
// being reclaimed is not run.
func TestRaceRefusedAndReclaimResumes(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	a := r.node(r.serve(&server{objs: x.st.objs}), x.site)
	a.advertise(t, x.site)
	// reclaimOf matches the reclaim of a race: the hosting output alone in,
	// paying its own fee.
	reclaimOf := func(id string) func(tx *transaction.Transaction) bool {
		return func(tx *transaction.Transaction) bool {
			return len(tx.Inputs) == 1 && tx.Inputs[0].SourceTXID.String() == id && tx.Inputs[0].SourceTxOutIndex == hostingVout
		}
	}
	// elsewhere spends a race's hosting output with a transaction the race
	// did not make, to another wallet, and mines it.
	elsewhere := func(id string) string {
		t.Helper()
		rc, _ := x.rc.Race(id)
		terms, err := funding.Rebuild(rc.Terms.RawHex, rc.Terms.BumpHex, "")
		if err != nil {
			t.Fatal(err)
		}
		lock, err := a.h.Wallet.Signer().FundScript()
		if err != nil {
			t.Fatal(err)
		}
		w := x.h.Wallet
		tx, err := mint.Spend([]mint.Input{{Tx: terms, Vout: hostingVout, Unlocker: siterec.HostingDerivation.Unlocker(ctx, w, w.Originator)}},
			nil, nil, lock, mint.DefaultFees)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.chain.Send(tx); err != nil {
			t.Fatal(err)
		}
		r.chain.Mine()
		return tx.TxID().String()
	}

	// leg takes the settlement leg down or brings it back, as a new
	// process finds it: a transaction built while it is down is recorded
	// and reaches no network.
	good := x.cfg.Settle
	leg := func(up bool) {
		x.cfg.Settle = "arcade:http://127.0.0.1:1"
		if up {
			x.cfg.Settle = good
		}
		x.reopen()
		x.rc.Outcomes = false
		x.p.Wait = 300 * time.Millisecond
	}

	// A settlement recorded and not sent, then its hosting output spent
	// elsewhere.
	id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4100, T: 1, K: 1, Term: 3600, Deadline: 60, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	coins, _ := x.h.Balance()
	leg(false)
	if err := x.rc.Run(ctx, id, RunOptions{}); err == nil || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("with the leg down: %v (logs %v)", err, r.logs)
	}
	if rc, _ := x.rc.Race(id); rc.Settlement == nil || rc.Settlement.Tx.Coin == nil {
		t.Fatalf("with the leg down: %+v", rc)
	}
	by := elsewhere(id)
	leg(true)
	if err := x.rc.Run(ctx, id, RunOptions{}); err == nil || !strings.Contains(err.Error(), "spent by "+by) {
		t.Fatalf("a settlement whose hosting output went elsewhere: %v (logs %v)", err, r.logs)
	}
	rc, _ := x.rc.Race(id)
	if after, _ := x.h.Balance(); rc.Settlement != nil || rc.State != RaceSpent || !strings.Contains(rc.Note, by) || after != coins {
		t.Fatalf("after the spend: %+v, wallet outputs %d, were %d", rc, after, coins)
	}
	// A spent race is done: it runs as nothing, is not reclaimed, and the
	// site can race again.
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("a spent race run again: %v", err)
	}
	if err := x.rc.Reclaim(ctx, id); err == nil || !strings.Contains(err.Error(), "spent by") {
		t.Fatalf("a spent race reclaimed: %v", err)
	}
	r.unspent(x.h)
	x.p.Wait = 5 * time.Second

	// A reclaim held: recorded, resumed by a new process, and the race
	// not run meanwhile.
	id2, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4200, T: 1, K: 1, Term: 3600, Deadline: 2, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.chain.Generate(3, "mfWxJ45yp2SFn7UciZyNpvDKrzbhyfKrY8"); err != nil {
		t.Fatal(err)
	}
	r.chain.SetHoldIf(reclaimOf(id2))
	x.p.Wait = 300 * time.Millisecond
	held, _ := x.h.Balance()
	if err := x.rc.Reclaim(ctx, id2); err == nil || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("with the reclaim held: %v (logs %v)", err, r.logs)
	}
	rc2, _ := x.rc.Race(id2)
	// The hosting output pays its own fee: no wallet coin waits on the
	// reclaim's block.
	if now, _ := x.h.Balance(); rc2.Reclaim == nil || rc2.Reclaim.Coin != nil || rc2.State != RaceOpen || now != held {
		t.Fatalf("with the reclaim held: %+v, wallet outputs %d, were %d", rc2, now, held)
	}
	first := rc2.Reclaim.Txid
	x.rc.rf.Races[id2].Deadline = 10000 // a run would otherwise say lapsed first
	if err := x.rc.Run(ctx, id2, RunOptions{}); err == nil || !strings.Contains(err.Error(), "being reclaimed") {
		t.Fatalf("a run of a race being reclaimed: %v", err)
	}
	x.reopen()
	r.chain.SetHoldIf(nil)
	r.chain.Mine()
	if err := x.rc.Reclaim(ctx, id2); err != nil {
		t.Fatalf("%v (logs %v)", err, r.logs)
	}
	rc2, _ = x.rc.Race(id2)
	if rc2.State != RaceReclaimed || rc2.Reclaim.Txid != first || rc2.Reclaim.Coin != nil {
		t.Fatalf("resumed: %+v", rc2)
	}
	if rtx, _ := transaction.NewTransactionFromHex(rc2.Reclaim.RawHex); len(rtx.Inputs) != 1 || len(rtx.Outputs) != 1 || rtx.Outputs[0].Satoshis >= 4200 || rtx.Outputs[0].Satoshis < 4000 {
		t.Fatalf("the reclaim is not the hosting output to one output, less its fee: %d in, %d out", len(rtx.Inputs), len(rtx.Outputs))
	}
	r.unspent(x.h)

	// A reclaim whose hosting output went elsewhere: dropped, the race spent.
	id3, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4300, T: 1, K: 1, Term: 3600, Deadline: 2, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.chain.Generate(3, "mfWxJ45yp2SFn7UciZyNpvDKrzbhyfKrY8"); err != nil {
		t.Fatal(err)
	}
	coins, _ = x.h.Balance()
	leg(false)
	if err := x.rc.Reclaim(ctx, id3); err == nil || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("with the leg down: %v", err)
	}
	by3 := elsewhere(id3)
	leg(true)
	if err := x.rc.Reclaim(ctx, id3); err == nil || !strings.Contains(err.Error(), "spent by "+by3) {
		t.Fatalf("a reclaim whose hosting output went elsewhere: %v (logs %v)", err, r.logs)
	}
	rc3, _ := x.rc.Race(id3)
	if after, _ := x.h.Balance(); rc3.Reclaim != nil || rc3.State != RaceSpent || after != coins {
		t.Fatalf("after the spend: %+v, wallet outputs %d, were %d", rc3, after, coins)
	}
	r.unspent(x.h)
}

// A settlement that mined under another id (the same outpoints spent, the
// same outputs made, other unlocking bytes) is this race's settlement: the
// race ends settled under the id that mined, and its servers get their
// remittances. Before, the recorded id read as refused, the race stayed
// open, and nobody was told.
func TestRaceAdoptsAReencodedSettlement(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	var la logs
	a := r.paidNode(&server{objs: x.st.objs}, &la, x.site)
	a.advertise(t, x.site)
	good := x.cfg.Settle
	leg := func(up bool) {
		x.cfg.Settle = "arcade:http://127.0.0.1:1"
		if up {
			x.cfg.Settle = good
		}
		x.reopen()
		x.rc.Outcomes = false
		x.p.Wait = 300 * time.Millisecond
	}
	id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4100, T: 1, K: 1, Term: 3600, Deadline: 60, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	leg(false)
	if err := x.rc.Run(ctx, id, RunOptions{}); err == nil || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("with the leg down: %v (logs %v)", err, r.logs)
	}
	rc, _ := x.rc.Race(id)
	built := rc.Settlement.Tx.Txid
	// The settlement as built mines, by another hand; what the publisher
	// holds on record is the same transaction under other unlocking bytes,
	// so under another id, as after a re-encoding.
	tx, err := x.rc.rebuild(ctx, rc.Settlement.Tx, rc.Terms)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.chain.Send(tx); err != nil {
		t.Fatal(err)
	}
	r.chain.Mine()
	other, _ := transaction.NewTransactionFromHex(rc.Settlement.Tx.RawHex)
	us := append(*other.Inputs[1].UnlockingScript, 0x61)
	other.Inputs[1].UnlockingScript = &us
	rec := x.rc.rf.Races[id].Settlement.Tx
	rec.Txid, rec.RawHex = other.TxID().String(), hex.EncodeToString(other.Bytes())
	if rec.Txid == built {
		t.Fatal("the re-encoding kept its id")
	}
	if err := x.rc.saveRaces(); err != nil {
		t.Fatal(err)
	}
	_, before := a.h.Balance()
	leg(true)
	x.p.Wait = 5 * time.Second
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("the run that finds it mined under another id: %v (logs %v)", err, r.logs)
	}
	rc, _ = x.rc.Race(id)
	if rc.State != RaceSettled || rc.Settlement == nil || rc.Settlement.Tx.Txid != built || rc.Settlement.Tx.BumpHex == "" || rc.Settlement.Tx.Coin != nil {
		t.Fatalf("adopted: %+v %+v", rc, rc.Settlement)
	}
	if py := rc.Settlement.Payees[0]; !py.Remitted || py.Vout != 0 {
		t.Fatalf("the server was not remitted: %+v (node logs %s)", py, la.String())
	}
	if _, after := a.h.Balance(); after != before+4100 {
		t.Fatalf("the server's balance %d, was %d", after, before)
	}
	r.unspent(x.h)
}

// A host watches only the races of a site's owner: terms another key mints
// for the site are not remembered.
func TestPayoutWatchesOwnerOnly(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	a := r.node(r.serve(&server{objs: x.st.objs}), x.site)
	a.advertise(t, x.site)
	// Another publisher holds a copy of the site's state and mints terms
	// that name the site, under its own key.
	y := r.racing()
	defer func() { y.h.Close() }()
	y.p.st.Sites[x.site] = x.p.st.Sites[x.site]
	foreign, err := y.rc.Open(ctx, x.site, offer)
	if err != nil {
		t.Fatalf("%v (logs %v)", err, r.logs)
	}
	a.a.Pass(ctx)
	if len(a.a.st.Races) != 0 {
		t.Fatalf("a host watches %v, terms of a key that is not the site's owner (%s)", a.a.st.Races, foreign)
	}
	own, err := x.rc.Open(ctx, x.site, offer)
	if err != nil {
		t.Fatal(err)
	}
	a.a.Pass(ctx)
	if len(a.a.st.Races) != 1 || a.a.st.Races[own] == nil || a.a.st.Races[own].Owner != x.h.Identity() {
		t.Fatalf("a host watches %v, want the owner's race %s", a.a.st.Races, own)
	}
}

// Spellings of one origin share what they are dialed at; different ports
// and different addresses do not.
func TestDialKeys(t *testing.T) {
	rc := &Racer{Resolve: func(_ context.Context, host string) ([]string, error) {
		switch host {
		case "n.example.net", "alias.example.org":
			return []string{"203.0.113.7", "2001:db8::7"}, nil
		case "m.example.net":
			return []string{"203.0.113.8"}, nil
		}
		return nil, errors.New("no such host")
	}}
	ctx := context.Background()
	share := func(a, b string) bool {
		for _, k := range rc.dialKeys(ctx, a) {
			for _, j := range rc.dialKeys(ctx, b) {
				if k == j {
					return true
				}
			}
		}
		return false
	}
	for _, p := range [][2]string{
		{"https://n.example.net", "https://n.example.net:443"}, {"https://N.Example.net", "https://n.example.net."},
		{"http://n.example.net", "http://n.example.net:80"}, {"https://n.example.net", "https://203.0.113.7"},
		{"https://n.example.net", "https://alias.example.org:443"}, {"https://n.example.net", "https://[2001:db8:0::7]:443"},
		{"http://n.example.net:443", "https://n.example.net"}, {"https://gone.example.net:8443", "https://GONE.example.net:8443"},
	} {
		if !share(p[0], p[1]) {
			t.Errorf("%s and %s are one address and share no key: %v %v", p[0], p[1], rc.dialKeys(ctx, p[0]), rc.dialKeys(ctx, p[1]))
		}
	}
	for _, p := range [][2]string{
		{"https://n.example.net", "http://n.example.net"}, {"https://n.example.net", "https://n.example.net:8443"},
		{"https://n.example.net", "https://m.example.net"}, {"https://gone.example.net", "https://n.example.net"},
	} {
		if share(p[0], p[1]) {
			t.Errorf("%s and %s share a key", p[0], p[1])
		}
	}
}

// bweb's own server, reading the same store, passes a challenge: the
// directory path, the error document, whole objects and a range of a large
// one, each with the store's validator.
func TestChallengeAgainstServer(t *testing.T) {
	ctx := context.Background()
	st := &store{objs: siteContent()}
	cfg := &web.Config{Sites: []web.Site{{ID: "docs", Hosts: []string{"www.example.com"}, Bucket: "docs", Index: "index.html", Error: "404.html", Public: true}}}
	deny, err := web.OpenDeny("")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(web.NewServer(cfg, st, deny))
	defer srv.Close()
	ch := &challenge.Challenge{Ref: st, Bucket: "docs", Host: "www.example.com", Index: "index.html", Error: "404.html", Samples: 40, FirstByte: 5 * time.Second, Private: true}
	if err := ch.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := ch.Run(ctx, srv.URL)
	if err != nil || !res.Pass() || res.Samples != 40 {
		t.Fatalf("%+v %v", res, err)
	}
	// Under another name the server has no such site.
	ch.Host = "other.example.com"
	if res, err := ch.Run(ctx, srv.URL); err != nil || res.Passed != 0 {
		t.Fatalf("another name: %+v %v", res, err)
	}
}

// A host that advertises the address of a server ranked before it is not
// challenged there, and not paid for that server's work.
func TestRaceOneAddressOneServer(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	srv := &server{objs: x.st.objs}
	url := r.serve(srv)
	a := r.node(url, x.site)
	// The copy spells the same server by a name that resolves to it.
	port := url[strings.LastIndexByte(url, ':'):]
	copycat := r.node("http://copy.example.net"+port, x.site)
	x.rc.Resolve = func(_ context.Context, host string) ([]string, error) {
		if host == "copy.example.net" {
			return []string{"127.0.0.1"}, nil
		}
		return nil, errors.New("no such host")
	}
	a.advertise(t, x.site)
	copycat.advertise(t, x.site)
	id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4000, T: 1, K: 2, Term: 3600, Deadline: 60, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if err := x.rc.Run(ctx, id, RunOptions{}); !errors.Is(err, ErrOpen) {
		t.Fatalf("%v (logs %v)", err, r.logs)
	}
	rc, _ := x.rc.Race(id)
	if c := cand(rc, copycat.h.Identity()); c.Status != CandFailed || c.Samples != 0 || !strings.Contains(c.Why, "address of server") || cand(rc, a.h.Identity()).Status != CandPassed {
		t.Fatalf("the copy: %+v", c)
	}
	// Asked to retry, it is still not read at that address.
	hits := srv.hits
	if err := x.rc.Run(ctx, id, RunOptions{Retry: true}); !errors.Is(err, ErrOpen) || srv.hits != hits {
		t.Fatalf("with -retry: %v, %d more reads", err, srv.hits-hits)
	}
	if err := x.rc.Run(ctx, id, RunOptions{Close: true}); err != nil {
		t.Fatal(err)
	}
	rc, _ = x.rc.Race(id)
	if p := rc.Settlement.Payees; len(p) != 1 || p[0].Host != a.h.Identity() || p[0].Satoshis != 4000 {
		t.Fatalf("paid %+v", p)
	}
}

// A node advertising for terms holds the engine's answer to its own chain:
// the engine goes on answering terms after the race settles (a payment
// carries no record it admits), and the node stops counting them once the
// hosting output's spend has mined.
func TestTermsOpenFollowsTheChain(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	objs := x.st.objs
	a := r.node(r.serve(&server{objs: objs, wantHos: "www.example.com"}), x.site)
	b := r.node(r.serve(&server{objs: objs}), x.site)
	for _, n := range []*node{a, b} {
		n.advertise(t, x.site)
	}
	if open, err := a.a.termsOpen(ctx, x.site); err != nil || open {
		t.Fatalf("before any race: %t %v", open, err)
	}
	id, err := x.rc.Open(ctx, x.site, offer)
	if err != nil {
		t.Fatalf("open: %v (logs %v)", err, r.logs)
	}
	if open, err := a.a.termsOpen(ctx, x.site); err != nil || !open {
		t.Fatalf("with the race open: %t %v", open, err)
	}
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("run: %v (logs %v)", err, r.logs)
	}
	if rc, _ := x.rc.Race(id); rc.State != RaceSettled {
		t.Fatalf("not settled: %+v", rc)
	}
	if open, err := a.a.termsOpen(ctx, x.site); err != nil || open {
		t.Fatalf("after the race settled, the engine's terms still counted open: %t %v", open, err)
	}
}
