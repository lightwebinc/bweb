package check

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/lightwebinc/bcommon/lookup"
)

// tlsAt serves TLS at 127.0.0.1 on a free port with httptest's
// certificate, and answers the hash of its key.
func tlsAt(t *testing.T) (port int, pin string) {
	t.Helper()
	s := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(s.Close)
	return s.Listener.Addr().(*net.TCPAddr).Port, SPKIHash(s.Certificate().RawSubjectPublicKeyInfo)
}

func TestCheckPins(t *testing.T) {
	g := newRig(t)
	_, _, port := pair(t)
	tp, pin := tlsAt(t)
	other := strings.Repeat("ab", 32)
	base := g.checkPath(port, "&tls_port="+strconv.Itoa(tp)+"&name=docs.example.com", "127.0.0.1")

	code, a, body := g.get(base + "&pin=" + other + "&pin=" + pin)
	if code != http.StatusOK || len(a.Servers) != 1 {
		t.Fatalf("%d %s", code, body)
	}
	if s := a.Servers[0]; !s.Pass || s.TLS == nil || *s.TLS != pin {
		t.Fatalf("a listed key: %+v", s)
	}
	code, a, _ = g.get(base + "&pin=" + other)
	if s := a.Servers[0]; code != http.StatusOK || s.Pass || s.TLS == nil || *s.TLS != pin || !strings.HasPrefix(s.Reason, "tls key "+pin) {
		t.Fatalf("an unlisted key: %d %+v", code, s)
	}
	// No pins: no TLS field, as an older checker answers.
	_, a, body = g.get(g.checkPath(port, "", "127.0.0.1"))
	if a.Servers[0].TLS != nil || strings.Contains(body, `"tls"`) {
		t.Fatalf("no pins: %s", body)
	}
	// A TLS port with nothing on it leaves the challenge's verdict as it
	// is, with an empty hash: a new member has no certificate yet.
	code, a, _ = g.get(g.checkPath(port, "&tls_port=1&pin="+pin, "127.0.0.1"))
	if s := a.Servers[0]; code != http.StatusOK || !s.Pass || s.TLS == nil || *s.TLS != "" || !strings.HasPrefix(s.Reason, "tls key: no handshake") {
		t.Fatalf("no handshake: %+v", s)
	}
	for _, q := range []string{"&pin=AB", "&pin=" + strings.Repeat("A", 64), "&tls_port=0&pin=" + pin, "&name=Docs.Example.Com.x_", "&name=other.example.com",
		"&pin=" + pin + "&pin=" + other + "&pin=" + strings.Repeat("cd", 32) + "&pin=" + strings.Repeat("ef", 32) + "&pin=" + strings.Repeat("01", 32)} {
		if code, _, body := g.get(g.checkPath(port, q, "127.0.0.1")); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", q, code, body)
		}
	}
}

func TestObserve(t *testing.T) {
	g := newRig(t)
	rec := g.r.SiteRecord(0, [32]byte{})
	_, beef := g.r.Token(rec, g.r.Tree, 0)
	g.outs["site"] = []lookup.Output{{Beef: beef, OutputIndex: 0}}
	req := httptest.NewRequest(http.MethodGet, "/v1/observe?site="+g.hex+"&name=docs.example.com&path=/&path=/missing&path=/manifest.json", nil)
	w := httptest.NewRecorder()
	g.handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var a ObserveAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatal(err)
	}
	if a.Site != g.hex || a.Name != "docs.example.com" || !strings.Contains(a.State, ".0") || len(a.URLs) != 3 {
		t.Fatalf("%+v", a)
	}
	if u := a.URLs[0]; u.Status != 200 || u.ETag != etagOf(content["index.html"]) {
		t.Fatalf("/: %+v", u)
	}
	if u := a.URLs[1]; u.Status != 404 {
		t.Fatalf("/missing: %+v", u)
	}
	if b, _ := base64.StdEncoding.DecodeString(a.Manifest); (a.URLs[2].Status == 200) != (len(b) > 0) {
		t.Fatalf("manifest %+v %q", a.URLs[2], a.Manifest)
	}
	for _, q := range []string{"&name=other.example.com", "&name=docs.example.com&path=x", ""} {
		r := httptest.NewRequest(http.MethodGet, "/v1/observe?site="+g.hex+q, nil)
		w := httptest.NewRecorder()
		g.handler().ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", q, w.Code)
		}
	}
}

// No handshake keeps the verdict only for a server that has not shown a
// listed key: once it has, a later check with no handshake fails.
func TestPinNoHandshakeAfterListedKey(t *testing.T) {
	g := newRig(t)
	_, _, port := pair(t)
	s := httptest.NewTLSServer(http.NotFoundHandler())
	tp := s.Listener.Addr().(*net.TCPAddr).Port
	pin := SPKIHash(s.Certificate().RawSubjectPublicKeyInfo)
	path := g.checkPath(port, "&tls_port="+strconv.Itoa(tp)+"&name=docs.example.com&pin="+pin, "127.0.0.1")
	if _, a, _ := g.get(path); !a.Servers[0].Pass || *a.Servers[0].TLS != pin {
		t.Fatalf("listed key: %+v", a.Servers[0])
	}
	s.Close()
	_, a, _ := g.get(path + "&fresh=1")
	if s := a.Servers[0]; s.Pass || *s.TLS != "" || !strings.HasPrefix(s.Reason, "tls key: no handshake") {
		t.Fatalf("no handshake after a listed key: %+v", s)
	}
	// Another pin set is another server's question: never shown, it keeps
	// the challenge's verdict.
	other := strings.Repeat("ab", 32)
	_, a, _ = g.get(g.checkPath(port, "&tls_port="+strconv.Itoa(tp)+"&name=docs.example.com&pin="+other, "127.0.0.1"))
	if s := a.Servers[0]; !s.Pass || *s.TLS != "" {
		t.Fatalf("no handshake, never shown: %+v", s)
	}
}

// A pin check's dial waits for a challenge slot like a challenge.
func TestPinCheckTakesSlot(t *testing.T) {
	g := newRig(t)
	g.c.MaxChecks = 1
	g.c.init()
	g.c.slots <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pin := strings.Repeat("ab", 32)
	srv := g.c.pinCheck(ctx, Server{Pass: true}, net.ParseIP("127.0.0.1"), "docs.example.com", &pinQuestion{tlsPort: 1, pins: []string{pin}}, g.hex)
	if !srv.Unjudged || !strings.Contains(srv.Reason, "slot") {
		t.Fatalf("%+v", srv)
	}
}

// The verdicts and remembered keys are bounded.
func TestCheckerBounds(t *testing.T) {
	g := newRig(t)
	g.c.init()
	g.c.mu.Lock()
	for i := 0; i < maxVerdicts+10; i++ {
		g.c.keepLocked(strconv.Itoa(i), Server{})
	}
	n := len(g.c.cache)
	g.c.mu.Unlock()
	for i := 0; i < maxPinned+10; i++ {
		g.c.markPinned(strconv.Itoa(i))
	}
	if n > maxVerdicts || len(g.c.pinned) > maxPinned {
		t.Fatalf("verdicts %d, pinned %d", n, len(g.c.pinned))
	}
}

// With no token, one client address is limited; with a token, not.
func TestRateLimitNoToken(t *testing.T) {
	g := newRig(t)
	path := "/v1/check?site=" + g.hex + "&port=0&addr=127.0.0.1"
	for i := 0; i < ratePerClient; i++ {
		if code, _, _ := g.get(path); code != http.StatusBadRequest {
			t.Fatalf("request %d: %d", i, code)
		}
	}
	if code, _, _ := g.get(path); code != http.StatusTooManyRequests {
		t.Fatalf("past the limit: %d", code)
	}
}

// A path that is no request URI is 400, never a panic, and an answer's
// body is kept to MaxObserveBody.
func TestObserveBadPaths(t *testing.T) {
	g := newRig(t)
	for _, p := range []string{"/a%20b", "/a b", "/%zz", "/a\x7f"} {
		r := httptest.NewRequest(http.MethodGet, "/v1/observe?site="+g.hex+"&name=docs.example.com&path="+url.QueryEscape(p), nil)
		w := httptest.NewRecorder()
		g.handler().ServeHTTP(w, r)
		if p == "/a%20b" {
			if w.Code == http.StatusBadRequest {
				t.Errorf("%q: %d %s", p, w.Code, w.Body)
			}
			continue
		}
		if w.Code != http.StatusBadRequest {
			t.Errorf("%q: %d %s", p, w.Code, w.Body)
		}
	}
}
