package host

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/nodeapi"
)

// silent is a spend source that does not say, for one outpoint, on the
// calls numbered in fail (the first is 1), and answers as its inner source
// does otherwise.
type silent struct {
	inner nodeapi.SpendSource
	txid  string
	vout  uint32
	mu    sync.Mutex
	calls int
	fail  map[int]bool
	every bool
}

func (s *silent) Spender(ctx context.Context, txid string, vout uint32) (string, error) {
	if strings.EqualFold(txid, s.txid) && vout == s.vout {
		s.mu.Lock()
		s.calls++
		no := s.every || s.fail[s.calls]
		s.mu.Unlock()
		if no {
			return "", fmt.Errorf("%w: output %d of %s: the test's outage", nodeapi.ErrSpendUnknown, vout, txid)
		}
	}
	return s.inner.Spender(ctx, txid, vout)
}

// quiet makes the racer's spend source silent about a race's hosting
// output.
func (x *racing) quiet(id string) *silent {
	s := &silent{inner: x.h.View.Chain.Spends, txid: id, vout: hostingVout, fail: map[int]bool{}}
	x.h.View.Chain.Spends = s
	return s
}

// reencode puts on record, in place of rec, the same transaction under
// other unlocking bytes and so another id, after the transaction as built
// was sent by another hand and mined: what a publisher holds when a miner
// re-encoded what it sent. It answers the id that mined.
func (x *racing) reencode(t *testing.T, rec *Tx, terms *Tx) string {
	t.Helper()
	tx, err := x.rc.rebuild(context.Background(), rec, terms)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.r.chain.Send(tx); err != nil {
		t.Fatal(err)
	}
	x.r.chain.Mine()
	built := rec.Txid
	other, err := transaction.NewTransactionFromHex(rec.RawHex)
	if err != nil {
		t.Fatal(err)
	}
	last := other.Inputs[len(other.Inputs)-1]
	us := append(*last.UnlockingScript, 0x61)
	last.UnlockingScript = &us
	rec.Txid, rec.RawHex = other.TxID().String(), hex.EncodeToString(other.Bytes())
	if rec.Txid == built {
		t.Fatal("the re-encoding kept its id")
	}
	if err := x.rc.saveRaces(); err != nil {
		t.Fatal(err)
	}
	return built
}

// legs answers a function that takes the settlement leg down or brings it
// back, as a new process finds it.
func (x *racing) legs() func(up bool) {
	good := x.cfg.Settle
	return func(up bool) {
		x.cfg.Settle = "arcade:http://127.0.0.1:1"
		if up {
			x.cfg.Settle = good
		}
		x.reopen()
		x.rc.Outcomes = false
		x.p.Wait = 300 * time.Millisecond
	}
}

// A settlement that mined re-encoded while the spend source did not say
// who spent the hosting output stays on record: it is not dropped and the
// race does not end as spent. Once the source answers, it is adopted and
// the server is remitted. Before, the settlement was dropped on the
// silence, the next run found the output spent and ended the race as
// spent, and the paid server was never told.
func TestRaceKeepsARefusedSettlementWhileTheChainIsSilent(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	var la logs
	a := r.paidNode(&server{objs: x.st.objs}, &la, x.site)
	a.advertise(t, x.site)
	leg := x.legs()
	id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4100, T: 1, K: 1, Term: 3600, Deadline: 60, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	// One open race a site: a second is refused while this one is open.
	if _, err := x.rc.Open(ctx, x.site, offer); err == nil || !strings.Contains(err.Error(), "has a race open") {
		t.Fatalf("a second race opened for the site: %v", err)
	}
	leg(false)
	if err := x.rc.Run(ctx, id, RunOptions{}); err == nil || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("with the leg down: %v (logs %v)", err, r.logs)
	}
	built := x.reencode(t, x.rc.rf.Races[id].Settlement.Tx, x.rc.rf.Races[id].Terms)
	recorded := x.rc.rf.Races[id].Settlement.Tx.Txid
	_, before := a.h.Balance()
	leg(true)
	x.p.Wait = 5 * time.Second

	// The chain says the recorded settlement will never mine (its fee
	// coin is spent by the one that did), and then does not say who
	// spent the hosting output.
	q := x.quiet(id)
	q.every = true
	err = x.rc.Run(ctx, id, RunOptions{})
	rc, _ := x.rc.Race(id)
	if q.calls == 0 {
		t.Fatal("the spend source was not asked about the hosting output")
	}
	if rc.State != RaceOpen || rc.Settlement == nil || rc.Settlement.Tx.Txid != recorded || rc.Settlement.Tx.Coin == nil || rc.Dropped != nil {
		t.Fatalf("on a silent chain the settlement stays on record and the race open: %v, %+v %+v", err, rc, rc.Settlement)
	}
	if err == nil {
		t.Fatal("a run that decided nothing answered no error")
	}
	// A reclaim is not built over it either.
	if err := x.rc.Reclaim(ctx, id); err == nil || !strings.Contains(err.Error(), "has a settlement") {
		t.Fatalf("a reclaim over a recorded settlement: %v", err)
	}

	q.every = false
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("the run once the chain answers: %v (logs %v)", err, r.logs)
	}
	rc, _ = x.rc.Race(id)
	if rc.State != RaceSettled || rc.Settlement.Tx.Txid != built || rc.Settlement.Tx.BumpHex == "" || rc.Settlement.Tx.Coin != nil {
		t.Fatalf("adopted: %+v %+v", rc, rc.Settlement)
	}
	if py := rc.Settlement.Payees[0]; !py.Remitted {
		t.Fatalf("the server was not remitted: %+v (node logs %s)", py, la.String())
	}
	if _, after := a.h.Balance(); after != before+4100 {
		t.Fatalf("the server's balance %d, was %d", after, before)
	}
	r.unspent(x.h)
}

// A settlement dropped while the hosting output read unspent, and found
// mined later under another id, is the race's settlement after all: the
// run that finds the output spent adopts it and remits, where it would
// have ended the race as spent.
func TestRaceAdoptsADroppedSettlementThatMined(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	var la logs
	a := r.paidNode(&server{objs: x.st.objs}, &la, x.site)
	a.advertise(t, x.site)
	leg := x.legs()
	id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4100, T: 1, K: 1, Term: 3600, Deadline: 60, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	leg(false)
	if err := x.rc.Run(ctx, id, RunOptions{}); err == nil || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("with the leg down: %v (logs %v)", err, r.logs)
	}
	// As a drop leaves it: the settlement off the race and kept, its coin
	// back in the wallet.
	live := x.rc.rf.Races[id]
	if err := x.rc.drop(ctx, live, Dropped{Settlement: live.Settlement}); err != nil {
		t.Fatal(err)
	}
	dropped := live.Settlement
	live.Settlement = nil
	built := x.reencode(t, dropped.Tx, live.Terms)
	leg(true)
	x.p.Wait = 5 * time.Second
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("the run that finds the dropped settlement mined: %v (logs %v)", err, r.logs)
	}
	rc, _ := x.rc.Race(id)
	if rc.State != RaceSettled || rc.Settlement == nil || rc.Settlement.Tx.Txid != built || rc.Settlement.Tx.BumpHex == "" ||
		len(rc.Dropped) != 0 {
		t.Fatalf("adopted from the dropped: %+v %+v", rc, rc.Settlement)
	}
	if py := rc.Settlement.Payees[0]; !py.Remitted {
		t.Fatalf("the server was not remitted: %+v (node logs %s)", py, la.String())
	}
	// The coin that went back at the drop is spent, and is not the
	// wallet's any more.
	r.unspent(x.h)
}

// A reclaim that mined re-encoded is this race's reclaim: the race ends
// reclaimed under the id that mined and the wallet holds what it paid
// back. On a chain that does not say who spent the hosting output the
// reclaim stays on record. Before, it ended the race as spent and the
// wallet never learned of the coin.
func TestRaceAdoptsAReencodedReclaim(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	leg := x.legs()
	id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4300, T: 1, K: 1, Term: 3600, Deadline: 2, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.chain.Generate(3, "mfWxJ45yp2SFn7UciZyNpvDKrzbhyfKrY8"); err != nil {
		t.Fatal(err)
	}
	leg(false)
	if err := x.rc.Reclaim(ctx, id); err == nil || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("with the leg down: %v", err)
	}
	built := x.reencode(t, x.rc.rf.Races[id].Reclaim, x.rc.rf.Races[id].Terms)
	recorded := x.rc.rf.Races[id].Reclaim.Txid
	leg(true)
	x.p.Wait = 5 * time.Second
	_, before := x.h.Balance()

	q := x.quiet(id)
	q.every = true
	err = x.rc.Reclaim(ctx, id)
	rc, _ := x.rc.Race(id)
	if err == nil || q.calls == 0 || rc.State != RaceOpen || rc.Reclaim == nil || rc.Reclaim.Txid != recorded || rc.Dropped != nil {
		t.Fatalf("on a silent chain the reclaim stays on record: %v, %+v", err, rc)
	}

	q.every = false
	if err := x.rc.Reclaim(ctx, id); err != nil {
		t.Fatalf("the reclaim once the chain answers: %v (logs %v)", err, r.logs)
	}
	rc, _ = x.rc.Race(id)
	if rc.State != RaceReclaimed || rc.Reclaim.Txid != built || rc.Reclaim.Height == 0 {
		t.Fatalf("adopted: %+v %+v", rc, rc.Reclaim)
	}
	rtx, _ := transaction.NewTransactionFromHex(rc.Reclaim.RawHex)
	if _, after := x.h.Balance(); after != before+rtx.Outputs[0].Satoshis {
		t.Fatalf("the wallet holds %d, held %d, and the reclaim paid %d", after, before, rtx.Outputs[0].Satoshis)
	}
	r.unspent(x.h)
}

// A race that read spent, whose hosting output the chain then shows
// unspent (the spend left the chain), is reclaimed; one whose output is
// spent, or that the chain does not speak of, stays as it is.
func TestRaceSpentThenUnspentIsReclaimed(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4300, T: 1, K: 1, Term: 3600, Deadline: 2, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.chain.Generate(3, "mfWxJ45yp2SFn7UciZyNpvDKrzbhyfKrY8"); err != nil {
		t.Fatal(err)
	}
	live := x.rc.rf.Races[id]
	live.State, live.Note = RaceSpent, "the hosting output is spent by 00, which this race did not make"
	q := x.quiet(id)
	q.every = true
	if err := x.rc.Reclaim(ctx, id); err == nil || !strings.Contains(err.Error(), "spent by") || live.State != RaceSpent {
		t.Fatalf("a spent race on a silent chain: %v, %s", err, live.State)
	}
	q.every = false
	if err := x.rc.Reclaim(ctx, id); err != nil {
		t.Fatalf("a spent race whose output is unspent: %v (logs %v)", err, r.logs)
	}
	if rc, _ := x.rc.Race(id); rc.State != RaceReclaimed {
		t.Fatalf("%+v", rc)
	}
	r.unspent(x.h)
}

// twice leaves a race with settlement A dropped (its coin back in the
// wallet, then held aside so the next settlement takes another coin) and
// settlement B, a different transaction, on record and unsent. It answers
// A and puts A's coin back in the wallet, as the drop left it.
func (x *racing) twice(t *testing.T, id string) *Settlement {
	t.Helper()
	ctx := context.Background()
	if err := x.rc.Run(ctx, id, RunOptions{}); err == nil || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("with the leg down: %v (logs %v)", err, x.r.logs)
	}
	live := x.rc.rf.Races[id]
	a := live.Settlement
	if err := x.rc.drop(ctx, live, Dropped{Settlement: a}); err != nil {
		t.Fatal(err)
	}
	live.Settlement = nil
	coin := *a.Tx.Coin
	if _, err := x.h.Wallet.Pool.Remove(coin); err != nil {
		t.Fatal(err)
	}
	if err := x.rc.Run(ctx, id, RunOptions{}); err == nil || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("the second settlement, with the leg down: %v (logs %v)", err, x.r.logs)
	}
	live = x.rc.rf.Races[id]
	if err := x.h.Wallet.Pool.Return(coin); err != nil {
		t.Fatal(err)
	}
	b := live.Settlement
	if b == nil || b.Tx.Coin == nil || (b.Tx.Coin.TxID == coin.TxID && b.Tx.Coin.Vout == coin.Vout) || b.Tx.Txid == a.Tx.Txid {
		t.Fatalf("the second settlement is not another transaction: %+v", b)
	}
	return a
}

// A settlement on record that the network refuses because an earlier
// settlement of this race, dropped, mined after all: the race is settled
// by the one that mined and its server remitted, the coin of the one that
// lost is the wallet's again and the coin of the one that mined is not.
// Before, the race ended as spent and nobody was remitted.
func TestRaceAdoptsADroppedSettlementOverOneOnRecord(t *testing.T) {
	for _, both := range []bool{false, true} {
		r := newRig(t)
		ctx := context.Background()
		x := r.racing()
		var la logs
		n := r.paidNode(&server{objs: x.st.objs}, &la, x.site)
		n.advertise(t, x.site)
		leg := x.legs()
		id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4100, T: 1, K: 1, Term: 3600, Deadline: 60, CheckC: 3, FirstByte: 5000})
		if err != nil {
			t.Fatal(err)
		}
		leg(false)
		a := x.twice(t, id)
		live := x.rc.rf.Races[id]
		lost := *live.Settlement.Tx.Coin
		if both {
			// The second is dropped as well: two are kept, and the first
			// is still known when it mines.
			if err := x.rc.drop(ctx, live, Dropped{Settlement: live.Settlement}); err != nil {
				t.Fatal(err)
			}
			live.Settlement = nil
			if len(live.Dropped) != 2 {
				t.Fatalf("dropped: %+v", live.Dropped)
			}
		}
		built := x.reencode(t, a.Tx, live.Terms)
		leg(true)
		x.p.Wait = 5 * time.Second
		if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
			t.Fatalf("both %v: the run that finds the dropped settlement mined: %v (logs %v)", both, err, r.logs)
		}
		rc, _ := x.rc.Race(id)
		if rc.State != RaceSettled || rc.Settlement == nil || rc.Settlement.Tx.Txid != built || rc.Settlement.Tx.BumpHex == "" {
			t.Fatalf("both %v: adopted from the dropped: %+v %+v", both, rc, rc.Settlement)
		}
		if py := rc.Settlement.Payees[0]; !py.Remitted {
			t.Fatalf("the server was not remitted: %+v (node logs %s)", py, la.String())
		}
		held := false
		for _, o := range x.h.Wallet.Pool.Outputs() {
			held = held || (o.TxID == lost.TxID && o.Vout == lost.Vout)
		}
		if !held {
			t.Fatalf("both %v: the coin of the settlement that lost is not back in the wallet", both)
		}
		r.unspent(x.h)
		x.h.Close()
	}
}

// A settlement on record that the network refuses because a reclaim of
// this race, dropped, mined after all: the race ends reclaimed by it and
// its change is the wallet's.
func TestRaceAdoptsADroppedReclaimOverASettlement(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	var la logs
	n := r.paidNode(&server{objs: x.st.objs}, &la, x.site)
	n.advertise(t, x.site)
	leg := x.legs()
	id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4300, T: 1, K: 1, Term: 3600, Deadline: 2, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	leg(false)
	if err := x.rc.Run(ctx, id, RunOptions{}); err == nil || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("with the leg down: %v (logs %v)", err, r.logs)
	}
	live := x.rc.rf.Races[id]
	s := live.Settlement
	live.Settlement = nil
	if _, err := r.chain.Generate(3, "mfWxJ45yp2SFn7UciZyNpvDKrzbhyfKrY8"); err != nil {
		t.Fatal(err)
	}
	if err := x.rc.Reclaim(ctx, id); err == nil || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("the reclaim, with the leg down: %v", err)
	}
	live = x.rc.rf.Races[id]
	rec := live.Reclaim
	if err := x.rc.drop(ctx, live, Dropped{Reclaim: rec}); err != nil {
		t.Fatal(err)
	}
	live.Reclaim, live.Settlement, live.State = nil, s, RaceOpen
	built := x.reencode(t, rec, live.Terms)
	leg(true)
	x.p.Wait = 5 * time.Second
	_, before := x.h.Balance()
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("the run that finds the dropped reclaim mined: %v (logs %v)", err, r.logs)
	}
	rc, _ := x.rc.Race(id)
	if rc.State != RaceReclaimed || rc.Settlement != nil || rc.Reclaim == nil || rc.Reclaim.Txid != built || rc.Reclaim.Height == 0 || len(rc.Dropped) != 0 {
		t.Fatalf("adopted: %+v %+v", rc, rc.Reclaim)
	}
	if _, after := x.h.Balance(); after <= before {
		t.Fatalf("the wallet holds %d, held %d: the reclaim's change is not in it", after, before)
	}
	r.unspent(x.h)
}

// A reclaim dropped while the hosting output read unspent, and found
// mined later under another id, is the race's reclaim after all.
func TestRaceAdoptsADroppedReclaimThatMined(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	leg := x.legs()
	id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4300, T: 1, K: 1, Term: 3600, Deadline: 2, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.chain.Generate(3, "mfWxJ45yp2SFn7UciZyNpvDKrzbhyfKrY8"); err != nil {
		t.Fatal(err)
	}
	leg(false)
	if err := x.rc.Reclaim(ctx, id); err == nil || !strings.Contains(err.Error(), "not mined yet") {
		t.Fatalf("with the leg down: %v", err)
	}
	live := x.rc.rf.Races[id]
	rec := live.Reclaim
	if err := x.rc.drop(ctx, live, Dropped{Reclaim: rec}); err != nil {
		t.Fatal(err)
	}
	live.Reclaim = nil
	built := x.reencode(t, rec, live.Terms)
	leg(true)
	x.p.Wait = 5 * time.Second
	if err := x.rc.Reclaim(ctx, id); err != nil {
		t.Fatalf("the reclaim that finds the dropped one mined: %v (logs %v)", err, r.logs)
	}
	rc, _ := x.rc.Race(id)
	if rc.State != RaceReclaimed || rc.Reclaim == nil || rc.Reclaim.Txid != built || rc.Reclaim.Height == 0 || len(rc.Dropped) != 0 {
		t.Fatalf("adopted: %+v %+v", rc, rc.Reclaim)
	}
	r.unspent(x.h)
}

// A race keeps the last maxDropped transactions it dropped, and its note
// names one it no longer keeps.
func TestRaceKeepsABoundedListOfDropped(t *testing.T) {
	r := newRig(t)
	x := r.racing()
	defer func() { x.h.Close() }()
	rc := &Race{}
	for i := 0; i <= maxDropped; i++ {
		if err := x.rc.drop(context.Background(), rc, Dropped{Reclaim: &Tx{Txid: fmt.Sprintf("%064x", i)}}); err != nil {
			t.Fatal(err)
		}
		if i < maxDropped && (len(rc.Dropped) != i+1 || strings.Contains(rc.Note, "no longer kept")) {
			t.Fatalf("after %d: %d kept, note %q", i+1, len(rc.Dropped), rc.Note)
		}
	}
	if len(rc.Dropped) != maxDropped || rc.Dropped[0].Reclaim.Txid != fmt.Sprintf("%064x", 1) ||
		!strings.Contains(rc.Note, fmt.Sprintf("%064x is no longer kept", 0)) {
		t.Fatalf("%d kept, first %s, note %q", len(rc.Dropped), rc.Dropped[0].Reclaim.Txid, rc.Note)
	}
}

// A reclaim asked for before the deadline on a race that reads spent, and
// whose hosting output the chain shows unspent, changes nothing: the race
// still reads spent.
func TestRaceSpentStaysSpentBeforeTheDeadline(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	id, err := x.rc.Open(ctx, x.site, Offer{Satoshis: 4300, T: 1, K: 1, Term: 3600, Deadline: 60, CheckC: 3, FirstByte: 5000})
	if err != nil {
		t.Fatal(err)
	}
	live := x.rc.rf.Races[id]
	note := "the hosting output is spent by 00, which this race did not make"
	live.State, live.Note = RaceSpent, note
	if err := x.rc.Reclaim(ctx, id); !errors.Is(err, ErrBeforeDeadline) {
		t.Fatalf("before the deadline: %v", err)
	}
	if rc, _ := x.rc.Race(id); rc.State != RaceSpent || rc.Note != note || rc.Reclaim != nil {
		t.Fatalf("%+v", rc)
	}
}
