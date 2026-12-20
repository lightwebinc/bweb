package web

import (
	"net/http/httptest"
	"testing"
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
