package module

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"

	bmodule "github.com/lightwebinc/bcommon/module"

	"github.com/lightwebinc/bweb/internal/sitetest"
	"github.com/lightwebinc/bweb/siterec"
)

type fakeHost struct {
	mu      sync.Mutex
	logs    []string
	counter map[string]float64
}

func (h *fakeHost) Log(msg string, _ map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.logs = append(h.logs, msg)
}
func (h *fakeHost) Metrics() bmodule.Metrics { return h }
func (h *fakeHost) Inc(name string, labels map[string]string, by float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.counter == nil {
		h.counter = map[string]float64{}
	}
	k := name
	for _, v := range labels {
		k += "/" + v
	}
	h.counter[k] += by
}
func (h *fakeHost) Preset(string, map[string]string) {}
func (h *fakeHost) Gauge(string, func() float64)     {}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

var now = time.Unix(1795549580, 0)

// node is one host: the module mounted for the rig's site, and an engine's
// part played by hand: a submission through the topic manager, then its
// admitted outputs to the lookup service.
type node struct {
	t  *testing.T
	r  *sitetest.Rig
	h  *fakeHost
	m  *Mounted
	tm *TopicManager
}

func newNode(t *testing.T, r *sitetest.Rig) *node {
	h := &fakeHost{}
	c := &Config{Sites: [][32]byte{r.Site}, HeadersURL: "supplied", MaxBEEF: siterec.DefaultMaxBEEF}
	m, err := Mount(h, c, r.C, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return &node{t: t, r: r, h: h, m: m, tm: m.Module.Topics[siterec.Topic(r.Site)].(*TopicManager)}
}

// submit runs tx's BEEF through the manager and hands each admitted
// output to the lookup service, as the engine would; spends lists the
// outpoints the engine marks spent.
func (n *node) submit(tx *transaction.Transaction, beef []byte, held []uint32, spends ...transaction.Outpoint) []transaction.Outpoint {
	n.t.Helper()
	ctx := bmodule.WithSubmission(context.Background(), beef)
	ai, err := n.tm.IdentifyAdmissibleOutputs(ctx, nil, nil, held)
	if err != nil {
		n.t.Fatal(err)
	}
	atomic, err := tx.AtomicBEEF(false)
	if err != nil {
		n.t.Fatal(err)
	}
	var out []transaction.Outpoint
	for _, i := range ai.OutputsToAdmit {
		op := transaction.Outpoint{Txid: *tx.TxID(), Index: i}
		if err := n.m.LS.OutputAdmittedByTopic(ctx, &bmodule.OutputAdmittedByTopic{Mode: bmodule.AdmitWholeTx, Outpoint: op,
			Topic: n.tm.Topic, AtomicBEEF: atomic}); err != nil {
			n.t.Fatal(err)
		}
		out = append(out, op)
	}
	for _, op := range spends {
		n.spend(op, tx)
	}
	return out
}

func (n *node) spend(op transaction.Outpoint, by *transaction.Transaction) {
	n.t.Helper()
	if err := n.m.LS.OutputSpent(context.Background(), &bmodule.OutputSpent{Mode: bmodule.SpendTxid, Outpoint: op,
		Topic: n.tm.Topic, SpendingTxid: by.TxID()}); err != nil {
		n.t.Fatal(err)
	}
}

func (n *node) ask(q Query) *lookup.LookupAnswer {
	n.t.Helper()
	raw, _ := json.Marshal(q)
	a, err := n.m.LS.Lookup(context.Background(), &lookup.LookupQuestion{Service: siterec.LookupService, Query: raw})
	if err != nil {
		n.t.Fatal(err)
	}
	return a
}

func outpoints(a *lookup.LookupAnswer) []transaction.Outpoint {
	var out []transaction.Outpoint
	for _, f := range a.Formulas {
		out = append(out, *f.Outpoint)
	}
	return out
}

func wantOutpoints(t *testing.T, a *lookup.LookupAnswer, want ...transaction.Outpoint) {
	t.Helper()
	got := outpoints(a)
	if a.Type != lookup.AnswerTypeFormula || len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func site(r *sitetest.Rig) string { return hex.EncodeToString(r.Site[:]) }

// A site's settings follow its chain: the latest unspent token answers
// site and host; a token of the chain spent by its successor leaves it.
func TestSiteChain(t *testing.T) {
	r := sitetest.NewRig(t)
	n := newNode(t, r)
	tok0, beef0 := r.Token(r.SiteRecord(0, [32]byte{}), r.Tree, 0)
	op0 := n.submit(tok0, beef0, nil)
	wantOutpoints(t, n.ask(Query{Kind: KindSite, Site: site(r)}), op0...)
	wantOutpoints(t, n.ask(Query{Kind: KindHost, Host: "docs.example.com"}), op0...)
	wantOutpoints(t, n.ask(Query{Kind: KindHost, Host: "other.example.com"}))

	s1 := r.SiteRecord(1, [32]byte(*tok0.TxID()))
	s1.Hosts = []string{"www.example.com"}
	tok1, beef1 := r.Token(s1, tok0, 0)
	op1 := n.submit(tok1, beef1, []uint32{0}, op0[0])
	wantOutpoints(t, n.ask(Query{Kind: KindSite, Site: site(r)}), op1...)
	wantOutpoints(t, n.ask(Query{Kind: KindTokens, Site: site(r)}), op0[0], op1[0])
	wantOutpoints(t, n.ask(Query{Kind: KindHost, Host: "docs.example.com"}))
	wantOutpoints(t, n.ask(Query{Kind: KindHost, Host: "www.example.com"}), op1...)

	// Spent by anything but a successor: the site is closed.
	n.spend(op1[0], tok1)
	wantOutpoints(t, n.ask(Query{Kind: KindSite, Site: site(r)}))
	if n.h.counter["bweb_admitted_total/site"] != 2 {
		t.Fatalf("%v", n.h.counter)
	}
}

// Terms are answered while their hosting output is unspent and only when
// their owner is the site's.
func TestTerms(t *testing.T) {
	r := sitetest.NewRig(t)
	n := newNode(t, r)
	tok0, beef0 := r.Token(r.SiteRecord(0, [32]byte{}), r.Tree, 0)
	n.submit(tok0, beef0, nil)
	tx, beef := r.TermsTx(r.Terms(), r.Owner)
	ops := n.submit(tx, beef, nil)
	if len(ops) != 2 {
		t.Fatalf("admitted %v", ops)
	}
	termsOp := transaction.Outpoint{Txid: *tx.TxID(), Index: 1}
	wantOutpoints(t, n.ask(Query{Kind: KindTerms, Site: site(r)}), termsOp)
	n.spend(transaction.Outpoint{Txid: *tx.TxID(), Index: 0}, tx) // the race settled or reclaimed
	wantOutpoints(t, n.ask(Query{Kind: KindTerms, Site: site(r)}))

	// Terms past their deadline are not answered, though nothing a host
	// admits spends their hosting output: a settlement or a reclaim carries
	// no record.
	short := r.Terms()
	short.Deadline = 2
	tx3, beef3 := r.TermsTx(short, r.Owner)
	n.submit(tx3, beef3, nil)
	op3 := transaction.Outpoint{Txid: *tx3.TxID(), Index: 1}
	n.m.LS.tipAt = time.Time{}
	wantOutpoints(t, n.ask(Query{Kind: KindTerms, Site: site(r)}), op3)
	mine := func() {
		filler := transaction.NewTransaction()
		filler.AddInput(sitetest.Coin(9))
		r.C.Mine(filler)
	}
	mine() // the tip is the terms' height plus 1: still open
	n.m.LS.tipAt = time.Time{}
	wantOutpoints(t, n.ask(Query{Kind: KindTerms, Site: site(r)}), op3)
	mine()                                                              // plus 2, the deadline: the owner may reclaim, and it is closed
	wantOutpoints(t, n.ask(Query{Kind: KindTerms, Site: site(r)}), op3) // the tip is read at most every 10 s
	n.m.LS.tipAt = time.Time{}
	wantOutpoints(t, n.ask(Query{Kind: KindTerms, Site: site(r)}))

	// A header source that fails filters nothing, and is asked again only
	// after the interval, answered or not.
	calls := 0
	n.m.LS.Tip = func(context.Context) (uint32, error) { calls++; return 0, errors.New("down") }
	n.m.LS.tipAt, n.m.LS.tipH = time.Time{}, 0
	wantOutpoints(t, n.ask(Query{Kind: KindTerms, Site: site(r)}), op3)
	wantOutpoints(t, n.ask(Query{Kind: KindTerms, Site: site(r)}), op3)
	if calls != 1 {
		t.Fatalf("a failing header source asked %d times in one interval", calls)
	}
	n.m.LS.Tip, n.m.LS.tipAt = r.C.CurrentHeight, time.Time{}
	wantOutpoints(t, n.ask(Query{Kind: KindTerms, Site: site(r)}))

	// Terms by another key are admitted on their own bytes, but are not
	// the site's.
	stranger := sitetest.NewParty(t, 12)
	other := r.Terms()
	other.Owner = stranger.ID
	tx2 := transaction.NewTransaction()
	tx2.AddInput(sitetest.Coin(3))
	rec, err := other.Encode()
	if err != nil {
		t.Fatal(err)
	}
	tx2.AddOutput(&transaction.TransactionOutput{Satoshis: other.Satoshis, LockingScript: sitetest.Lock(t, stranger, siterec.HostingDerivation, [][]byte{siterec.TagHosting}, false)})
	tx2.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: sitetest.Lock(t, stranger, siterec.TermsDerivation, [][]byte{siterec.TagTerms, rec}, true)})
	r.C.Mine(tx2)
	if got := n.submit(tx2, sitetest.Alone(t, tx2), nil); len(got) != 2 {
		t.Fatalf("admitted %v", got)
	}
	wantOutpoints(t, n.ask(Query{Kind: KindTerms, Site: site(r)}))
}

// A renewal keeps its first's sight, also after a restore that is handed
// only the unspent renewal and reads the first through storage.
func TestAdRenewal(t *testing.T) {
	r := sitetest.NewRig(t)
	n := newNode(t, r)
	first := r.Ad(now)
	tx1, beef1 := r.AdTx(nil, first)
	op1 := n.submit(tx1, beef1, nil)
	wantOutpoints(t, n.ask(Query{Kind: KindAds, Site: site(r)}), op1...)

	renewal := r.Ad(now)
	renewal.Expiry += 3600
	tx2, beef2 := r.AdTx([]*transaction.TransactionInput{sitetest.Spend(tx1, 0)}, renewal)
	op2 := n.submit(tx2, beef2, []uint32{1}, op1[0])
	wantOutpoints(t, n.ask(Query{Kind: KindAds, Site: site(r)}), op2...)

	chainOf := func(n *node, op transaction.Outpoint) AdChain {
		t.Helper()
		a := n.ask(Query{Kind: KindAdChain, Ad: op.String()})
		ac, ok := a.Result.(AdChain)
		if a.Type != lookup.AnswerTypeFreeform || !ok {
			t.Fatalf("%+v", a)
		}
		return ac
	}
	h1 := tx1.MerklePath.BlockHeight
	if ac := chainOf(n, op2[0]); ac.First != op1[0].String() || ac.FirstHeight != h1 || ac.Height != tx2.MerklePath.BlockHeight || ac.Spent {
		t.Fatalf("%+v", ac)
	}
	if ac := chainOf(n, op1[0]); !ac.Spent || ac.RenewedBy != op2[0].String() {
		t.Fatalf("%+v", ac)
	}

	// An expired advertisement is no candidate.
	n.m.LS.now = func() time.Time { return now.Add(48 * time.Hour) }
	wantOutpoints(t, n.ask(Query{Kind: KindAds, Site: site(r)}))
	n.m.LS.now = func() time.Time { return now }

	// Restore from the unspent row alone.
	a1, _ := tx1.AtomicBEEF(false)
	a2, _ := tx2.AtomicBEEF(false)
	store := storage{op1[0]: a1}
	fresh := newNode(t, r)
	got, err := fresh.m.LS.Restore(context.Background(), []bmodule.Output{{Outpoint: op2[0], Topic: n.tm.Topic, Beef: a2,
		BlockHeight: tx2.MerklePath.BlockHeight}}, store)
	if err != nil || got != 1 {
		t.Fatal(got, err)
	}
	if ac := chainOf(fresh, op2[0]); ac.First != op1[0].String() || ac.FirstHeight != h1 {
		t.Fatalf("restored %+v", ac)
	}
	wantOutpoints(t, fresh.ask(Query{Kind: KindAds, Site: site(r)}), op2...)
}

type storage map[transaction.Outpoint][]byte

func (s storage) FindOutput(_ context.Context, op *transaction.Outpoint, _ string) (*bmodule.Output, error) {
	b, ok := s[*op]
	if !ok {
		return nil, nil
	}
	return &bmodule.Output{Outpoint: *op, Beef: b, Spent: true}, nil
}

func TestOutcomes(t *testing.T) {
	r := sitetest.NewRig(t)
	n := newNode(t, r)
	o1 := r.Outcome()
	o2 := r.Outcome()
	o2.AdTxid, o2.At = [32]byte{7}, o1.At+10
	var ops []transaction.Outpoint
	for _, o := range []*siterec.Outcome{o1, o2} {
		beef := r.OutcomeTx(o)
		tx, err := transaction.NewTransactionFromBEEF(beef)
		if err != nil {
			t.Fatal(err)
		}
		ops = append(ops, n.submit(tx, beef, nil)...)
	}
	wantOutpoints(t, n.ask(Query{Kind: KindOutcomes, Site: site(r)}), ops[1], ops[0])
	ad := transaction.Outpoint{Txid: o1.AdTxid, Index: o1.AdVout}
	wantOutpoints(t, n.ask(Query{Kind: KindOutcomes, Site: site(r), Ad: ad.String()}), ops[0])

	if err := n.m.LS.OutputEvicted(context.Background(), &ops[0]); err != nil {
		t.Fatal(err)
	}
	wantOutpoints(t, n.ask(Query{Kind: KindOutcomes, Site: site(r)}), ops[1])
}

// A refusal is raised and counted; a host that does not hand the bytes is
// told so.
func TestRefusalRaised(t *testing.T) {
	r := sitetest.NewRig(t)
	n := newNode(t, r)
	_, beef := r.Token(r.SiteRecord(0, [32]byte{}), r.Tree, 0)
	tm, err := NewTopicManager([32]byte(bytes.Repeat([]byte{0xab}, 32)), n.h, r.C, siterec.DefaultMaxBEEF)
	if err != nil {
		t.Fatal(err)
	}
	n.tm = tm
	_, err = n.tm.IdentifyAdmissibleOutputs(bmodule.WithSubmission(context.Background(), beef), nil, nil, nil)
	var ref *Refused
	if !errors.As(err, &ref) || ref.Reason != "site" || n.h.counter["bweb_refused_total/site"] != 1 {
		t.Fatalf("%v %v", err, n.h.counter)
	}
	if _, err := n.tm.IdentifyAdmissibleOutputs(context.Background(), nil, nil, nil); !errors.Is(err, ErrNoSubmission) {
		t.Fatal(err)
	}
}

func TestConfig(t *testing.T) {
	a := strings.Repeat("ab", 32)
	b := strings.Repeat("01", 32)
	h := &fakeHost{}
	m, err := New(h, env(map[string]string{"BWEB_SITES": a + ", " + b + "," + a, "BWEB_HEADERS_URL": "http://127.0.0.1:8090"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Module.Topics) != 2 || m.Module.Topics[siterec.TopicPrefix+b[:siterec.TopicIDHex]] == nil || m.Module.Lookups[siterec.LookupService] == nil {
		t.Fatalf("%v", m.Module.Topics)
	}
	for _, bad := range []map[string]string{
		{"BWEB_SITES": strings.ToUpper(a), "BWEB_HEADERS_URL": "http://h"},
		{"BWEB_SITES": a},
		{"BWEB_SITES": a, "BWEB_HEADERS_URL": "ftp://h"},
		{"BWEB_SITES": a, "BWEB_HEADERS_URL": "http://h", "BWEB_MAX_BEEF": "1000"},
		{"BWEB_SITES": a, "BWEB_HEADERS_URL": "http://h", "OVERLAY_SYNC_PEERS": siterec.TopicPrefix + a[:siterec.TopicIDHex] + "=http://peer"},
	} {
		if _, err := New(h, env(bad)); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	// OVERLAY_CHAIN_TRACKER_URL stands in when it is a URL.
	if _, err := New(h, env(map[string]string{"BWEB_SITES": a, "OVERLAY_CHAIN_TRACKER_URL": "https://headers.example"})); err != nil {
		t.Fatal(err)
	}
}

func TestQueryRefusals(t *testing.T) {
	n := newNode(t, sitetest.NewRig(t))
	for _, q := range []string{`{"kind":"site","site":"AB"}`, `{"kind":"nope"}`, `{"kind":"host","host":"x"}`,
		`{"kind":"ad-chain","ad":"zz.0"}`, `{"kind":"site","extra":1}`, `[]`} {
		if _, err := n.m.LS.Lookup(context.Background(), &lookup.LookupQuestion{Service: siterec.LookupService, Query: json.RawMessage(q)}); err == nil {
			t.Fatalf("accepted %s", q)
		}
	}
	if _, err := n.m.LS.Lookup(context.Background(), &lookup.LookupQuestion{Service: "ls_other", Query: json.RawMessage(`{}`)}); err == nil {
		t.Fatal("answered another service")
	}
}

// A renewal restored before its predecessor (the order within one block is
// not the chain's) is linked once every row is in; an output admitted again
// keeps the spend it was told of.
func TestRestoreOrderAndReadmission(t *testing.T) {
	r := sitetest.NewRig(t)
	n := newNode(t, r)
	tx1, beef1 := r.AdTx(nil, r.Ad(now))
	op1 := n.submit(tx1, beef1, nil)
	renewal := r.Ad(now)
	renewal.Expiry += 3600
	tx2, beef2 := r.AdTx([]*transaction.TransactionInput{sitetest.Spend(tx1, 0)}, renewal)
	op2 := n.submit(tx2, beef2, []uint32{1})

	a1, _ := tx1.AtomicBEEF(false)
	a2, _ := tx2.AtomicBEEF(false)
	fresh := newNode(t, r)
	if _, err := fresh.m.LS.Restore(context.Background(), []bmodule.Output{
		{Outpoint: op2[0], Topic: n.tm.Topic, Beef: a2, BlockHeight: 7},
		{Outpoint: op1[0], Topic: n.tm.Topic, Beef: a1, BlockHeight: 7},
	}, storage{}); err != nil {
		t.Fatal(err)
	}
	a := fresh.ask(Query{Kind: KindAdChain, Ad: op2[0].String()}).Result.(AdChain)
	b := fresh.ask(Query{Kind: KindAdChain, Ad: op1[0].String()}).Result.(AdChain)
	if a.First != op1[0].String() || b.RenewedBy != op2[0].String() {
		t.Fatalf("%+v %+v", a, b)
	}

	n.spend(op1[0], tx2)
	n.submit(tx1, beef1, nil) // admitted again
	if ac := n.ask(Query{Kind: KindAdChain, Ad: op1[0].String()}).Result.(AdChain); !ac.Spent {
		t.Fatalf("%+v", ac)
	}
	wantOutpoints(t, n.ask(Query{Kind: KindAds, Site: site(r)}), op2...)
}
