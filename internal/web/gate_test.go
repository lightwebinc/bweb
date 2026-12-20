package web

import (
	"net/http/httptest"
	"testing"
	"time"
)

func gateAsk(s *Server, remote, domain string, hdr ...string) int {
	r := httptest.NewRequest("GET", GatePath+"?domain="+domain, nil)
	r.RemoteAddr = remote
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w.Code
}

func TestGate(t *testing.T) {
	s, _, _ := testServer(t, "host:denied.example\n")
	old := s.sites.Load()
	hashed := &Site{ID: "site_three", Bucket: "b1", Public: true, Claimed: true,
		Record: record2(1, []string{"three.example", "denied.example"})}
	s.SetSites([]*Site{old.bound["one.example"], old.bound["two.example"], hashed})
	for _, c := range []struct {
		remote, domain string
		hdr            []string
		want           int
	}{
		{"127.0.0.1:5000", "one.example", nil, 200},
		{"[::1]:5000", "One.Example.", nil, 200},
		{"127.0.0.1:5000", "three.example", nil, 200},
		{"127.0.0.1:5000", "two.example", nil, 403},    // not public
		{"127.0.0.1:5000", "denied.example", nil, 403}, // denied by name
		{"127.0.0.1:5000", "nobody.example", nil, 403},
		{"127.0.0.1:5000", "192.0.2.1", nil, 403},
		{"192.0.2.7:5000", "one.example", nil, 404},
		{"127.0.0.1:5000", "one.example", []string{"X-Forwarded-For", "192.0.2.7"}, 404},
		{"127.0.0.1:5000", "one.example", []string{"Forwarded", "for=192.0.2.7"}, 404},
	} {
		if got := gateAsk(s, c.remote, c.domain, c.hdr...); got != c.want {
			t.Errorf("gate %s from %s %v = %d, want %d", c.domain, c.remote, c.hdr, got, c.want)
		}
	}
}

// The gate's yes answers are throttled by name and by site, and a name that
// is not ASCII is refused before any fold.
func TestGateThrottle(t *testing.T) {
	s, _, _ := testServer(t, "")
	for i := 0; i < gatePerName; i++ {
		if got := gateAsk(s, "127.0.0.1:5000", "one.example"); got != 200 {
			t.Fatalf("ask %d = %d", i, got)
		}
	}
	if got := gateAsk(s, "127.0.0.1:5000", "One.example."); got != 429 {
		t.Fatalf("past the name's throttle: %d", got)
	}
	if got := gateAsk(s, "127.0.0.1:5000", "\u212aey.example"); got != 403 {
		t.Fatalf("non-ASCII name: %d", got)
	}
	var g gateThrottle
	now := time.Now()
	for i := 0; i < gatePerSite; i++ {
		if !g.allow(now, string(rune('a'+i%26))+string(rune('a'+i/26))+".example", "site") {
			t.Fatalf("name %d refused", i)
		}
	}
	if g.allow(now, "new.example", "site") {
		t.Fatal("past the site's throttle")
	}
	if !g.allow(now.Add(gateWindow), "new.example", "site") {
		t.Fatal("the window did not turn")
	}
}
