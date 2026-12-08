package module

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/chaintoken"
	bmodule "github.com/lightwebinc/bcommon/module"
	"github.com/lightwebinc/bcommon/replay"

	"github.com/lightwebinc/bweb/internal/sitetest"
	"github.com/lightwebinc/bweb/siterec"
)

// Ordered replay (replay.go) between two hosts over ls_bweb's own
// questions: a host that holds none, some or all of a site's tokens is
// levelled from a sibling, each token on its parent in chain order, then
// the terms, advertisements and outcomes; a gap in the middle is filled; a
// peer whose index lists only the unspent token is walked back by
// outpoint; bounded calls reach the same; a first token needs a chain
// source; a peer that refuses answers nothing; another topic is not
// replayed.

// engine is a host with an engine's part played by hand: storage by
// outpoint (a token alone with its proof, as an engine stores it), the
// applied record, and admission through the topic's real manager.
type engine struct {
	*node
	store   storage
	spent   map[transaction.Outpoint]bool
	applied map[chainhash.Hash]bool
}

func newEngine(t *testing.T, r *sitetest.Rig) *engine {
	t.Helper()
	e := &engine{node: newNode(t, r), store: storage{}, spent: map[transaction.Outpoint]bool{}, applied: map[chainhash.Hash]bool{}}
	if _, err := e.m.LS.Restore(context.Background(), nil, e.store); err != nil {
		t.Fatal(err)
	}
	return e
}

// admit submits one BEEF as an engine does: the manager decides on the
// submission's bytes and the inputs that spend what the topic holds, each
// admitted output is stored and handed to the lookup service, and each held
// input is marked spent.
func (e *engine) admit(beef []byte) error {
	e.t.Helper()
	tx, err := transaction.NewTransactionFromBEEF(beef)
	if err != nil {
		return err
	}
	var held []uint32
	var spends []transaction.Outpoint
	for i, in := range tx.Inputs {
		op := transaction.Outpoint{Txid: *in.SourceTXID, Index: in.SourceTxOutIndex}
		if _, ok := e.store[op]; ok {
			held = append(held, uint32(i)) //nolint:gosec // a test's few inputs
			spends = append(spends, op)
		}
	}
	ctx := bmodule.WithSubmission(context.Background(), beef)
	ai, err := e.tm.IdentifyAdmissibleOutputs(ctx, nil, nil, held)
	if err != nil {
		return err
	}
	atomic, err := tx.AtomicBEEF(false)
	if err != nil {
		return err
	}
	for _, i := range ai.OutputsToAdmit {
		op := transaction.Outpoint{Txid: *tx.TxID(), Index: i}
		e.store[op] = atomic
		if err := e.m.LS.OutputAdmittedByTopic(ctx, &bmodule.OutputAdmittedByTopic{Mode: bmodule.AdmitWholeTx, Outpoint: op,
			Topic: e.tm.Topic, AtomicBEEF: atomic}); err != nil {
			return err
		}
	}
	for _, op := range spends {
		e.spent[op] = true
		e.spend(op, tx)
	}
	e.applied[*tx.TxID()] = true
	return nil
}

func (e *engine) must(beef []byte) {
	e.t.Helper()
	if err := e.admit(beef); err != nil {
		e.t.Fatal(err)
	}
}

// restart is the host after a restart: a fresh module whose index is
// rebuilt from the unspent rows, storage and the applied record kept.
func (e *engine) restart() {
	e.t.Helper()
	trees := e.m.LS.Trees
	e.node = newNode(e.t, e.r)
	e.m.LS.Trees = trees
	var rows []bmodule.Output
	for op, beef := range e.store {
		if e.spent[op] {
			continue
		}
		tx, err := chaintoken.Stored(beef, 0)
		if err != nil {
			e.t.Fatal(err)
		}
		row := bmodule.Output{Outpoint: op, Topic: e.tm.Topic, Beef: beef}
		if tx.MerklePath != nil {
			row.BlockHeight = tx.MerklePath.BlockHeight
		}
		rows = append(rows, row)
	}
	if _, err := e.m.LS.Restore(context.Background(), rows, e.store); err != nil {
		e.t.Fatal(err)
	}
}

// peerOf asks an engine's lookup service as a peer's route answers: a
// formula answer hydrated from storage, spent outputs too, and an error as
// the peer's refusal. refuse names kinds the peer refuses, as a peer that
// does not know them does.
func peerOf(e *engine, refuse ...string) bmodule.Ask {
	return func(ctx context.Context, q *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
		var query Query
		_ = json.Unmarshal(q.Query, &query)
		for _, k := range refuse {
			if query.Kind == k {
				return nil, fmt.Errorf("%w: kind %s", bmodule.ErrRefused, k)
			}
		}
		a, err := e.m.LS.Lookup(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", bmodule.ErrRefused, err)
		}
		if a.Type != lookup.AnswerTypeFormula {
			return a, nil
		}
		out := &lookup.LookupAnswer{Type: lookup.AnswerTypeOutputList}
		for _, f := range a.Formulas {
			if beef, ok := e.store[*f.Outpoint]; ok {
				out.Outputs = append(out.Outputs, &lookup.OutputListItem{Beef: beef, OutputIndex: f.Outpoint.Index})
			}
		}
		return out, nil
	}
}

type walked struct {
	calls, gaps, questions, refused int
	kinds                           map[string]int
	order                           []chainhash.Hash
	notes                           []string
}

// replayFrom runs one whole walk of into from a peer, submitting each
// answer's objects in order as the engine does, through the topic's real
// manager, and holding every token to its BEEF (the token and exactly its
// parent) and every After to an earlier admission of the same answer.
func replayFrom(t *testing.T, into *engine, ask bmodule.Ask, maxQ, maxO int) walked {
	t.Helper()
	topic := into.tm.Topic
	res := walked{kinds: map[string]int{}}
	var cursor any
	for {
		res.calls++
		if res.calls > 5000 {
			t.Fatal("the walk does not end")
		}
		a, err := into.m.LS.Replay(context.Background(), &bmodule.ReplayRequest{Topic: topic, Peer: "a", Ask: ask, Cursor: cursor,
			MaxQuestions: maxQ, MaxObjects: maxO,
			Applied: func(_ context.Context, txid chainhash.Hash) (bool, error) { return into.applied[txid], nil }})
		if err != nil {
			t.Fatal(err)
		}
		if maxQ > 0 && a.Questions > maxQ || maxO > 0 && len(a.Objects) > maxO {
			t.Fatalf("a call asked %d and answered %d, bounds %d and %d", a.Questions, len(a.Objects), maxQ, maxO)
		}
		res.gaps += a.Gaps
		res.questions += a.Questions
		res.refused += a.Refused
		res.notes = append(res.notes, a.Notes...)
		admitted := map[chainhash.Hash]bool{}
		for _, o := range a.Objects {
			for _, dep := range o.After {
				if !admitted[dep] {
					t.Fatalf("%s %s submitted before %s, its After", o.Kind, o.Txid, dep)
				}
			}
			if o.Kind == replay.KindToken {
				wire, err := chaintoken.ReadWire(o.BEEF, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := wire.Token(wire.SubjectTx()); err != nil {
					t.Fatalf("token %s: %v", o.Txid, err)
				}
			}
			if into.applied[o.Txid] {
				t.Fatalf("%s %s answered though applied", o.Kind, o.Txid)
			}
			if err := into.admit(o.BEEF); err != nil {
				t.Fatalf("%s %s refused: %v", o.Kind, o.Txid, err)
			}
			admitted[o.Txid] = true
			res.kinds[o.Kind]++
			res.order = append(res.order, o.Txid)
		}
		if a.Done {
			if a.Cursor != nil {
				t.Fatal("a walk that is done carries a cursor")
			}
			return res
		}
		cursor = a.Cursor
	}
}

// treesOf is a chain source holding the given transactions.
type treesOf []*transaction.Transaction

func (ts treesOf) TxRaw(_ context.Context, txid string) ([]byte, error) {
	for _, tx := range ts {
		if tx.TxID().String() == txid {
			return tx.Bytes(), nil
		}
	}
	return nil, errors.New("not known")
}

func (ts treesOf) Proof(_ context.Context, txid string) (*transaction.MerklePath, uint32, error) {
	for _, tx := range ts {
		if tx.TxID().String() == txid {
			return tx.MerklePath, tx.MerklePath.BlockHeight, nil
		}
	}
	return nil, 0, errors.New("not mined")
}

// world is a site in full: n tokens, and with records open terms, an
// advertisement and an outcome.
type world struct {
	r      *sitetest.Rig
	tokens []*transaction.Transaction
	beefs  [][]byte // each token's BEEF, as published
	others [][]byte // terms, advertisement, outcome
}

func newWorld(t *testing.T, n int, records bool) *world {
	t.Helper()
	w := &world{r: sitetest.NewRig(t)}
	parent := w.r.Tree
	prev := [32]byte{}
	for seq := 0; seq < n; seq++ {
		tok, beef := w.r.Token(w.r.SiteRecord(uint64(seq), prev), parent, 0) //nolint:gosec // a test's few tokens
		w.tokens, w.beefs = append(w.tokens, tok), append(w.beefs, beef)
		parent, prev = tok, [32]byte(*tok.TxID())
	}
	if records {
		_, terms := w.r.TermsTx(w.r.Terms(), w.r.Owner)
		_, ad := w.r.AdTx(nil, w.r.Ad(now))
		w.others = [][]byte{terms, ad, w.r.OutcomeTx(w.r.Outcome())}
	}
	return w
}

// host is an engine holding the tokens at the given seqs, with the chain
// source when trees.
func (w *world) host(t *testing.T, trees bool, seqs ...int) *engine {
	t.Helper()
	e := newEngine(t, w.r)
	if trees {
		e.m.LS.Trees = treesOf{w.r.Tree}
	}
	for _, s := range seqs {
		e.must(w.beefs[s])
	}
	return e
}

// peer is an engine holding everything.
func (w *world) peer(t *testing.T) *engine {
	t.Helper()
	e := newEngine(t, w.r)
	for _, b := range w.beefs {
		e.must(b)
	}
	for _, b := range w.others {
		e.must(b)
	}
	return e
}

func (w *world) ids(seqs ...int) []chainhash.Hash {
	var out []chainhash.Hash
	for _, s := range seqs {
		out = append(out, *w.tokens[s].TxID())
	}
	return out
}

func wantOrder(t *testing.T, got, want []chainhash.Hash) {
	t.Helper()
	if len(got) < len(want) {
		t.Fatalf("answered %v, want first %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("answered %v, want first %v", got, want)
		}
	}
}

// sameAnswers holds two hosts to the same answers of every question about
// the site; skip names kinds left out (a restarted peer's tokens are only
// its unspent one).
func sameAnswers(t *testing.T, a, b *engine, skip ...string) {
	t.Helper()
	for _, k := range []string{KindSite, KindTokens, KindTerms, KindAds, KindOutcomes} {
		if len(skip) > 0 && skip[0] == k {
			continue
		}
		q := Query{Kind: k, Site: site(a.r)}
		wantOutpoints(t, a.ask(q), outpoints(b.ask(q))...)
	}
}

// A host that holds none of a site is levelled: every token on its parent,
// in chain order, then the terms, the advertisement and the outcome; a
// second walk replays nothing.
func TestReplayNone(t *testing.T) {
	w := newWorld(t, 5, true)
	peer, host := w.peer(t), w.host(t, true)
	res := replayFrom(t, host, peerOf(peer), 0, 0)
	if res.kinds[replay.KindToken] != 5 || res.kinds["terms"] != 1 || res.kinds["advertisements"] != 1 || res.kinds["outcome"] != 1 || res.gaps != 0 {
		t.Fatalf("%+v", res)
	}
	wantOrder(t, res.order, w.ids(0, 1, 2, 3, 4))
	sameAnswers(t, host, peer)
	if again := replayFrom(t, host, peerOf(peer), 0, 0); len(again.order) != 0 || again.gaps != 0 || again.calls != 1 {
		t.Fatalf("a second walk: %+v", again)
	}
	// After a restart of the host too: its index lists only the unspent
	// token, and what its topic applied is not offered again.
	host.restart()
	if again := replayFrom(t, host, peerOf(peer), 0, 0); len(again.order) != 0 || again.gaps != 0 {
		t.Fatalf("a walk after a restart: %+v", again)
	}
}

// A host that holds the first tokens takes the rest, each after its
// predecessor; one that holds all takes none.
func TestReplaySomeAndAll(t *testing.T) {
	w := newWorld(t, 5, false)
	peer := w.peer(t)
	some := w.host(t, false, 0, 1)
	res := replayFrom(t, some, peerOf(peer), 0, 0)
	if len(res.order) != 3 || res.gaps != 0 || res.questions != 4 {
		t.Fatalf("%+v", res)
	}
	wantOrder(t, res.order, w.ids(2, 3, 4))
	sameAnswers(t, some, peer)

	all := w.host(t, false, 0, 1, 2, 3, 4)
	if res := replayFrom(t, all, peerOf(peer), 0, 0); len(res.order) != 0 || res.gaps != 0 {
		t.Fatalf("%+v", res)
	}
}

// A gap in the middle is filled, in chain order, and nothing else is
// answered.
func TestReplayGapInTheMiddle(t *testing.T) {
	w := newWorld(t, 6, false)
	peer, host := w.peer(t), w.host(t, false, 0, 1, 4, 5)
	res := replayFrom(t, host, peerOf(peer), 0, 0)
	if len(res.order) != 2 || res.gaps != 0 {
		t.Fatalf("%+v", res)
	}
	wantOrder(t, res.order, w.ids(2, 3))
	wantOutpoints(t, host.ask(Query{Kind: KindTokens, Site: site(w.r)}), outpoints(peer.ask(Query{Kind: KindTokens, Site: site(w.r)}))...)
	wantOutpoints(t, host.ask(Query{Kind: KindSite, Site: site(w.r)}), transaction.Outpoint{Txid: *w.tokens[5].TxID()})
}

// A peer that restarted lists only its unspent token: the replayer walks
// back by outpoint to a token the host holds, and answers the chain in
// order. A peer that does not know the question leaves a gap.
func TestReplayRestartedPeer(t *testing.T) {
	w := newWorld(t, 6, false)
	peer := w.peer(t)
	peer.restart()
	wantOutpoints(t, peer.ask(Query{Kind: KindTokens, Site: site(w.r)}), transaction.Outpoint{Txid: *w.tokens[5].TxID()})

	// The question itself: a spent token through storage, nothing for an
	// outpoint that holds no token of the site, and a refusal of a bad one.
	spent := transaction.Outpoint{Txid: *w.tokens[2].TxID()}
	wantOutpoints(t, peer.ask(Query{Kind: KindToken, Site: site(w.r), Token: spent.String()}), spent)
	wantOutpoints(t, peer.ask(Query{Kind: KindToken, Site: site(w.r), Token: transaction.Outpoint{Txid: spent.Txid, Index: 1}.String()}))
	wantOutpoints(t, peer.ask(Query{Kind: KindToken, Site: site(w.r), Token: transaction.Outpoint{Txid: *w.r.Tree.TxID()}.String()}))
	wantOutpoints(t, peer.ask(Query{Kind: KindToken, Site: strings.Repeat("ab", 32), Token: spent.String()}))
	for _, q := range []string{`{"kind":"token","site":"` + site(w.r) + `"}`, `{"kind":"token","token":"` + spent.String() + `"}`,
		`{"kind":"token","site":"` + site(w.r) + `","token":"zz.0"}`} {
		if _, err := peer.m.LS.Lookup(context.Background(), &lookup.LookupQuestion{Service: siterec.LookupService, Query: json.RawMessage(q)}); err == nil {
			t.Fatalf("accepted %s", q)
		}
	}

	host := w.host(t, false, 0, 1)
	res := replayFrom(t, host, peerOf(peer), 0, 0)
	if len(res.order) != 4 || res.gaps != 0 {
		t.Fatalf("%+v", res)
	}
	wantOrder(t, res.order, w.ids(2, 3, 4, 5))
	sameAnswers(t, host, peer, KindTokens)
	if got := outpoints(host.ask(Query{Kind: KindTokens, Site: site(w.r)})); len(got) != 6 {
		t.Fatalf("the host holds %v", got)
	}

	// A host that holds none, with a chain source: the whole chain.
	none := w.host(t, true)
	res = replayFrom(t, none, peerOf(peer), 0, 0)
	wantOrder(t, res.order, w.ids(0, 1, 2, 3, 4, 5))
	if len(res.order) != 6 || res.gaps != 0 {
		t.Fatalf("%+v", res)
	}

	// A peer that refuses the question: only what its answers hold.
	old := w.host(t, false, 0, 1)
	res = replayFrom(t, old, peerOf(peer, KindToken), 0, 0)
	if len(res.order) != 0 || res.gaps != 1 || res.refused != 1 {
		t.Fatalf("%+v", res)
	}
	one := w.host(t, false, 0, 1, 2, 3, 4)
	res = replayFrom(t, one, peerOf(peer, KindToken), 0, 0)
	if res.gaps != 0 || res.refused != 0 {
		t.Fatalf("%+v", res)
	}
	wantOrder(t, res.order, w.ids(5))
}

// Bounded calls reach the same as one call does, never over a bound,
// against a peer that lists every token and one that lists only the last.
func TestReplayBounds(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		for _, b := range [][2]int{{2, 1}, {3, 2}, {1, 1}, {0, 1}, {2, 0}} {
			w := newWorld(t, 7, true)
			peer, host := w.peer(t), w.host(t, true, 0)
			if restarted {
				peer.restart()
			}
			res := replayFrom(t, host, peerOf(peer), b[0], b[1])
			if restarted && b[0] == 1 {
				// One question a call cannot walk back: a gap, and the
				// walk still ends.
				if res.kinds[replay.KindToken] != 0 || res.gaps == 0 {
					t.Fatalf("bounds %v: %+v", b, res)
				}
				continue
			}
			if res.kinds[replay.KindToken] != 6 || len(res.order) != 9 || res.gaps != 0 || res.calls < 2 {
				t.Fatalf("restarted %v bounds %v: %+v", restarted, b, res)
			}
			wantOrder(t, res.order, w.ids(1, 2, 3, 4, 5, 6))
			if restarted {
				sameAnswers(t, host, peer, KindTokens)
			} else {
				sameAnswers(t, host, peer)
			}
		}
	}
}

// With no chain source the first token is a gap; the tokens above it are
// still answered, each on the parent the peer gave.
func TestReplayNoChainSource(t *testing.T) {
	w := newWorld(t, 3, false)
	peer, host := w.peer(t), w.host(t, false)
	res := replayFrom(t, host, peerOf(peer), 0, 0)
	if res.gaps != 1 || len(res.notes) == 0 || !strings.Contains(res.notes[0], "no chain source") {
		t.Fatalf("%+v", res)
	}
	wantOrder(t, res.order, w.ids(1, 2))
	wantOutpoints(t, host.ask(Query{Kind: KindSite, Site: site(w.r)}), transaction.Outpoint{Txid: *w.tokens[2].TxID()})

	// A chain source that answers another transaction is not believed.
	host2 := w.host(t, false)
	host2.m.LS.Trees = wrongTree{w.tokens[0]}
	if res := replayFrom(t, host2, peerOf(peer), 0, 0); res.gaps != 1 || len(res.order) != 2 {
		t.Fatalf("%+v", res)
	}
}

type wrongTree struct{ tx *transaction.Transaction }

func (w wrongTree) TxRaw(context.Context, string) ([]byte, error) { return w.tx.Bytes(), nil }
func (w wrongTree) Proof(context.Context, string) (*transaction.MerklePath, uint32, error) {
	return w.tx.MerklePath, w.tx.MerklePath.BlockHeight, nil
}

// What the host's headers do not prove is not answered: it is held to the
// topic's rules before it is offered.
func TestReplayHeldToTheRules(t *testing.T) {
	w := newWorld(t, 5, true)
	peer, host := w.peer(t), w.host(t, false, 0, 1)
	w.r.C.Forget(w.tokens[2].MerklePath.BlockHeight)
	res := replayFrom(t, host, peerOf(peer), 0, 0)
	// Token 2 is unproven here, and token 3 carries it as its parent;
	// token 4 and its parent are proven.
	if res.gaps != 2 || res.kinds[replay.KindToken] != 1 {
		t.Fatalf("%+v", res)
	}
	wantOrder(t, res.order, w.ids(4))
}

// A token the host did not admit stops what is built on it for the walk.
func TestReplayOfferedNotHeld(t *testing.T) {
	w := newWorld(t, 4, false)
	peer, host := w.peer(t), w.host(t, false, 0)
	ctx := context.Background()
	call := func(cursor any) *bmodule.ReplayAnswer {
		t.Helper()
		a, err := host.m.LS.Replay(ctx, &bmodule.ReplayRequest{Topic: host.tm.Topic, Ask: peerOf(peer), Cursor: cursor, MaxObjects: 1,
			Applied: func(_ context.Context, txid chainhash.Hash) (bool, error) { return host.applied[txid], nil }})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := call(nil)
	if len(a.Objects) != 1 || a.Objects[0].Txid != *w.tokens[1].TxID() || a.Done {
		t.Fatalf("%+v", a)
	}
	// The host does not admit it.
	b := call(a.Cursor)
	if len(b.Objects) != 0 || b.Gaps == 0 {
		t.Fatalf("%+v", b)
	}
	for !b.Done {
		b = call(b.Cursor)
		if len(b.Objects) != 0 {
			t.Fatalf("answered %v on a token that is not held", b.Objects[0].Txid)
		}
	}
	// The next walk offers it again.
	if a := call(nil); len(a.Objects) != 1 || a.Objects[0].Txid != *w.tokens[1].TxID() {
		t.Fatalf("%+v", a)
	}
}

// A peer that refuses every question answers nothing, and the walk ends; a
// peer that does not answer is an error.
func TestReplayRefusingPeer(t *testing.T) {
	w := newWorld(t, 3, true)
	host := w.host(t, true, 0)
	refuse := func(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
		return nil, fmt.Errorf("%w: 402", bmodule.ErrRefused)
	}
	res := replayFrom(t, host, refuse, 0, 0)
	if len(res.order) != 0 || res.questions != 4 || res.refused != 4 || res.gaps != 0 {
		t.Fatalf("%+v", res)
	}
	down := func(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
		return nil, errors.New("dial")
	}
	if _, err := host.m.LS.Replay(context.Background(), &bmodule.ReplayRequest{Topic: host.tm.Topic, Ask: down}); err == nil || errors.Is(err, bmodule.ErrNoReplay) {
		t.Fatalf("a peer that does not answer: %v", err)
	}
}

// A topic that is not a mounted site's is not replayed; a service whose
// index is not restored replays nothing yet.
func TestReplayOtherTopic(t *testing.T) {
	w := newWorld(t, 1, false)
	host := w.host(t, false)
	other := siterec.Topic([32]byte{0xab})
	for _, topic := range []string{"tm_other", other, ""} {
		if _, err := host.m.LS.Replay(context.Background(), &bmodule.ReplayRequest{Topic: topic, Ask: peerOf(host)}); !errors.Is(err, bmodule.ErrNoReplay) {
			t.Fatalf("%q: %v", topic, err)
		}
	}
	fresh := newNode(t, w.r)
	if _, err := fresh.m.LS.Replay(context.Background(), &bmodule.ReplayRequest{Topic: fresh.tm.Topic, Ask: peerOf(host)}); err == nil || errors.Is(err, bmodule.ErrNoReplay) {
		t.Fatalf("not restored: %v", err)
	}
	var _ bmodule.Replayer = host.m.LS
	if _, ok := host.m.Module.Lookups[siterec.LookupService].(bmodule.Replayer); !ok {
		t.Fatal("the mounted lookup service is no replayer")
	}
}

// The chain source's variables.
func TestReplayConfig(t *testing.T) {
	a := strings.Repeat("ab", 32)
	base := map[string]string{"BWEB_SITES": a, "BWEB_HEADERS_URL": "http://127.0.0.1:8090"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	m, err := New(&fakeHost{}, env(base))
	if err != nil || m.LS.Trees != nil {
		t.Fatal(m, err)
	}
	for _, good := range []map[string]string{with("BWEB_ASSET_URL", "http://node.example:8090/api/v1"), with("BWEB_CHAIN", "woc:test", "BWEB_WOC_KEY", "k")} {
		m, err := New(&fakeHost{}, env(good))
		if err != nil || m.LS.Trees == nil {
			t.Fatal(good, err)
		}
	}
	for _, bad := range []map[string]string{with("BWEB_ASSET_URL", "node.example"), with("BWEB_CHAIN", "main"),
		with("BWEB_ASSET_URL", "http://node.example", "BWEB_CHAIN", "woc:main")} {
		if _, err := New(&fakeHost{}, env(bad)); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
}
