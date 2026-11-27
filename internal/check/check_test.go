package check

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lightwebinc/bweb/siterec"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightwebinc/bcommon/engineask"
	"github.com/lightwebinc/bcommon/lookup"

	"github.com/lightwebinc/bweb/challenge"
	"github.com/lightwebinc/bweb/internal/sitetest"
	"github.com/lightwebinc/bweb/internal/web"
)

// content is the site's objects, by key.
var content = map[string][]byte{"index.html": []byte("<h1>home</h1>"), "404.html": []byte("<h1>not here</h1>"),
	"css/site.css": []byte("body{}"), "js/app.js": []byte("console.log(1)")}

func etagOf(b []byte) string {
	h := sha256.Sum256(b)
	return `"` + hex.EncodeToString(h[:8]) + `"`
}

// store is the node's gateway over content.
type store struct {
	fail     atomic.Bool // lists and reads fail
	failRead atomic.Bool // reads fail, listings do not
	lists    atomic.Int64
}

func (s *store) List(_ context.Context, _, after string) ([]challenge.Object, bool, error) {
	if s.fail.Load() {
		return nil, false, errors.New("store down")
	}
	s.lists.Add(1)
	var keys []string
	for k := range content {
		if k > after {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var out []challenge.Object
	for _, k := range keys {
		out = append(out, challenge.Object{Key: k, ETag: etagOf(content[k]), Size: uint64(len(content[k]))})
	}
	return out, false, nil
}

func (s *store) Read(_ context.Context, _, key string, head bool, _ http.Header) (*challenge.Answer, error) {
	if s.fail.Load() || s.failRead.Load() {
		return nil, errors.New("store down")
	}
	b, ok := content[key]
	if !ok {
		return &challenge.Answer{Status: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	a := &challenge.Answer{Status: http.StatusOK, Header: http.Header{}}
	a.Header.Set("ETag", etagOf(b))
	a.Header.Set("Content-Length", fmt.Sprint(len(b)))
	if head {
		b = nil
	}
	a.Body = io.NopCloser(bytes.NewReader(b))
	return a, nil
}

// server is a web server over content for the site's host name; wrong
// answers other bytes.
type server struct {
	wrong bool
	delay atomic.Int64 // nanoseconds before each answer
	hits  atomic.Int64
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.hits.Add(1)
	time.Sleep(time.Duration(s.delay.Load()))
	if r.Host != "docs.example.com" {
		http.Error(w, "no such site", http.StatusNotFound)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/")
	if key == "" || strings.HasSuffix(key, "/") {
		key += "index.html"
	}
	b, ok := content[key]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write(content["404.html"])
		return
	}
	if s.wrong {
		b = append([]byte{b[0] ^ 1}, b[1:]...)
	}
	w.Header().Set("ETag", etagOf(content[key]))
	_, _ = w.Write(b)
}

// pair serves good at 127.0.0.1 and bad at 127.0.0.2, on one port.
func pair(t *testing.T) (good, bad *server, port int) {
	t.Helper()
	good, bad = &server{}, &server{wrong: true}
	for range 20 {
		l1, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port = l1.Addr().(*net.TCPAddr).Port
		l2, err := net.Listen("tcp", net.JoinHostPort("127.0.0.2", strconv.Itoa(port)))
		if err != nil {
			_ = l1.Close()
			continue
		}
		for _, p := range []struct {
			l net.Listener
			h http.Handler
		}{{l1, good}, {l2, bad}} {
			s := httptest.NewUnstartedServer(p.h)
			s.Listener = p.l
			s.Start()
			t.Cleanup(s.Close)
		}
		return good, bad, port
	}
	t.Skip("no port free on both 127.0.0.1 and 127.0.0.2")
	return nil, nil, 0
}

// rig is a checker over one site's record and advertisements.
type rig struct {
	t       *testing.T
	r       *sitetest.Rig
	hex     string
	c       *Checker
	st      *store
	h       http.Handler
	metrics *web.Metrics

	mu      sync.Mutex
	outs    map[string][]lookup.Output // by kind
	lookErr error
}

func newRig(t *testing.T) *rig {
	r := sitetest.NewRig(t)
	g := &rig{t: t, r: r, hex: hex.EncodeToString(r.Site[:]), st: &store{}, outs: map[string][]lookup.Output{}}
	_, beef := r.Token(r.SiteRecord(0, [32]byte{}), r.Tree, 0)
	g.outs["site"] = []lookup.Output{{Beef: beef, OutputIndex: 0}}
	_, loop, _ := net.ParseCIDR("127.0.0.0/8")
	g.metrics = web.NewMetrics("test")
	g.c = &Checker{Ref: g.st, Headers: r.C, Private: []*net.IPNet{loop}, Metrics: NewMetrics(g.metrics.Registerer()),
		Lookup: func(_ context.Context, q map[string]string) ([]lookup.Output, error) {
			g.mu.Lock()
			defer g.mu.Unlock()
			if q["site"] != g.hex && q["site"] != "" {
				return nil, nil
			}
			return g.outs[q["kind"]], g.lookErr
		}}
	return g
}

func (g *rig) handler() http.Handler {
	if g.h == nil {
		g.h = g.c.Handler()
	}
	return g.h
}

// get asks the checker and answers the status and the decoded body.
func (g *rig) get(path string, header ...string) (int, Answer, string) {
	g.t.Helper()
	return g.getCtx(context.Background(), path, header...)
}

func (g *rig) getCtx(ctx context.Context, path string, header ...string) (int, Answer, string) {
	req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	if len(header) == 2 {
		req.Header.Set(header[0], header[1])
	}
	rec := httptest.NewRecorder()
	g.handler().ServeHTTP(rec, req)
	var a Answer
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
			g.t.Fatalf("%s: %v", rec.Body, err)
		}
	}
	return rec.Code, a, rec.Body.String()
}

func (g *rig) checkPath(port int, extra string, addrs ...string) string {
	q := "/v1/check?site=" + g.hex + "&port=" + strconv.Itoa(port)
	for _, a := range addrs {
		q += "&addr=" + a
	}
	return q + extra
}

func (g *rig) scrape() string {
	rec := httptest.NewRecorder()
	g.metrics.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}

// A good server passes and a bad one fails, each challenged at its exact
// address with the site's host name.
func TestCheckGoodAndBad(t *testing.T) {
	g := newRig(t)
	good, bad, port := pair(t)
	code, a, body := g.get(g.checkPath(port, "", "127.0.0.1", "127.0.0.2"))
	if code != http.StatusOK || a.Site != g.hex || len(a.Servers) != 2 {
		t.Fatalf("%d %s", code, body)
	}
	p, f := a.Servers[0], a.Servers[1]
	if !p.Pass || p.Address != "127.0.0.1" || p.Port != port || p.URL != fmt.Sprintf("http://127.0.0.1:%d", port) || p.Samples != 3 || p.Passed != 3 || p.Reason != "" {
		t.Fatalf("good %+v", p)
	}
	if _, err := time.Parse(time.RFC3339, p.Checked); err != nil {
		t.Fatalf("checked %q", p.Checked)
	}
	if f.Pass || f.Address != "127.0.0.2" || f.Reason == "" || f.Passed == f.Samples {
		t.Fatalf("bad %+v", f)
	}
	if good.hits.Load() == 0 || bad.hits.Load() == 0 {
		t.Fatal("a server was not read")
	}
	m := g.scrape()
	for _, want := range []string{`bweb_check_challenges_total{result="passed"} 1`, `bweb_check_challenges_total{result="failed"} 1`,
		`bweb_check_requests_total{code="200",endpoint="check"} 1`, "bweb_check_challenge_seconds_count 2"} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics lack %s", want)
		}
	}
	// One listing served both challenges.
	if n := g.st.lists.Load(); n != 1 {
		t.Errorf("%d listings", n)
	}
}

// A private address is refused unread unless a configured range allows
// it.
func TestCheckPrivateRefused(t *testing.T) {
	g := newRig(t)
	g.c.Private = nil
	good, _, port := pair(t)
	code, a, body := g.get(g.checkPath(port, "", "127.0.0.1"))
	if code != http.StatusOK || len(a.Servers) != 1 {
		t.Fatalf("%d %s", code, body)
	}
	s := a.Servers[0]
	if s.Pass || s.Samples != 0 || !strings.Contains(s.Reason, "check.private") {
		t.Fatalf("%+v", s)
	}
	if good.hits.Load() != 0 {
		t.Fatal("a refused address was dialed")
	}
}

// A verdict is kept for the cache's time, per site, address and port;
// fresh=1 challenges again, and so does a verdict past its time.
func TestCheckCacheAndFresh(t *testing.T) {
	g := newRig(t)
	now := time.Unix(1_900_000_000, 0)
	var mu sync.Mutex
	g.c.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	g.c.CacheTTL = 30 * time.Second
	good, _, port := pair(t)
	path := g.checkPath(port, "", "127.0.0.1")
	_, a1, _ := g.get(path)
	hits := good.hits.Load()
	_, a2, _ := g.get(path)
	if good.hits.Load() != hits || !reflect.DeepEqual(a1, a2) {
		t.Fatal("a cached verdict was challenged again")
	}
	if !strings.Contains(g.scrape(), "bweb_check_cache_hits_total 1") {
		t.Error("the cache hit is not counted")
	}
	g.get(path + "&fresh=1")
	if good.hits.Load() == hits {
		t.Fatal("fresh=1 did not challenge")
	}
	hits = good.hits.Load()
	mu.Lock()
	now = now.Add(31 * time.Second)
	mu.Unlock()
	g.get(path)
	if good.hits.Load() == hits {
		t.Fatal("a verdict past its time was answered")
	}
	// Another port is another verdict.
	if code, a, _ := g.get(g.checkPath(port+1, "", "127.0.0.1")); code != http.StatusOK || a.Servers[0].Pass {
		t.Fatalf("%d %+v", code, a)
	}
}

// A hostname advertised at two addresses is challenged at each, pinned:
// the good address passes and the bad one fails, both under the
// advertisement's URL.
func TestAdvertisedPinned(t *testing.T) {
	g := newRig(t)
	_, _, port := pair(t)
	ad := g.r.Ad(time.Now())
	ad.URL = fmt.Sprintf("http://web.example.com:%d", port)
	tx, beef := g.r.AdTx(nil, ad)
	g.outs["ads"] = []lookup.Output{{Beef: beef, OutputIndex: 0}}
	var asked []string
	g.c.Resolve = func(_ context.Context, host string) ([]string, error) {
		asked = append(asked, host)
		return []string{"127.0.0.2", "127.0.0.1"}, nil
	}
	code, a, body := g.get("/v1/advertised?site=" + g.hex)
	if code != http.StatusOK || len(a.Servers) != 2 {
		t.Fatalf("%d %s", code, body)
	}
	if !reflect.DeepEqual(asked, []string{"web.example.com"}) {
		t.Fatalf("resolved %v", asked)
	}
	p, f := a.Servers[0], a.Servers[1]
	if !p.Pass || p.Address != "127.0.0.1" || p.Port != port || p.URL != ad.URL || p.Samples != 3 {
		t.Fatalf("good %+v", p)
	}
	if f.Pass || f.Address != "127.0.0.2" || f.URL != ad.URL || f.Reason == "" {
		t.Fatalf("bad %+v", f)
	}
	// The name's addresses are kept for the cache's time.
	g.get("/v1/advertised?site=" + g.hex)
	if len(asked) != 1 {
		t.Fatalf("resolved again: %v", asked)
	}

	// Private addresses are refused unless allowed, also when pinned.
	g.c.Private = nil
	_, a, _ = g.get("/v1/advertised?site=" + g.hex + "&fresh=1")
	for _, s := range a.Servers {
		if s.Pass || s.Samples != 0 {
			t.Fatalf("refused %+v", s)
		}
	}

	// An advertisement whose proof does not hold is no server.
	g.r.C.Forget(tx.MerklePath.BlockHeight)
	if code, a, _ = g.get("/v1/advertised?site=" + g.hex + "&fresh=1"); code != http.StatusOK || len(a.Servers) != 0 {
		t.Fatalf("%d %+v", code, a)
	}
}

// The checker answers 503 when it cannot judge and 404 for a site the
// engine holds no token of.
func TestUnjudged(t *testing.T) {
	g := newRig(t)
	_, _, port := pair(t)
	path := g.checkPath(port, "", "127.0.0.1")

	g.lookErr = errors.New("engine down")
	if code, _, body := g.get(path); code != http.StatusServiceUnavailable || !strings.Contains(body, "engine down") {
		t.Fatalf("%d %s", code, body)
	}
	if code, _, _ := g.get("/v1/advertised?site=" + g.hex); code != http.StatusServiceUnavailable {
		t.Fatalf("%d", code)
	}
	g.lookErr = nil

	g.st.fail.Store(true)
	if code, _, body := g.get(path + "&fresh=1"); code != http.StatusServiceUnavailable || !strings.Contains(body, "store down") {
		t.Fatalf("%d %s", code, body)
	}
	g.st.fail.Store(false)

	// A store that lists the site and then fails a read leaves that one
	// address unjudged, in a 200, and keeps no verdict for it.
	g.st.failRead.Store(true)
	code, a, body := g.get(path + "&fresh=1")
	if code != http.StatusOK || len(a.Servers) != 1 || a.Servers[0].Pass || !a.Servers[0].Unjudged || a.Servers[0].Reason == "" {
		t.Fatalf("%d %s", code, body)
	}
	if !strings.Contains(body, `"unjudged":true`) {
		t.Fatalf("no unjudged field: %s", body)
	}
	g.st.failRead.Store(false)
	if code, a, _ := g.get(path); code != http.StatusOK || !a.Servers[0].Pass || a.Servers[0].Unjudged {
		t.Fatalf("an unjudged entry was kept: %d %+v", code, a)
	}

	// A token whose proof does not hold is no record.
	g.outs["site"] = nil
	if code, _, _ := g.get(path + "&fresh=1"); code != http.StatusNotFound {
		t.Fatalf("no token: %d", code)
	}
	if !strings.Contains(g.scrape(), "bweb_check_unjudged_total 3") {
		t.Error("the 503s are not counted")
	}
}

// A site whose topics were only just asked is answered 503 while its
// record may be on its way, and 404 after.
func TestNewAskIsUnjudged(t *testing.T) {
	g := newRig(t)
	now := time.Unix(1_900_000_000, 0)
	var mu sync.Mutex
	g.c.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	g.c.Engine, g.c.AskTTL = "http://127.0.0.1:8280", 600*time.Second
	g.c.Keep = func(context.Context, *engineask.Asker, <-chan struct{}) <-chan struct{} { return make(chan struct{}) }
	g.outs["site"] = nil
	if code, _, _ := g.get(g.checkPath(80, "", "192.0.2.10")); code != http.StatusServiceUnavailable {
		t.Fatalf("%d", code)
	}
	mu.Lock()
	now = now.Add(newAsk)
	mu.Unlock()
	if code, _, _ := g.get(g.checkPath(80, "", "192.0.2.10")); code != http.StatusNotFound {
		t.Fatalf("%d", code)
	}
}

// The checker asks the engine for the site's topic and, once the record
// names it, the bucket's, under one ask a site, and counts the topics.
func TestAsks(t *testing.T) {
	g := newRig(t)
	g.c.Engine, g.c.AskTTL = "http://127.0.0.1:8280", 600*time.Second
	var asks []*engineask.Asker
	g.c.Keep = func(_ context.Context, a *engineask.Asker, _ <-chan struct{}) <-chan struct{} {
		asks = append(asks, a)
		return make(chan struct{})
	}
	_, _, port := pair(t)
	g.get(g.checkPath(port, "", "127.0.0.1"))
	if len(asks) != 2 {
		t.Fatalf("%d asks", len(asks))
	}
	if asks[0].ID != "bweb-check-"+g.hex || asks[0].TTL != 600*time.Second || asks[0].URL != g.c.Engine {
		t.Fatalf("%+v", asks[0])
	}
	if want := (map[string][]string{"OVERLAY_TOPICS": {"tm_bweb_" + g.hex[:siterec.TopicIDHex]}, "BWEB_SITES": {g.hex}}); !reflect.DeepEqual(asks[0].Settings, want) {
		t.Fatalf("first %v", asks[0].Settings)
	}
	rec := g.r.SiteRecord(0, [32]byte{})
	if want := web.TopicSettings(g.r.Site, web.SiteBucket(rec)); !reflect.DeepEqual(asks[1].Settings, want) || len(want["OVERLAY_TOPICS"]) != 3 {
		t.Fatalf("second %v", asks[1].Settings)
	}
	g.get(g.checkPath(port, "&fresh=1", "127.0.0.1"))
	if len(asks) != 2 {
		t.Fatalf("an unchanged ask was sent again: %d", len(asks))
	}
	if !strings.Contains(g.scrape(), "bweb_check_topics_asked 3") {
		t.Error("the topics asked are not counted")
	}
}

// A query the checker cannot read is refused 400; another method 405.
func TestBadQuery(t *testing.T) {
	g := newRig(t)
	g.c.MaxAddrs = 2
	for _, path := range []string{
		"/v1/check?site=AB&addr=192.0.2.1&port=80",
		"/v1/check?site=" + g.hex + "&port=80",
		"/v1/check?site=" + g.hex + "&addr=192.0.2.300&port=80",
		"/v1/check?site=" + g.hex + "&addr=192.0.2.1",
		"/v1/check?site=" + g.hex + "&addr=192.0.2.1&port=70000",
		"/v1/check?site=" + g.hex + "&addr=192.0.2.1&addr=192.0.2.2&addr=192.0.2.3&port=80",
		"/v1/check?site=" + g.hex + "&addr=192.0.2.1&port=80&fresh=yes",
		"/v1/advertised?site=" + strings.ToUpper(g.hex),
	} {
		if code, _, body := g.get(path); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	rec := httptest.NewRecorder()
	g.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/check?site="+g.hex, nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", rec.Code)
	}
}

// With a token, a request without it, or with another, is refused 401.
func TestToken(t *testing.T) {
	g := newRig(t)
	g.c.Token = "s3cret-token"
	_, _, port := pair(t)
	path := g.checkPath(port, "", "127.0.0.1")
	if code, _, _ := g.get(path); code != http.StatusUnauthorized {
		t.Fatalf("none: %d", code)
	}
	if code, _, _ := g.get(path, "Authorization", "Bearer other"); code != http.StatusUnauthorized {
		t.Fatalf("wrong: %d", code)
	}
	if code, _, _ := g.get(path, "Authorization", "Bearer s3cret-token"); code != http.StatusOK {
		t.Fatalf("right: %d", code)
	}
	if code, _, _ := g.get(path, "Authorization", "bearer s3cret-token"); code != http.StatusOK {
		t.Fatalf("scheme in lower case: %d", code)
	}
	if code, _, _ := g.get(path, "Authorization", "Basic s3cret-token"); code != http.StatusUnauthorized {
		t.Fatalf("another scheme: %d", code)
	}
}

// The checker listens on loopback only.
func TestListenLoopback(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", ":0", "192.0.2.1:9180", "localhost:0", "[::]:0", "127.0.0.1"} {
		if l, err := Listen(addr); err == nil {
			_ = l.Close()
			t.Errorf("%s listened", addr)
		}
	}
	l, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
}

// Concurrent requests for one verdict share one challenge, and the bound
// on challenges at once holds.
func TestOneChallengeAtATime(t *testing.T) {
	g := newRig(t)
	g.c.MaxChecks = 1
	good, _, port := pair(t)
	path := g.checkPath(port, "", "127.0.0.1")
	g.handler()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code, a, body := g.get(path); code != http.StatusOK || !a.Servers[0].Pass {
				t.Errorf("%d %s", code, body)
			}
		}()
	}
	wg.Wait()
	// One challenge is three reads: a request that came while it ran
	// waited for it, and one after it took its verdict.
	if n := good.hits.Load(); n != 3 {
		t.Fatalf("%d reads", n)
	}
}

// Advertised servers are listed by their advertisement's block, then
// txid, as the race ranks, and the bound on entries cuts that order. Of
// two advertisements of one host that expire together, the earlier block
// is kept.
func TestAdvertisedOrder(t *testing.T) {
	g := newRig(t)
	_, _, port := pair(t)
	now := time.Now()
	// The rig's server: first an advertisement at 127.0.0.2, then one at
	// 127.0.0.1 with the same expiry, which loses the tie.
	first := g.r.Ad(now)
	first.URL = fmt.Sprintf("http://127.0.0.2:%d", port)
	_, b1 := g.r.AdTx(nil, first)
	same := *first
	same.URL = fmt.Sprintf("http://127.0.0.1:%d", port)
	_, b2 := g.r.AdTx(nil, &same)
	// Another host, later, at 127.0.0.1.
	srv := g.r.Server
	g.r.Server = sitetest.NewParty(t, 11)
	later := g.r.Ad(now)
	later.Host = g.r.Server.ID
	later.URL = fmt.Sprintf("http://127.0.0.1:%d", port)
	_, b3 := g.r.AdTx(nil, later)
	g.r.Server = srv
	g.outs["ads"] = []lookup.Output{{Beef: b3, OutputIndex: 0}, {Beef: b2, OutputIndex: 0}, {Beef: b1, OutputIndex: 0}}

	code, a, body := g.get("/v1/advertised?site=" + g.hex)
	if code != http.StatusOK || len(a.Servers) != 2 {
		t.Fatalf("%d %s", code, body)
	}
	if a.Servers[0].URL != first.URL || a.Servers[0].Pass || a.Servers[1].URL != later.URL || !a.Servers[1].Pass {
		t.Fatalf("order %+v", a.Servers)
	}
	g.c.MaxServers = 1
	_, a, _ = g.get("/v1/advertised?site=" + g.hex + "&fresh=1")
	if len(a.Servers) != 2 || a.Servers[0].URL != first.URL || a.Servers[1].Samples != 0 || !strings.Contains(a.Servers[1].Reason, "max_servers") {
		t.Fatalf("bound %+v", a.Servers)
	}
}

// A caller that leaves does not fail the request waiting on the same
// verdict: the verdict is made under the checker's own context. Its own
// entry is unjudged.
func TestLeaderLeaves(t *testing.T) {
	g := newRig(t)
	good, _, port := pair(t)
	good.delay.Store(int64(300 * time.Millisecond))
	path := g.checkPath(port, "", "127.0.0.1")
	g.handler()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	type res struct {
		code int
		a    Answer
	}
	left := make(chan res, 1)
	go func() {
		code, a, _ := g.getCtx(ctx, path)
		left <- res{code, a}
	}()
	time.Sleep(20 * time.Millisecond)
	code, a, body := g.get(path)
	if code != http.StatusOK || !a.Servers[0].Pass {
		t.Fatalf("the waiter: %d %s", code, body)
	}
	r := <-left
	if r.code == http.StatusOK && (r.a.Servers[0].Pass || !r.a.Servers[0].Unjudged) {
		t.Fatalf("the caller that left: %+v", r.a)
	}
}

// Sites whose record has not arrived are held to a bound, and dropped once
// their ask has run its time.
func TestUnknownBound(t *testing.T) {
	g := newRig(t)
	now := time.Unix(1_900_000_000, 0)
	var mu sync.Mutex
	g.c.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	other := func(i int) string { return fmt.Sprintf("%064x", i+1) }
	for i := range maxUnknown {
		if code, _, body := g.get("/v1/check?site=" + other(i) + "&addr=192.0.2.10&port=80"); code != http.StatusNotFound {
			t.Fatalf("site %d: %d %s", i, code, body)
		}
	}
	held := func() int {
		g.c.mu.Lock()
		defer g.c.mu.Unlock()
		return len(g.c.sites)
	}
	// Past the bound a site is looked up, not held.
	if code, _, _ := g.get("/v1/check?site=" + other(maxUnknown) + "&addr=192.0.2.10&port=80"); code != http.StatusNotFound || held() != maxUnknown {
		t.Fatalf("past the bound: %d, %d held", code, held())
	}
	// A site whose record the engine holds is answered, and held.
	_, _, port := pair(t)
	if code, _, _ := g.get(g.checkPath(port, "", "127.0.0.1")); code != http.StatusOK || held() != maxUnknown+1 {
		t.Fatalf("a known site: %d, %d held", code, held())
	}
	mu.Lock()
	now = now.Add(2 * MaxCache)
	mu.Unlock()
	g.c.sweep()
	if held() != 0 {
		t.Fatalf("%d held after the sweep", held())
	}
}

// Addresses are answered in one form: an IPv4-mapped address dotted, and
// IPv6 canonical.
func TestAddressForm(t *testing.T) {
	g := newRig(t)
	g.c.Private = nil
	code, a, body := g.get(g.checkPath(80, "", "::ffff:127.0.0.1", "127.0.0.1", "2001:DB8:0:0::1"))
	if code != http.StatusOK || len(a.Servers) != 2 {
		t.Fatalf("%d %s", code, body)
	}
	if a.Servers[0].Address != "127.0.0.1" || a.Servers[1].Address != "2001:db8::1" || a.Servers[1].URL != "http://[2001:db8::1]:80" {
		t.Fatalf("%+v", a.Servers)
	}
}
