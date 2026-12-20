package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lightwebinc/bweb/internal/check"
)

// A pinned client reaches a server whose key is pinned, whatever its
// certificate's authority, and no other.
func TestPinnedTLS(t *testing.T) {
	s := httptest.NewTLSServer(http.NotFoundHandler())
	defer s.Close()
	pin := check.SPKIHash(s.Certificate().RawSubjectPublicKeyInfo)
	for _, c := range []struct {
		pins []string
		ok   bool
	}{{[]string{pin}, true}, {[]string{strings.Repeat("ab", 32), strings.ToUpper(pin)}, true}, {[]string{strings.Repeat("ab", 32)}, false}} {
		cfg, err := pinnedTLS(c.pins)
		if err != nil {
			t.Fatal(err)
		}
		cl := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}}
		resp, err := cl.Get(s.URL)
		if err == nil {
			_ = resp.Body.Close()
		}
		if (err == nil) != c.ok || err != nil && !strings.Contains(err.Error(), "not among the pins") {
			t.Fatalf("%v: %v", c.pins, err)
		}
	}
	if _, err := pinnedTLS([]string{"xyz"}); err == nil {
		t.Fatal("a bad pin was taken")
	}
}
