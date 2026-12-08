package web

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lightwebinc/bcommon/lookup"

	"github.com/lightwebinc/bweb/internal/sitetest"
	"github.com/lightwebinc/bweb/siterec"
)

const recBucket = "docs-kqjfmxqhtp" // the rig's bucket, by its S3 name

// engine stands in for the node's engine: per site, the outputs it answers
// or the error it fails with.
type engine struct {
	outs map[string][]lookup.Output
	err  error
}

func (e *engine) ask(_ context.Context, site string) ([]lookup.Output, error) {
	if e.err != nil {
		return nil, e.err
	}
	return e.outs[site], nil
}

func recordServer(t *testing.T, sites ...Site) (*Server, *Records, *engine, *[]string) {
	t.Helper()
	st := &memStore{m: map[string][]byte{
		recBucket + "/index.html":     []byte("home"),
		recBucket + "/start.html":     []byte("start"),
		recBucket + "/missing.html":   []byte("gone"),
		recBucket + "/css/site.css":   []byte("body{}"),
		"static_bucket/index.html":    []byte("static"),
		"other-qwhzmxktpv/index.html": []byte("other"),
	}}
	cfg := &Config{Listen: ":0", Store: StoreConfig{Endpoint: "http://x", AccessKey: "k", Secret: "s"},
		Engine: EngineConfig{URL: "http://127.0.0.1:8280"}, Sites: sites}
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(cfg, st, &Deny{})
	var lines []string
	srv.logf = func(f string, _ ...any) { lines = append(lines, f) }
	rec := NewRecords(cfg, srv)
	if rec == nil {
		t.Fatal("no record sites")
	}
	rec.logf = func(f string, _ ...any) { lines = append(lines, f) }
	e := &engine{outs: map[string][]lookup.Output{}}
	rec.ask = e.ask
	return srv, rec, e, &lines
}

func want(t *testing.T, w *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if w.Code != status || (body != "" && strings.TrimSpace(w.Body.String()) != body) {
		t.Fatalf("got %d %q, want %d %q", w.Code, w.Body.String(), status, body)
	}
}

func siteHex(r *sitetest.Rig) string { return hex.EncodeToString(r.Site[:]) }

// A site with no bucket in the configuration is served from its record,
// follows the record token by token, stops when the site has no token and
// stands through an engine that does not answer.
func TestSiteFromRecord(t *testing.T) {
	r := sitetest.NewRig(t)
	id := siteHex(r)
	srv, rec, e, _ := recordServer(t, Site{ID: id})
	ctx := context.Background()

	rec.Poll(ctx)
	want(t, get(srv, "GET", "docs.example.com", "/"), 404, "no such site") // no token yet

	s0 := r.SiteRecord(0, [32]byte{})
	tok0, beef0 := r.Token(s0, r.Tree, 0)
	e.outs[id] = []lookup.Output{{Beef: beef0, OutputIndex: 0}}
	rec.Poll(ctx)
	want(t, get(srv, "GET", "docs.example.com", "/"), 200, "home")
	want(t, get(srv, "GET", "docs.example.com", "/nothing"), 404, "not found")

	// The next token: another name, index, error document and a header rule.
	s1 := r.SiteRecord(1, [32]byte(*tok0.TxID()))
	s1.Hosts = []string{"www.example.com"}
	s1.Index, s1.Error = "start.html", "missing.html"
	s1.Headers = []siterec.Rule{{Prefix: "/css/", Set: []siterec.Header{{Name: "Cache-Control", Value: "max-age=60"}}}}
	_, beef1 := r.Token(s1, tok0, 0)
	e.outs[id] = []lookup.Output{{Beef: beef1, OutputIndex: 0}}
	rec.Poll(ctx)
	want(t, get(srv, "GET", "docs.example.com", "/"), 404, "no such site")
	want(t, get(srv, "GET", "www.example.com", "/"), 200, "start")
	want(t, get(srv, "GET", "www.example.com", "/nothing"), 404, "gone")
	if w := get(srv, "GET", "www.example.com", "/css/site.css"); w.Header().Get("Cache-Control") != "max-age=60" {
		t.Fatalf("header rule not applied: %v", w.Header())
	}

	// The engine stops answering: the last settings stand.
	e.err = errors.New("connection refused")
	rec.Poll(ctx)
	want(t, get(srv, "GET", "www.example.com", "/"), 200, "start")

	// The site is closed: no token, not served.
	e.err, e.outs[id] = nil, nil
	rec.Poll(ctx)
	want(t, get(srv, "GET", "www.example.com", "/"), 404, "no such site")
}

// A record that is not public is not served.
func TestRecordNotPublic(t *testing.T) {
	r := sitetest.NewRig(t)
	id := siteHex(r)
	srv, rec, e, _ := recordServer(t, Site{ID: id})
	s0 := r.SiteRecord(0, [32]byte{})
	s0.Public = false
	_, beef0 := r.Token(s0, r.Tree, 0)
	e.outs[id] = []lookup.Output{{Beef: beef0, OutputIndex: 0}}
	rec.Poll(context.Background())
	want(t, get(srv, "GET", "docs.example.com", "/"), 404, "no such site")
}

// An answer that is not the site's own token changes nothing: another
// site's token, a wrong output index, bytes that are no BEEF.
func TestRecordNotTheSites(t *testing.T) {
	r := sitetest.NewRig(t)
	id := siteHex(r)
	srv, rec, e, lines := recordServer(t, Site{ID: id})
	ctx := context.Background()
	_, beef0 := r.Token(r.SiteRecord(0, [32]byte{}), r.Tree, 0)
	e.outs[id] = []lookup.Output{{Beef: beef0, OutputIndex: 0}}
	rec.Poll(ctx)
	want(t, get(srv, "GET", "docs.example.com", "/"), 200, "home")

	other := sitetest.NewRig(t)
	other.Owner = sitetest.NewParty(t, 31)
	so := other.SiteRecord(0, [32]byte{})
	so.Bucket = "other_qwhzmxktpv"
	// A token whose record names another site id (signed by its own owner).
	so.Site = siterec.SiteID(other.Owner.ID, so.OriginTxid, so.OriginVout)
	foreign := *other
	foreign.Site = so.Site
	_, beefOther := foreign.Token(so, other.Tree, 0)
	for name, outs := range map[string][]lookup.Output{
		"another site": {{Beef: beefOther, OutputIndex: 0}},
		"wrong output": {{Beef: beef0, OutputIndex: 1}},
		"not a BEEF":   {{Beef: []byte("junk"), OutputIndex: 0}},
	} {
		e.outs[id] = outs
		rec.Poll(ctx)
		if w := get(srv, "GET", "docs.example.com", "/"); w.Code != 200 || strings.TrimSpace(w.Body.String()) != "home" {
			t.Fatalf("%s: got %d %q; the last settings should stand", name, w.Code, w.Body.String())
		}
	}
	if len(*lines) < 2 {
		t.Fatalf("the refusals were not logged: %v", *lines)
	}
}

// Names: the configuration's bind over a record's claim; a name two
// records claim and nobody binds is served by neither.
func TestRecordNames(t *testing.T) {
	a, b := sitetest.NewRig(t), sitetest.NewRig(t)
	b.Owner = sitetest.NewParty(t, 41)
	b.Site = siterec.SiteID(b.Owner.ID, [32]byte(*b.Tree.TxID()), 0)
	ida, idb := siteHex(a), siteHex(b)

	token := func(r *sitetest.Rig, bucket string, hosts ...string) []lookup.Output {
		s := r.SiteRecord(0, [32]byte{})
		s.Site, s.Bucket, s.Hosts = r.Site, bucket, hosts
		_, beef := r.Token(s, r.Tree, 0)
		return []lookup.Output{{Beef: beef, OutputIndex: 0}}
	}
	ctx := context.Background()

	// Both records claim shared.example.com; a also claims a.example.com.
	srv, rec, e, _ := recordServer(t, Site{ID: ida}, Site{ID: idb})
	e.outs[ida] = token(a, "docs_kqjfmxqhtp", "a.example.com", "shared.example.com")
	e.outs[idb] = token(b, "other_qwhzmxktpv", "shared.example.com")
	rec.Poll(ctx)
	want(t, get(srv, "GET", "a.example.com", "/"), 200, "home")
	want(t, get(srv, "GET", "shared.example.com", "/"), 404, "no such site")

	// The node binds the shared name to b: b serves it, whatever a claims.
	srv, rec, e, _ = recordServer(t, Site{ID: ida}, Site{ID: idb, Hosts: []string{"shared.example.com"}})
	e.outs[ida] = token(a, "docs_kqjfmxqhtp", "a.example.com", "shared.example.com")
	e.outs[idb] = token(b, "other_qwhzmxktpv", "b.example.com")
	rec.Poll(ctx)
	want(t, get(srv, "GET", "shared.example.com", "/"), 200, "other")
	want(t, get(srv, "GET", "b.example.com", "/"), 404, "no such site") // b's own claim is not bound
	want(t, get(srv, "GET", "a.example.com", "/"), 200, "home")

	// A bound name stays bound while its site has no token: a's claim
	// never takes it meanwhile.
	e.outs[idb] = nil
	rec.Poll(ctx)
	want(t, get(srv, "GET", "shared.example.com", "/"), 404, "no such site")

	// A site of the configuration file keeps its name over a record's claim.
	srv, rec, e, _ = recordServer(t, Site{ID: "static", Bucket: "static_bucket", Hosts: []string{"a.example.com"}, Public: true}, Site{ID: ida})
	e.outs[ida] = token(a, "docs_kqjfmxqhtp", "a.example.com", "www.example.com")
	rec.Poll(ctx)
	want(t, get(srv, "GET", "a.example.com", "/"), 200, "static")
	want(t, get(srv, "GET", "www.example.com", "/"), 200, "home")
}

// A host that advertises loads: its URL and place are checked as an
// advertisement carries them, and it needs the engine.
func TestHostAdvertiseConfig(t *testing.T) {
	dir := t.TempDir()
	base := `"data":"` + dir + `","network":"main"`
	for name, tc := range map[string]struct {
		engine, host string
		ok           bool
	}{
		"advertises":          {`"engine":{"url":"http://127.0.0.1:8280"},`, base + `,"url":"https://node1.example.net","location":"LAX","country":"US","subdivision":"US-CA"`, true},
		"no subdivision":      {`"engine":{"url":"http://127.0.0.1:8280"},`, base + `,"url":"https://node1.example.net:8443","location":"LAX","country":"US"`, true},
		"no engine":           {``, base + `,"url":"https://node1.example.net","location":"LAX","country":"US"`, false},
		"a path in the url":   {`"engine":{"url":"http://127.0.0.1:8280"},`, base + `,"url":"https://node1.example.net/x","location":"LAX","country":"US"`, false},
		"no location":         {`"engine":{"url":"http://127.0.0.1:8280"},`, base + `,"url":"https://node1.example.net","country":"US"`, false},
		"another country's":   {`"engine":{"url":"http://127.0.0.1:8280"},`, base + `,"url":"https://node1.example.net","location":"LAX","country":"US","subdivision":"CA-ON"`, false},
		"a place, no url":     {`"engine":{"url":"http://127.0.0.1:8280"},`, base + `,"location":"LAX"`, false},
		"advertise unknown":   {`"engine":{"url":"http://127.0.0.1:8280"},`, base + `,"url":"https://node1.example.net","location":"LAX","country":"US","advertise":"sometimes"`, false},
		"term too short":      {`"engine":{"url":"http://127.0.0.1:8280"},`, base + `,"url":"https://node1.example.net","location":"LAX","country":"US","term_seconds":60`, false},
		"renew past the term": {`"engine":{"url":"http://127.0.0.1:8280"},`, base + `,"url":"https://node1.example.net","location":"LAX","country":"US","term_seconds":600,"renew_before_seconds":600`, false},
	} {
		p := filepath.Join(t.TempDir(), "bweb.json")
		body := `{"listen":":8480",` + tc.engine + `"store":{"endpoint":"http://127.0.0.1:9000","access_key":"k","secret":"s"},"host":{` + tc.host + `}}`
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := LoadConfig(p)
		if (err == nil) != tc.ok {
			t.Fatalf("%s: %v", name, err)
		}
		if tc.ok && (c.Host.Advertise != "terms" || c.Host.TermSeconds != 86400 || c.Host.RenewBeforeSeconds != 21600) {
			t.Fatalf("%s: defaults %+v", name, c.Host)
		}
	}
}

func TestRecordSiteConfig(t *testing.T) {
	id := strings.Repeat("ab", 32)
	for name, tc := range map[string]struct {
		engine string
		site   string
		ok     bool
	}{
		"record site":       {`"engine":{"url":"http://127.0.0.1:8280"},`, `{"id":"` + id + `"}`, true},
		"bound names":       {`"engine":{"url":"http://127.0.0.1:8280"},`, `{"id":"` + id + `","hosts":["www.example.com"]}`, true},
		"no engine":         {``, `{"id":"` + id + `"}`, false},
		"id not a site id":  {`"engine":{"url":"http://127.0.0.1:8280"},`, `{"id":"docs"}`, false},
		"upper-case id":     {`"engine":{"url":"http://127.0.0.1:8280"},`, `{"id":"` + strings.ToUpper(id) + `"}`, false},
		"settings in file":  {`"engine":{"url":"http://127.0.0.1:8280"},`, `{"id":"` + id + `","index":"home.html"}`, false},
		"empty hosts":       {`"engine":{"url":"http://127.0.0.1:8280"},`, `{"id":"` + id + `","hosts":[]}`, false},
		"named twice":       {`"engine":{"url":"http://127.0.0.1:8280"},`, `{"id":"` + id + `"},{"id":"` + id + `"}`, false},
		"ask ttl too short": {`"engine":{"url":"http://127.0.0.1:8280","ask_topics":true,"ask_ttl_seconds":5},`, `{"id":"` + id + `"}`, false},
		"ask ttl too long":  {`"engine":{"url":"http://127.0.0.1:8280","ask_ttl_seconds":700000},`, `{"id":"` + id + `"}`, false},
		"refresh too short": {`"engine":{"url":"http://127.0.0.1:8280","refresh_ms":10},`, `{"id":"` + id + `"}`, false},
	} {
		p := filepath.Join(t.TempDir(), "bweb.json")
		body := `{"listen":":8480",` + tc.engine + `"store":{"endpoint":"http://127.0.0.1:9000","access_key":"k","secret":"s"},"sites":[` + tc.site + `]}`
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := LoadConfig(p)
		if (err == nil) != tc.ok {
			t.Fatalf("%s: %v", name, err)
		}
		if tc.ok && c.Engine.RefreshMS != 2000 {
			t.Fatalf("%s: refresh %d", name, c.Engine.RefreshMS)
		}
	}
}

// Sites on demand: a record's bucket is handed to the store once, and the
// site is served only after the store takes it; one the store refuses is
// tried again at the next poll.
func TestRecordAddsItsBucket(t *testing.T) {
	r := sitetest.NewRig(t)
	id := siteHex(r)
	srv, rec, e, _ := recordServer(t, Site{ID: id})
	ctx := context.Background()
	var asked []string
	refuse := true
	rec.AddBucket = func(bucket, owner, bid string) error {
		asked = append(asked, bucket+":"+owner+":"+bid)
		if refuse {
			return errors.New("not now")
		}
		return nil
	}
	s0 := r.SiteRecord(0, [32]byte{})
	_, beef0 := r.Token(s0, r.Tree, 0)
	e.outs[id] = []lookup.Output{{Beef: beef0, OutputIndex: 0}}
	rec.Poll(ctx)
	want(t, get(srv, "GET", "docs.example.com", "/"), 404, "no such site")
	refuse = false
	rec.Poll(ctx)
	want(t, get(srv, "GET", "docs.example.com", "/"), 200, "home")
	rec.Poll(ctx)
	wantB := SiteBucket(s0)
	if len(asked) != 2 || asked[0] != wantB || asked[1] != wantB {
		t.Fatalf("asked %v, want %s twice (refused, then taken) and no more", asked, wantB)
	}
}
