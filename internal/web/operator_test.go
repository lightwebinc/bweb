package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/lightwebinc/bweb/internal/abuse"
)

func keyFile(t *testing.T) (string, *ec.PrivateKey) {
	t.Helper()
	k, _ := ec.NewPrivateKey()
	p := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(p, []byte(k.Hex()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p, k
}

func postReport(s *Server, body []byte, addr string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", ReportPath, bytes.NewReader(body))
	r.Host, r.RemoteAddr = "one.example", addr+":1234"
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func signed(t *testing.T, k *ec.PrivateKey, target, category string) []byte {
	t.Helper()
	r := &abuse.Report{Version: 1, Target: target, Category: category, Evidence: "https://reports.example/41", Action: "refuse", Created: time.Now().Unix()}
	if err := r.Sign(k); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(r)
	return b
}

// The whole loop on one node: the operator is found, a stranger's report
// waits for the operator, a recognized reporter's is applied at once, the
// operator acts on the waiting one, every refusal is 451 with the policy
// linked, a forged report is refused, reports are bounded per address, and
// the log of decisions verifies.
func TestAbuseDesk(t *testing.T) {
	s, _, denyPath := testServer(t, "# refused on this node\n")
	opKey, op := keyFile(t)
	_, trusted := keyFile(t)
	_, stranger := keyFile(t)
	cfg := &OperatorConfig{Contact: "abuse@node.example", Policy: "https://node.example/policy", Dir: filepath.Join(t.TempDir(), "desk"),
		KeyFile: opKey, Recognized: []string{hex.EncodeToString(trusted.PubKey().Compressed())}, PerMinute: 4}
	if err := cfg.check(denyPath); err != nil {
		t.Fatal(err)
	}
	o, err := NewOperator(cfg, denyPath)
	if err != nil {
		t.Fatal(err)
	}
	s.Operator, s.Policy = o, cfg.Policy

	w := get(s, "GET", "one.example", OperatorPath)
	var info map[string]string
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &info) != nil || info["contact"] != cfg.Contact ||
		info["operator_key"] != hex.EncodeToString(op.PubKey().Compressed()) {
		t.Fatalf("operator: %d %s", w.Code, w.Body.String())
	}
	if w := get(s, "GET", "one.example", "/"); w.Code != 200 || w.Header().Get("Bweb-Site") != "site_one" {
		t.Fatalf("before any report: %d %q", w.Code, w.Header().Get("Bweb-Site"))
	}

	// A stranger's report waits.
	w = postReport(s, signed(t, stranger, "host:one.example", "phishing"), "192.0.2.1")
	var ans map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &ans); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || ans["status"] != "queued" {
		t.Fatalf("a stranger's report: %d %s", w.Code, w.Body.String())
	}
	queued := ans["id"]
	if w := get(s, "GET", "one.example", "/about/"); w.Code != 200 {
		t.Fatalf("a queued report was applied: %d", w.Code)
	}

	// A recognized reporter's is applied at once: the home page by its hash.
	home := sha256.Sum256([]byte("home"))
	w = postReport(s, signed(t, trusted, "sha256:"+hex.EncodeToString(home[:]), "malware"), "192.0.2.1")
	if err := json.Unmarshal(w.Body.Bytes(), &ans); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || ans["status"] != "applied" {
		t.Fatalf("a recognized report: %d %s", w.Code, w.Body.String())
	}
	w = get(s, "GET", "one.example", "/")
	if w.Code != 451 || !strings.Contains(w.Header().Get("Link"), cfg.Policy) || strings.Contains(w.Body.String(), "home") {
		t.Fatalf("after the recognized report: %d %q", w.Code, w.Header().Get("Link"))
	}
	if w := get(s, "GET", "one.example", "/about/"); w.Code != 200 {
		t.Fatalf("an object refused took the site with it: %d", w.Code)
	}

	// A forged report: another key's signature.
	r := &abuse.Report{}
	_ = json.Unmarshal(signed(t, stranger, "site:site_two", "spam"), r)
	r.Reporter = hex.EncodeToString(trusted.PubKey().Compressed())
	forged, _ := json.Marshal(r)
	if w := postReport(s, forged, "192.0.2.1"); w.Code != 400 {
		t.Fatalf("a forged report: %d %s", w.Code, w.Body.String())
	}
	// Bounded per address: the fourth this minute is the last.
	postReport(s, []byte("{}"), "192.0.2.1")
	if w := postReport(s, []byte("{}"), "192.0.2.1"); w.Code != 429 {
		t.Fatalf("past the bound: %d", w.Code)
	}

	// The operator acts on the waiting report: the name is refused.
	if _, err := o.Desk.Act(queued, false, "confirmed by hand"); err != nil {
		t.Fatal(err)
	}
	if w := get(s, "GET", "one.example", "/about/"); w.Code != 451 {
		t.Fatalf("after the operator acted: %d", w.Code)
	}
	if w := get(s, "GET", "two.example", "/"); w.Code == 451 {
		t.Fatal("another site was refused")
	}
	acts, err := o.Desk.Log()
	if err != nil || len(acts) != 2 || acts[0].How != "recognized reporter" || acts[1].How != "operator" || !acts[0].Verify() || !acts[1].Verify() {
		t.Fatalf("log %v %+v", err, acts)
	}
	if q, _ := o.Desk.Queue(); len(q) != 0 {
		t.Fatalf("still queued: %d", len(q))
	}
}

// owner: refuses every site of a key, h: any entry by its hash.
func TestDenyOwnerAndHashed(t *testing.T) {
	owner := "02" + strings.Repeat("ab", 32)
	p := filepath.Join(t.TempDir(), "deny")
	if err := os.WriteFile(p, []byte("owner:"+owner+"  # report 41\n"+abuse.Hashed("site", "site_x")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := OpenDeny(p)
	if err != nil {
		t.Fatal(err)
	}
	if by := refuses(d, &Site{ID: "site_a", Owner: owner}, "a.example"); by != "owner" {
		t.Fatalf("owner: %q", by)
	}
	if by := refuses(d, &Site{ID: "site_x"}, "x.example"); by != "site" {
		t.Fatalf("hashed site: %q", by)
	}
	if by := refuses(d, &Site{ID: "site_b", Owner: "03" + strings.Repeat("cd", 32)}, "b.example"); by != "" {
		t.Fatalf("refused what is not listed: %q", by)
	}
}

// X-Forwarded-For names the reporter only from a trusted front server.
func TestReporterAddress(t *testing.T) {
	o := &Operator{}
	var err error
	if o.proxies, err = parseNets([]string{"127.0.0.1", "10.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	req := func(remote, xff string) *http.Request {
		r := httptest.NewRequest("POST", ReportPath, nil)
		r.RemoteAddr = remote + ":5555"
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}
	for _, c := range []struct{ remote, xff, want string }{
		{"127.0.0.1", "198.51.100.7", "198.51.100.7"},              // through the front server
		{"127.0.0.1", "203.0.113.9, 198.51.100.7", "198.51.100.7"}, // the right-most untrusted hop
		{"127.0.0.1", "198.51.100.7, 10.1.2.3", "198.51.100.7"},    // a trusted hop is skipped
		{"192.0.2.5", "198.51.100.7", "192.0.2.5"},                 // not a trusted proxy: the header is ignored
		{"127.0.0.1", "", "127.0.0.1"},
	} {
		if got := o.clientAddr(req(c.remote, c.xff)); got != c.want {
			t.Errorf("%s with %q: %s, want %s", c.remote, c.xff, got, c.want)
		}
	}
}
