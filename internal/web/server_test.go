package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// memStore is a Store over a map of bucket/key to bytes. It honors
// If-None-Match and nothing else, counts reads, and can be made to fail.
type memStore struct {
	m     map[string][]byte
	roots map[string]string
	reads []string
	fail  bool
}

func (s *memStore) Read(_ context.Context, bucket, key string, head bool, cond http.Header) (*Answer, error) {
	s.reads = append(s.reads, bucket+"/"+key)
	if s.fail {
		return nil, io.ErrUnexpectedEOF
	}
	b, ok := s.m[bucket+"/"+key]
	if !ok {
		return &Answer{Status: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("<Error/>"))}, nil
	}
	sum := sha256.Sum256(b)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	a := &Answer{Status: 200, Header: http.Header{"Etag": {etag}, "Content-Type": {"text/html"}, "Accept-Ranges": {"bytes"}},
		Root: s.roots[bucket+"/"+key], Body: io.NopCloser(bytes.NewReader(b))}
	if cond.Get("If-None-Match") == etag {
		a.Status, a.Body = 304, io.NopCloser(strings.NewReader(""))
	}
	if head {
		a.Body = io.NopCloser(strings.NewReader(""))
	}
	return a, nil
}

func testServer(t *testing.T, denyLines string) (*Server, *memStore, string) {
	t.Helper()
	st := &memStore{m: map[string][]byte{
		"b1/index.html":       []byte("home"),
		"b1/about/index.html": []byte("about"),
		"b1/css/site.css":     []byte("body{}"),
		"b1/404.html":         []byte("gone"),
		"b1/a b/é.txt":        []byte("odd"),
		"b2/index.html":       []byte("private"),
	}, roots: map[string]string{"b1/css/site.css": "abababababababababababababababababababababababababababababababab", "b1/index.html": "not a root"}}
	cfg := &Config{Listen: ":0", Store: StoreConfig{Endpoint: "http://x", AccessKey: "k", Secret: "s"}, Sites: []Site{
		{ID: "site_one", Hosts: []string{"One.Example"}, Bucket: "b1", Error: "404.html", Public: true, Headers: []HeaderRule{
			{Prefix: "/css/", Set: map[string]string{"Cache-Control": "max-age=3600"}},
			{Suffix: ".html", Set: map[string]string{"Cache-Control": "no-cache", "X-Frame-Options": "DENY"}},
			{Set: map[string]string{"Cache-Control": "max-age=60", "Bweb-Site": "site_two", "Bweb-Root": "ff"}},
		}},
		{ID: "site_two", Hosts: []string{"two.example"}, Bucket: "b2"},
	}}
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	denyPath := ""
	if denyLines != "" {
		denyPath = filepath.Join(t.TempDir(), "deny")
		if err := os.WriteFile(denyPath, []byte(denyLines), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d, err := OpenDeny(denyPath)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(cfg, st, d)
	s.logf = t.Logf
	return s, st, denyPath
}

func get(s *Server, method, host, target string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, nil)
	r.Host = host
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestServe(t *testing.T) {
	s, st, _ := testServer(t, "")
	for _, c := range []struct {
		name, method, host, target string
		status                     int
		body, cache, location      string
	}{
		{"root is the index", "GET", "one.example", "/", 200, "home", "no-cache", ""},
		{"host with a port and capitals", "GET", "ONE.example:8080", "/index.html", 200, "home", "no-cache", ""},
		{"directory", "GET", "one.example", "/about/", 200, "about", "no-cache", ""},
		{"directory without its slash", "GET", "one.example", "/about?x=1", 301, "", "", "/about/?x=1"},
		{"first rule wins", "GET", "one.example", "/css/site.css", 200, "body{}", "max-age=3600", ""},
		{"missing: the error document", "GET", "one.example", "/nope", 404, "gone", "no-cache", ""},
		{"dot segments are cleaned", "GET", "one.example", "/css/../about/", 200, "about", "no-cache", ""},
		{"a key with a space and a non-ASCII letter", "GET", "one.example", "/a%20b/%C3%A9.txt", 200, "odd", "max-age=60", ""},
		{"head has no body", "HEAD", "one.example", "/", 200, "", "no-cache", ""},
		{"unknown host", "GET", "three.example", "/", 404, "no such site\n", "", ""},
		{"a site not public", "GET", "two.example", "/", 404, "no such site\n", "", ""},
		{"post", "POST", "one.example", "/", 405, "method not allowed\n", "", ""},
	} {
		w := get(s, c.method, c.host, c.target)
		if w.Code != c.status || (c.status != 301 && w.Body.String() != c.body) || w.Header().Get("Cache-Control") != c.cache || w.Header().Get("Location") != c.location {
			t.Errorf("%s: %d %q cache %q location %q", c.name, w.Code, w.Body.String(), w.Header().Get("Cache-Control"), w.Header().Get("Location"))
		}
	}
	// The error document carries no validator of its own.
	if w := get(s, "GET", "one.example", "/nope"); w.Header().Get("Etag") != "" {
		t.Error("a 404 carries the error document's ETag")
	}
	// A conditional request is the store's to answer.
	etag := get(s, "GET", "one.example", "/").Header().Get("Etag")
	if w := get(s, "GET", "one.example", "/", "If-None-Match", etag); w.Code != 304 || w.Body.Len() != 0 || w.Header().Get("Etag") != etag {
		t.Errorf("conditional: %d %q", w.Code, w.Body.String())
	}
	// Nothing but the site's own bucket is ever asked for.
	for _, r := range st.reads {
		if !strings.HasPrefix(r, "b1/") || strings.Contains(r, "..") {
			t.Errorf("the store was asked for %q", r)
		}
	}
	st.fail = true
	if w := get(s, "GET", "one.example", "/"); w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Errorf("a store that fails: %d", w.Code)
	}
}

func TestDeny(t *testing.T) {
	home := sha256.Sum256([]byte("home"))
	s, st, path := testServer(t, "# refused here\nroot:ABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABAB\nsha256:"+hex.EncodeToString(home[:])+"\n")
	for target, want := range map[string]int{"/css/site.css": 451, "/": 451, "/about/": 200} {
		if w := get(s, "GET", "one.example", target); w.Code != want || (want == 451 && strings.Contains(w.Body.String(), "home")) {
			t.Errorf("%s: %d, want %d", target, w.Code, want)
		}
	}
	// A whole site, added while the server runs.
	if err := os.WriteFile(path, []byte("site:site_one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(path, later, later)
	n := len(st.reads)
	if w := get(s, "GET", "one.example", "/about/"); w.Code != 451 {
		t.Errorf("a denied site: %d", w.Code)
	}
	if len(st.reads) != n {
		t.Error("a denied site reached the store")
	}
	// A list that goes away stays in force.
	_ = os.Remove(path)
	if w := get(s, "GET", "one.example", "/about/"); w.Code != 451 {
		t.Errorf("after the list was removed: %d", w.Code)
	}
}

func TestConfigCheck(t *testing.T) {
	base := func() *Config {
		return &Config{Listen: ":1", Store: StoreConfig{Endpoint: "http://x", AccessKey: "k", Secret: "s"},
			Sites: []Site{{ID: "a", Hosts: []string{"a.example"}, Bucket: "b"}}}
	}
	if err := base().check(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Config){
		"two sites, one host":     func(c *Config) { c.Sites = append(c.Sites, Site{ID: "z", Hosts: []string{"A.example"}, Bucket: "b"}) },
		"a rule setting the ETag": func(c *Config) { c.Sites[0].Headers = []HeaderRule{{Set: map[string]string{"etag": "x"}}} },
		"an index that is a path": func(c *Config) { c.Sites[0].Index = "a/index.html" },
		"no secret":               func(c *Config) { c.Store.Secret = "" },
		"a site without a bucket": func(c *Config) { c.Sites[0].Bucket = "" },
	} {
		c := base()
		mutate(c)
		if c.check() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// What goes to the store: the path as signed, the signature's shape, the
// conditional headers and nothing else of the reader's; and what comes
// back. The signature itself is proven against a real gateway, not here.
func TestSignShape(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		w.Header().Set("Etag", `"x"`)
		w.Header().Set("X-Amz-Meta-Bstore-Root", "ab")
		w.Header().Set("X-Amz-Request-Id", "never passed on")
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	st, err := NewS3Store(StoreConfig{Endpoint: srv.URL, Region: "us-east-1", AccessKey: "AK", Secret: "sk"})
	if err != nil {
		t.Fatal(err)
	}
	st.now = func() time.Time { return time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC) }
	a, err := st.Read(context.Background(), "my-bucket", "a b/é.txt", false, http.Header{"Range": {"bytes=0-1"}, "Cookie": {"no"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Body.Close() }()
	if got.RequestURI != "/my-bucket/a%20b/%C3%A9.txt" {
		t.Errorf("request path %q", got.RequestURI)
	}
	auth := got.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AK/20261123/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=") || len(auth[strings.LastIndex(auth, "=")+1:]) != 64 {
		t.Errorf("authorization %q (%d)", auth, len(auth))
	}
	if got.Header.Get("Range") != "bytes=0-1" || got.Header.Get("Cookie") != "" || got.Header.Get("X-Amz-Date") != "20261123T120000Z" {
		t.Errorf("headers sent: %v", got.Header)
	}
	if a.Root != "ab" || a.Header.Get("Etag") != `"x"` || a.Header.Get("X-Amz-Request-Id") != "" {
		t.Errorf("answer: root %q headers %v", a.Root, a.Header)
	}
}

func TestHealthAndBounds(t *testing.T) {
	s, st, _ := testServer(t, "")
	if w := get(s, "GET", "anything.example", HealthPath); w.Code != 200 || w.Body.String() != "ok\n" {
		t.Errorf("health: %d %q", w.Code, w.Body.String())
	}
	if w := get(s, "GET", "one.example", "/"+strings.Repeat("a", maxPath)); w.Code != 414 {
		t.Errorf("a path past the bound: %d", w.Code)
	}
	if len(st.reads) != 0 {
		t.Error("the health path or an overlong path reached the store")
	}
}

// Reads past max_reads wait, then are refused; a slot comes back when an
// answer's body is closed, and only once.
func TestStoreSlots(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/b/slow" {
			<-release
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	defer close(release)
	st, err := NewS3Store(StoreConfig{Endpoint: srv.URL, AccessKey: "k", Secret: "s", MaxReads: 2, ReadWaitMS: 50})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	a1, err := st.Read(ctx, "b", "one", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	a2, err := st.Read(ctx, "b", "two", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Read(ctx, "b", "three", false, nil); err != ErrBusy {
		t.Fatalf("a third read with two slots: %v", err)
	}
	_ = a1.Body.Close()
	_ = a1.Body.Close() // twice gives back one slot, not two
	a3, err := st.Read(ctx, "b", "three", false, nil)
	if err != nil {
		t.Fatalf("after a body was closed: %v", err)
	}
	if _, err := st.Read(ctx, "b", "four", false, nil); err != ErrBusy {
		t.Fatalf("closing one body twice freed two slots: %v", err)
	}
	_ = a2.Body.Close()
	_ = a3.Body.Close()
	// A read whose reader leaves gives its slot back.
	cctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if _, err := st.Read(cctx, "b", "slow", false, nil); err == nil {
		t.Fatal("a read the store never answered returned")
	}
	for i := 0; i < 2; i++ {
		a, err := st.Read(ctx, "b", "one", false, nil)
		if err != nil {
			t.Fatalf("slot %d after a canceled read: %v", i, err)
		}
		defer func() { _ = a.Body.Close() }()
	}
}

// A connection the store dropped is not the reader's problem: the read is
// sent once more.
func TestStoreResendsOnce(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n++
		if n == 1 {
			c, _, _ := w.(http.Hijacker).Hijack()
			_ = c.Close()
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	st, err := NewS3Store(StoreConfig{Endpoint: srv.URL, AccessKey: "k", Secret: "s"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := st.Read(context.Background(), "b", "k", false, nil)
	if err != nil {
		t.Fatalf("a dropped connection was not retried: %v", err)
	}
	_ = a.Body.Close()
	if n != 2 {
		t.Fatalf("%d request(s) sent", n)
	}
}

// A store that is busy or failing is 503 with Retry-After, never a hang
// and never another status.
func TestBusyStoreIs503(t *testing.T) {
	s, _, _ := testServer(t, "")
	s.store = busyStore{}
	if w := get(s, "GET", "one.example", "/"); w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Errorf("busy store: %d", w.Code)
	}
}

type busyStore struct{}

func (busyStore) Read(context.Context, string, string, bool, http.Header) (*Answer, error) {
	return nil, ErrBusy
}

// The node's own headers name what it serves: the site, and the object's
// closure root when the store proved one. A site's rules never set them, so
// a site cannot pass its pages off as another's; the error document's root
// is not the missing path's.
func TestNodeHeaders(t *testing.T) {
	s, _, _ := testServer(t, "")
	w := get(s, "GET", "one.example", "/css/site.css")
	if w.Code != 200 || w.Header().Get("Bweb-Site") != "site_one" || w.Header().Get("Bweb-Root") != "abababababababababababababababababababababababababababababababab" {
		t.Fatalf("an object: %d site %q root %q", w.Code, w.Header().Get("Bweb-Site"), w.Header().Get("Bweb-Root"))
	}
	w = get(s, "GET", "one.example", "/a%20b/%C3%A9.txt")
	if w.Header().Get("Bweb-Site") != "site_one" || w.Header().Get("Bweb-Root") != "" {
		t.Fatalf("a rule set the node's headers: site %q root %q", w.Header().Get("Bweb-Site"), w.Header().Get("Bweb-Root"))
	}
	// A root that is not one (a store's metadata is its uploader's) is not
	// passed on.
	if w := get(s, "GET", "one.example", "/"); w.Header().Get("Bweb-Root") != "" {
		t.Fatalf("a malformed root was passed on: %q", w.Header().Get("Bweb-Root"))
	}
	if w := get(s, "GET", "one.example", "/nope"); w.Code != 404 || w.Header().Get("Bweb-Root") != "" || w.Header().Get("Bweb-Site") != "site_one" {
		t.Fatalf("the error document: %d root %q", w.Code, w.Header().Get("Bweb-Root"))
	}
}

// A line of the deny list that is not an entry refuses nothing, and the
// operator is told, once for each time the file is read.
func TestDenyListProblemsAreLogged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deny")
	if err := os.WriteFile(path, []byte("site:docs\nsight:docs\nowner:1234\ndomain:example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := OpenDeny(path)
	if err != nil {
		t.Fatal(err)
	}
	var logged []string
	s := &Server{deny: d, logf: func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }}
	s.refreshDeny()
	s.refreshDeny()
	if len(logged) != 2 || !strings.Contains(logged[0], "line 2") || !strings.Contains(logged[1], "line 3") {
		t.Fatalf("logged %q, want lines 2 and 3 once", logged)
	}
	if !d.Has("site", "docs") || d.Has("domain", "example.com") {
		t.Fatal("the entries that are the web node's apply, and another reader's are passed over")
	}
}
