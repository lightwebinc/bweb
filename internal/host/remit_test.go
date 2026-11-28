package host

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightwebinc/bcommon/funding"
	"github.com/lightwebinc/bstore/storerec"

	"github.com/lightwebinc/bweb/challenge"
	"github.com/lightwebinc/bweb/internal/web"
)

// front is a node's server as cmd/bweb builds it: the settle route goes to
// the node's advertiser, every other request to the site's content.
type front struct {
	content http.Handler
	host    atomic.Value // http.Handler
}

func (f *front) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h, _ := f.host.Load().(http.Handler); h != nil && r.URL.Path == web.SettlePath {
		h.ServeHTTP(w, r)
		return
	}
	f.content.ServeHTTP(w, r)
}

// logs is a log written from a server's goroutines.
type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) logf(f string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(f, args...))
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// paidNode is a web node whose server answers the settle route.
func (r *rig) paidNode(s *server, l *logs, sites ...string) *node {
	r.t.Helper()
	f := &front{content: s}
	srv := httptest.NewServer(f)
	r.t.Cleanup(srv.Close)
	n := r.node(srv.URL, sites...)
	now := r.now
	n.a.Now = func() time.Time { return now }
	n.a.Logf = l.logf
	f.host.Store(n.a.Routes())
	return n
}

func noteCount(t *testing.T, data string) int {
	t.Helper()
	ents, err := os.ReadDir(remitsDir(data))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), ".") {
			n++
		}
	}
	return n
}

// A race whose servers answer the settle route: each payee takes its
// remittance as the race settles, the payment is in its wallet before any
// pass, the next pass records it once and finishes the race, and the same
// remittance sent again is taken again and counted once.
func TestRaceRemits(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	var la, lb logs
	a := r.paidNode(&server{objs: x.st.objs}, &la, x.site)
	b := r.paidNode(&server{objs: x.st.objs}, &lb, x.site)
	for _, n := range []*node{a, b} {
		n.advertise(t, x.site)
	}
	_, beforeA := a.h.Balance()
	_, beforeB := b.h.Balance()
	id, err := x.rc.Open(ctx, x.site, offer)
	if err != nil {
		t.Fatalf("open: %v (logs %v)", err, r.logs)
	}
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("run: %v (logs %v)", err, r.logs)
	}
	rc, _ := x.rc.Race(id)
	want := storerec.Payouts(offer.Satoshis, 2)
	for i, py := range rc.Settlement.Payees {
		if !py.Remitted || py.RemitRefused != "" || py.URL == "" {
			t.Fatalf("payee %d: %+v (logs %v; node logs %s / %s)", i, py, r.logs, la.String(), lb.String())
		}
	}
	// Paid before any pass: the route took the payment into the wallet.
	byHost := map[string]*node{a.h.Identity(): a, b.h.Identity(): b}
	for _, py := range rc.Settlement.Payees {
		n := byHost[py.Host]
		before := map[*node]uint64{a: beforeA, b: beforeB}[n]
		if _, now := n.h.Balance(); now != before+want[py.Rank-1] {
			t.Fatalf("rank %d: balance %d, want %d", py.Rank, now, before+want[py.Rank-1])
		}
		if noteCount(t, n.cfg.Data) != 1 || len(n.a.Payouts()) != 0 {
			t.Fatalf("rank %d: notes %d, payouts %v", py.Rank, noteCount(t, n.cfg.Data), n.a.Payouts())
		}
	}
	// The next pass records each payment once and finishes the race.
	for _, py := range rc.Settlement.Payees {
		n := byHost[py.Host]
		_, before := n.h.Balance()
		n.a.Pass(ctx)
		pays := n.a.Payouts()
		if len(pays) != 1 || pays[0].Rank != py.Rank || pays[0].Race != id || pays[0].Satoshis != want[py.Rank-1] || pays[0].Txid != rc.Settlement.Tx.Txid {
			t.Fatalf("rank %d: payouts %+v", py.Rank, pays)
		}
		if _, after := n.h.Balance(); after != before || len(n.a.st.Races) != 0 || noteCount(t, n.cfg.Data) != 0 {
			t.Fatalf("rank %d: balance %d to %d, watching %v, notes %d", py.Rank, before, after, n.a.st.Races, noteCount(t, n.cfg.Data))
		}
		n.a.Pass(ctx)
		if len(n.a.Payouts()) != 1 {
			t.Fatalf("rank %d: a second pass: %+v", py.Rank, n.a.Payouts())
		}
	}
	// The same remittance again: taken, counted once.
	base, err := x.rc.remittance(id, &rc)
	if err != nil {
		t.Fatal(err)
	}
	py := rc.Settlement.Payees[0]
	rm := base
	rm.Rank, rm.OutputIndex, rm.DerivationSuffix = py.Rank, py.Vout, storerec.DerivationSuffix(py.Rank)
	n := byHost[py.Host]
	_, before := n.h.Balance()
	code, msg, err := postRemittance(ctx, challenge.NewClient(true), py.URL, &rm)
	if err != nil || code != http.StatusOK {
		t.Fatalf("again: %d %q %v", code, msg, err)
	}
	n.a.Pass(ctx)
	if _, after := n.h.Balance(); after != before || len(n.a.Payouts()) != 1 {
		t.Fatalf("again: balance %d to %d, payouts %+v", before, after, n.a.Payouts())
	}
	// A settled race runs again as nothing: no remittance is sent twice.
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatal(err)
	}
}

// Every part of a remittance is held to the race: each one that does not
// follow from it is refused, one whose settlement has no proof is held,
// and the route answers only a POST of a bounded body.
func TestRemittanceRefused(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	var la, lb logs
	a := r.paidNode(&server{objs: x.st.objs}, &la, x.site)
	b := r.paidNode(&server{objs: x.st.objs}, &lb, x.site)
	for _, n := range []*node{a, b} {
		n.advertise(t, x.site)
	}
	id, err := x.rc.Open(ctx, x.site, offer)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("run: %v (logs %v)", err, r.logs)
	}
	rc, _ := x.rc.Race(id)
	base, err := x.rc.remittance(id, &rc)
	if err != nil {
		t.Fatal(err)
	}
	byHost := map[string]*node{a.h.Identity(): a, b.h.Identity(): b}
	p1, p2 := rc.Settlement.Payees[0], rc.Settlement.Payees[1]
	n1 := byHost[p1.Host]
	good := base
	good.Rank, good.OutputIndex, good.DerivationSuffix = p1.Rank, p1.Vout, storerec.DerivationSuffix(p1.Rank)

	// A settlement with no proof: the same transaction, unmined.
	s, err := funding.Rebuild(rc.Settlement.Tx.RawHex, "", "")
	if err != nil {
		t.Fatal(err)
	}
	unproven, err := s.AtomicBEEF(true)
	if err != nil {
		t.Fatal(err)
	}
	other := "ab" + strings.Repeat("00", 31)
	cases := []struct {
		name string
		edit func(rm *Remittance)
		code int
		want string
	}{
		{"rank 0", func(rm *Remittance) { rm.Rank = 0 }, http.StatusBadRequest, "rank"},
		{"rank past K", func(rm *Remittance) { rm.Rank, rm.DerivationSuffix = 3, storerec.DerivationSuffix(3) }, http.StatusBadRequest, "rank"},
		{"suffix of another rank", func(rm *Remittance) { rm.DerivationSuffix = storerec.DerivationSuffix(2) }, http.StatusBadRequest, "suffix"},
		{"prefix of another race", func(rm *Remittance) { rm.DerivationPrefix = storerec.DerivationPrefix([32]byte{1}) }, http.StatusBadRequest, "prefix"},
		{"another sender", func(rm *Remittance) { rm.SenderIdentityKey = a.h.Identity() }, http.StatusBadRequest, "sender"},
		{"another payee's output", func(rm *Remittance) {
			rm.Rank, rm.OutputIndex, rm.DerivationSuffix = p2.Rank, p2.Vout, storerec.DerivationSuffix(p2.Rank)
		}, http.StatusBadRequest, "does not pay"},
		{"no such output", func(rm *Remittance) { rm.OutputIndex = 9 }, http.StatusBadRequest, "no output"},
		{"another race", func(rm *Remittance) { rm.Race = other }, http.StatusBadRequest, "not race"},
		{"another site", func(rm *Remittance) { rm.Site = other }, http.StatusBadRequest, "another site"},
		{"the terms as the settlement", func(rm *Remittance) { rm.Transaction = rm.Terms }, http.StatusBadRequest, "does not spend"},
		{"not base64", func(rm *Remittance) { rm.Transaction = "%%" }, http.StatusBadRequest, "base64"},
		{"not BEEF", func(rm *Remittance) { rm.Terms = base64.StdEncoding.EncodeToString([]byte("not a transaction")) }, http.StatusBadRequest, "BEEF"},
		{"unmined", func(rm *Remittance) { rm.Transaction = base64.StdEncoding.EncodeToString(unproven) }, http.StatusAccepted, "no proof"},
	}
	client := challenge.NewClient(true)
	for _, c := range cases {
		rm := good
		c.edit(&rm)
		code, msg, err := postRemittance(ctx, client, p1.URL, &rm)
		if err != nil || code != c.code || !strings.Contains(msg, c.want) {
			t.Errorf("%s: %d %q %v, want %d %q", c.name, code, msg, err, c.code, c.want)
		}
	}
	if noteCount(t, n1.cfg.Data) != 1 {
		t.Fatalf("after the refusals: notes %d", noteCount(t, n1.cfg.Data))
	}
	// The route: a POST only, of a bounded body, of JSON.
	res, err := http.Get(p1.URL + web.SettlePath)
	if err != nil || res.StatusCode != http.StatusMethodNotAllowed || res.Header.Get("Allow") != "POST" {
		t.Fatalf("GET: %v %v", res, err)
	}
	res.Body.Close()
	big := bytes.Repeat([]byte("a"), MaxRemittance+1)
	res, err = http.Post(p1.URL+web.SettlePath, "application/json", bytes.NewReader(big))
	if err != nil || res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("a body past the bound: %v %v", res, err)
	}
	res.Body.Close()
	res, err = http.Post(p1.URL+web.SettlePath, "application/json", strings.NewReader("[1,2]"))
	if err != nil || res.StatusCode != http.StatusBadRequest {
		t.Fatalf("not a remittance: %v %v", res, err)
	}
	res.Body.Close()
	// The remittance itself, after all of them.
	code, msg, err := postRemittance(ctx, client, p1.URL, &good)
	if err != nil || code != http.StatusOK {
		t.Fatalf("the remittance itself: %d %q %v", code, msg, err)
	}
}

// The route checks a bounded number of remittances a minute, from
// everyone.
func TestRemitLimit(t *testing.T) {
	var l limiter
	now := time.Unix(1_800_000_000, 0)
	for i := 0; i < remitsPerMinute; i++ {
		if !l.take(now, remitsPerMinute) {
			t.Fatalf("refused at %d", i)
		}
	}
	if l.take(now.Add(59*time.Second), remitsPerMinute) {
		t.Fatal("one past the bound was taken")
	}
	if !l.take(now.Add(time.Minute), remitsPerMinute) {
		t.Fatal("the next minute was refused")
	}
}

// A payee whose server has no settle route refuses the remittance (404):
// it is not sent again, and the server finds its payment from the spend.
func TestRemitNoRoute(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	a := r.node(r.serve(&server{objs: x.st.objs}), x.site)
	a.advertise(t, x.site)
	o := offer
	o.K = 1
	id, err := x.rc.Open(ctx, x.site, o)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("run: %v (logs %v)", err, r.logs)
	}
	rc, _ := x.rc.Race(id)
	py := rc.Settlement.Payees[0]
	if py.Remitted || !strings.HasPrefix(py.RemitRefused, "404") || py.RemitTries != 0 {
		t.Fatalf("payee: %+v", py)
	}
	_, before := a.h.Balance()
	a.a.Pass(ctx)
	if _, after := a.h.Balance(); after != before+o.Satoshis || len(a.a.Payouts()) != 1 {
		t.Fatalf("the scan: %d to %d, %+v (logs %v)", before, after, a.a.Payouts(), r.logs)
	}
}
