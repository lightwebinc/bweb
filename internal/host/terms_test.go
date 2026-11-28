package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lightwebinc/bstore/storerec"

	"github.com/lightwebinc/bweb/internal/web"
)

func TestPrice(t *testing.T) {
	for _, c := range []struct {
		t          web.TermsConfig
		size, term uint64
		want       uint64
	}{
		{web.TermsConfig{Minimum: 500}, 0, 3600, 500},
		{web.TermsConfig{Minimum: 500}, gib, 86400, 500},
		{web.TermsConfig{PerGiBDay: 240}, gib, 86400, 240},
		{web.TermsConfig{PerGiBDay: 240}, gib, 3600, 10},
		{web.TermsConfig{PerGiBDay: 240}, gib + 1, 3600, 11}, // rounded up
		{web.TermsConfig{PerGiBDay: 240, Minimum: 50}, gib, 3600, 50},
		{web.TermsConfig{PerGiBDay: 1}, 1, 1, 1},
		{web.TermsConfig{PerGiBDay: math.MaxUint64}, math.MaxUint64, 366 * 86400, math.MaxUint64},
	} {
		if got := Price(&c.t, c.size, c.term); got != c.want {
			t.Errorf("%+v, %d bytes, %d s: %d, want %d", c.t, c.size, c.term, got, c.want)
		}
	}
}

// termsNode is a web node advertising in terms mode, under its own terms.
func (r *rig) termsNode(terms web.TermsConfig, size func(context.Context, string) (uint64, error), sites ...string) *node {
	r.t.Helper()
	cfg := r.cfg
	cfg.Data, cfg.URL, cfg.Advertise = r.wallet(), "https://node.example.net", "terms"
	if terms.MinDepth == 0 {
		terms.MinDepth = 1
	}
	cfg.Terms = &terms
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
	a.SiteBytes = size
	return &node{a: a, h: h, cfg: cfg}
}

// A node in terms mode advertises a site only while an open race of the
// site's owner meets its own terms: its lowest paid rank gets the node's
// price for the site's size and the term, the terms are deep enough, and
// the site is no larger than the node takes. Its terms are published.
func TestAdvertiseTerms(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	low := storerec.Payouts(offer.Satoshis, int(offer.K))[offer.K-1]
	sized := func(n uint64) func(context.Context, string) (uint64, error) {
		return func(context.Context, string) (uint64, error) { return n, nil }
	}
	perDay := low * 86400 / offer.Term // a GiB for the offer's term costs exactly low
	nodes := map[string]*node{
		"asks one more":        r.termsNode(web.TermsConfig{Minimum: low + 1}, nil, x.site),
		"asks the lowest":      r.termsNode(web.TermsConfig{Minimum: low}, nil, x.site),
		"too shallow":          r.termsNode(web.TermsConfig{MinDepth: 3}, nil, x.site),
		"a GiB at its price":   r.termsNode(web.TermsConfig{PerGiBDay: perDay}, sized(gib), x.site),
		"a GiB and one byte":   r.termsNode(web.TermsConfig{PerGiBDay: perDay}, sized(gib+1), x.site),
		"larger than it takes": r.termsNode(web.TermsConfig{LargestSite: gib}, sized(gib+1), x.site),
		"size unknown":         r.termsNode(web.TermsConfig{PerGiBDay: 1}, func(context.Context, string) (uint64, error) { return 0, errors.New("no listing") }, x.site),
	}
	// No race: nobody advertises.
	for name, n := range nodes {
		n.a.Pass(ctx)
		if _, ok := n.a.Ads()[x.site]; ok {
			t.Fatalf("%s advertised with no race open", name)
		}
	}
	if _, err := x.rc.Open(ctx, x.site, offer); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"asks the lowest": true, "a GiB at its price": true}
	// "too shallow" first: each node that advertises mines a block, which
	// deepens the terms for every node after it.
	order := []string{"too shallow"}
	for name := range nodes {
		if name != "too shallow" {
			order = append(order, name)
		}
	}
	for _, name := range order {
		n := nodes[name]
		n.a.Pass(ctx)
		_, ok := n.a.Ads()[x.site]
		if ok != want[name] {
			t.Fatalf("%s: advertised %t, want %t (logs %v)", name, ok, want[name], r.logs)
		}
	}
	for _, s := range []string{"asks " + fmt.Sprint(low+1), "not yet 3 block(s) deep", "more than the", "size is not known"} {
		if !strings.Contains(strings.Join(r.logs, "\n"), s) {
			t.Fatalf("no log says %q: %v", s, r.logs)
		}
	}
	// Deep enough once two more blocks are mined (the advertisements since
	// have mined some already).
	if _, err := r.chain.Generate(2, "mfWxJ45yp2SFn7UciZyNpvDKrzbhyfKrY8"); err != nil {
		t.Fatal(err)
	}
	n := nodes["too shallow"]
	n.a.Pass(ctx)
	if _, ok := n.a.Ads()[x.site]; !ok {
		t.Fatalf("not advertised at depth 3 (logs %v)", r.logs)
	}

	// The document: the node's terms, its place and its settle route.
	rec := httptest.NewRecorder()
	nodes["asks the lowest"].a.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, web.TermsPath, nil))
	var doc struct {
		Service  string
		Terms    int
		Settle   string
		Location map[string]string
		Hosting  struct{ Minimum, PerGiBDay, LargestSite, MinDepth uint64 }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil || rec.Code != http.StatusOK || doc.Service != "bweb" || doc.Terms != 1 ||
		doc.Hosting.Minimum != low || doc.Hosting.MinDepth != 1 || doc.Settle != web.SettlePath || doc.Location["location"] != "LAX" {
		t.Fatalf("terms: %d %s %v", rec.Code, rec.Body, err)
	}
	rec = httptest.NewRecorder()
	nodes["asks the lowest"].a.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, web.TermsPath, nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST terms: %d", rec.Code)
	}
}

// A node in terms mode that a race paid goes on advertising the site
// through the term it was paid for, after the race has closed, so the
// publisher can audit it; past the term it stops.
func TestAdvertisePaidTerm(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	n := r.node(r.serve(&server{objs: x.st.objs}), x.site)
	n.cfg.Advertise = "terms"
	n.a.cfg.Advertise = "terms"
	o := offer
	o.K, o.Term = 1, 2*86400
	id, err := x.rc.Open(ctx, x.site, o)
	if err != nil {
		t.Fatal(err)
	}
	first := n.advertise(t, x.site)
	if err := x.rc.Run(ctx, id, RunOptions{}); err != nil {
		t.Fatalf("run: %v (logs %v)", err, r.logs)
	}
	n.a.Pass(ctx) // takes its payment from the spend
	pays := n.a.Payouts()
	if len(pays) != 1 || pays[0].Until != r.now.Unix()+int64(o.Term) {
		t.Fatalf("payouts %+v", pays)
	}
	// The paid term outlives the payment's own row: the state keeps only
	// the newest payments of all sites.
	n.a.st.Payouts = nil
	// Inside the renewal margin, with the race closed: renewed all the same.
	r.now = time.Unix(int64(first.Expiry)-int64(n.cfg.RenewBeforeSeconds)+10, 0)
	n.a.Pass(ctx)
	renewed := n.a.Ads()[x.site]
	if renewed.Txid == first.Txid || renewed.Expiry <= first.Expiry || !renewed.Published {
		t.Fatalf("not renewed in the paid term: %+v (logs %v)", renewed, r.logs)
	}
	// Past the paid term, with no race open: not renewed.
	r.now = time.Unix(max(pays[0].Until, int64(renewed.Expiry))+10, 0)
	n.a.Pass(ctx)
	if got := n.a.Ads()[x.site]; got.Txid != renewed.Txid {
		t.Fatalf("renewed past the paid term: %+v", got)
	}
}

// A site's size is listed at most every sizeFor; a listing that fails is
// not tried again for failFor, and the last size stands for staleFor.
func TestSiteBytesKept(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	calls, fail := 0, false
	a := &Advertiser{Now: func() time.Time { return now }, SiteBytes: func(context.Context, string) (uint64, error) {
		calls++
		if fail {
			return 0, errors.New("no listing")
		}
		return 100, nil
	}}
	ctx := context.Background()
	got := func(want uint64, wantErr bool, wantCalls int) {
		t.Helper()
		n, err := a.siteBytes(ctx, "s")
		if n != want || (err != nil) != wantErr || calls != wantCalls {
			t.Fatalf("%d %v after %d calls; want %d, error %t, %d calls", n, err, calls, want, wantErr, wantCalls)
		}
	}
	got(100, false, 1)
	got(100, false, 1) // kept
	now, fail = now.Add(sizeFor), true
	got(100, false, 2) // the listing failed: the last size stands
	got(100, false, 2) // and is not tried again for failFor
	now = now.Add(staleFor)
	got(0, true, 3) // too old to stand
	got(0, true, 3)
	now, fail = now.Add(failFor), false
	got(100, false, 4)
}
