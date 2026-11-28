package host

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bweb/siterec"
)

// dropAd has the engine stop listing a node's advertisement of the site,
// as it does once the advertisement is spent or expired.
func (r *rig) dropAd(site string, n *node) {
	r.t.Helper()
	txid := n.a.Ads()[site].Txid
	r.eng.mu.Lock()
	defer r.eng.mu.Unlock()
	var keep []string
	for _, entry := range r.eng.beefs[site] {
		b64, _, _ := strings.Cut(entry, `"`)
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			r.t.Fatal(err)
		}
		tx, err := transaction.NewTransactionFromBEEF(raw)
		if err != nil {
			r.t.Fatal(err)
		}
		if tx.TxID().String() != txid {
			keep = append(keep, entry)
		}
	}
	r.eng.beefs[site] = keep
}

// Audits during the term: each paid server is challenged again at the
// address it advertises then, its outcome published; one serving wrong
// bytes fails, one that no longer advertises fails unread, the race's
// tree of outcome outputs is replaced once used up, audits stop when the
// term ends, and the site's next race skips the servers that failed.
func TestRaceAudit(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	good, turns := &server{objs: x.st.objs}, &server{objs: x.st.objs}
	a := r.node(r.serve(good), x.site)
	b := r.node(r.serve(turns), x.site)
	for _, n := range []*node{a, b} {
		n.advertise(t, x.site)
	}
	id, err := x.rc.Open(ctx, x.site, offer)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.rc.Audit(ctx, id); err == nil {
		t.Fatal("an open race was audited")
	}
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("run: %v (logs %v)", err, r.logs)
	}
	rc, _ := x.rc.Race(id)
	if rc.Settled != r.now.Unix() || rc.TermEnd() != r.now.Unix()+int64(offer.Term) {
		t.Fatalf("settled %d, term ends %d", rc.Settled, rc.TermEnd())
	}
	if got, ok := x.rc.TermRace(x.site); !ok || got != id {
		t.Fatalf("the race whose term runs: %q %t", got, ok)
	}
	ha, hb := a.h.Identity(), b.h.Identity()
	outcomes := r.kinds(siterec.KindOutcome)

	// The second server turns bad: its audit fails, the first's passes.
	turns.wrong = true
	if err := x.rc.Audit(ctx, id); err != nil {
		t.Fatalf("audit: %v (logs %v)", err, r.logs)
	}
	rc, _ = x.rc.Race(id)
	if len(rc.Audits) != 2 {
		t.Fatalf("audits %+v", rc.Audits)
	}
	by := map[string]Audit{}
	for _, au := range rc.Audits {
		by[au.Host] = au
	}
	if au := by[ha]; !au.Pass || au.Samples != int(offer.CheckC) || au.Outcome == "" || len(au.OutcomeTaken) != 1 {
		t.Fatalf("the good server's audit: %+v", au)
	}
	if au := by[hb]; au.Pass || au.Samples == 0 || au.Why == "" || au.Outcome == "" {
		t.Fatalf("the bad server's audit: %+v", au)
	}
	if got := r.kinds(siterec.KindOutcome); got != outcomes+2 {
		t.Fatalf("outcomes admitted: %d, want %d", got, outcomes+2)
	}

	// The first stops advertising: it fails unread.
	r.dropAd(x.site, a)
	for i := 0; i < 6; i++ {
		// Enough audits to use up the race's tree: a new one is minted.
		if err := x.rc.Audit(ctx, id); err != nil {
			t.Fatalf("audit %d: %v (logs %v)", i, err, r.logs)
		}
	}
	rc, _ = x.rc.Race(id)
	last := map[string]Audit{}
	for _, au := range rc.Audits {
		last[au.Host] = au
	}
	if au := last[ha]; au.Pass || au.Samples != 0 || !strings.Contains(au.Why, "no longer advertises") || au.Outcome != "" {
		t.Fatalf("the server that stopped: %+v", au)
	}
	for _, au := range rc.Audits {
		if au.Samples > 0 && (au.Outcome == "" || len(au.OutcomeTaken) == 0) {
			t.Fatalf("an audit's outcome was not published: %+v (tree %d of %d used; logs %v)", au, rc.TreeUsed, rc.TreeOutputs, r.logs)
		}
	}
	if rc.TreeOutputs != 64 {
		t.Fatalf("the tree after audits: %d outputs, %d used", rc.TreeOutputs, rc.TreeUsed)
	}

	// The term ends: no more audits.
	r.now = r.now.Add(time.Duration(offer.Term) * time.Second)
	if err := x.rc.Audit(ctx, id); !errors.Is(err, ErrTermOver) {
		t.Fatalf("after the term: %v", err)
	}
	if _, ok := x.rc.TermRace(x.site); ok {
		t.Fatal("a race whose term is over is still the term's race")
	}

	// The next race skips both: one failed an audit, the other stopped.
	turns.wrong = false
	r.eng.mu.Lock()
	r.eng.beefs[x.site] = nil
	r.eng.mu.Unlock()
	for _, n := range []*node{a, b} {
		n.a.st.Ads = map[string]*Ad{}
		n.advertise(t, x.site)
	}
	id2, err := x.rc.Open(ctx, x.site, offer)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.rc.Run(ctx, id2, RunOptions{}); !errors.Is(err, ErrOpen) {
		t.Fatalf("the next race: %v (logs %v)", err, r.logs)
	}
	rc2, _ := x.rc.Race(id2)
	for _, h := range []string{ha, hb} {
		if c := cand(rc2, h); c.Status != "" || !strings.Contains(c.Why, "audit") {
			t.Fatalf("server %s in the next race: %+v", h[:12], c)
		}
	}
}

// A server's audits tell against it when its latest failed or at least
// half of them did: one blip it recovered from does not.
func TestAuditFailed(t *testing.T) {
	audits := func(pass ...bool) *Race {
		rc := &Race{}
		for _, p := range pass {
			rc.Audits = append(rc.Audits, Audit{Host: "h", Pass: p}, Audit{Host: "other", Pass: true})
		}
		return rc
	}
	for _, c := range []struct {
		pass []bool
		want bool
	}{
		{nil, false},
		{[]bool{true}, false},
		{[]bool{false}, true},
		{[]bool{true, false}, true},
		{[]bool{false, true}, true},
		{[]bool{false, true, true}, false},
		{[]bool{false, false, true}, true},
	} {
		if got := auditFailed(audits(c.pass...), "h"); got != c.want {
			t.Errorf("%v: %t, want %t", c.pass, got, c.want)
		}
	}
	if auditFailed(audits(false), "nobody") {
		t.Error("a host with no audits failed")
	}
}

// An audit the publisher's own store cannot judge gives that server no
// verdict, and the round goes on to the servers after it.
func TestAuditGoesOnPastNoVerdict(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	for i := 0; i < 2; i++ {
		r.node(r.serve(&server{objs: x.st.objs}), x.site).advertise(t, x.site)
	}
	id, err := x.rc.Open(ctx, x.site, offer)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("run: %v (logs %v)", err, r.logs)
	}
	// The first challenge's index document read fails at the store.
	x.st.failOnce = map[string]int{"index.html": 1}
	if err := x.rc.Audit(ctx, id); err != nil {
		t.Fatalf("audit: %v (logs %v)", err, r.logs)
	}
	rc, _ := x.rc.Race(id)
	py := rc.Settlement.Payees
	if len(rc.Audits) != 1 || rc.Audits[0].Host != py[1].Host || !rc.Audits[0].Pass {
		t.Fatalf("audits %+v (payees %+v; logs %v)", rc.Audits, py, r.logs)
	}
	if !strings.Contains(strings.Join(r.logs, "\n"), "no verdict") {
		t.Fatalf("no log says no verdict: %v", r.logs)
	}
}
