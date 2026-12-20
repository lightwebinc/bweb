package check

import (
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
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
