package siterec

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"sort"
	"testing"

	"github.com/lightwebinc/bcommon/cbor"
)

// site2 is site() as a version 2 record: its two names as hashes, and three
// redirect rules.
func site2() *Site {
	s := site()
	s.Version = 2
	for _, h := range s.Hosts {
		s.Names = append(s.Names, NameHash(s.Site, h))
	}
	s.Hosts = nil
	sort.Slice(s.Names, func(i, j int) bool { return bytes.Compare(s.Names[i][:], s.Names[j][:]) < 0 })
	www := NameHash(s.Site, "www.docs.example.com")
	s.Redirects = []Redirect{
		{Name: &www, Prefix: "/", Target: "https://docs.example.com/", Status: 301},
		{Prefix: "/old/", Target: "/new/", Status: 308},
		{Prefix: "/guide", Target: "/guide/", Status: 302},
	}
	return s
}

func TestSiteV2RoundTrip(t *testing.T) {
	s := site2()
	s.Extra = cbor.Map{{Key: uint64(40), Val: "kept"}}
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw[2:], []byte("bws\x02")) && !bytes.Contains(raw[:8], []byte("bws\x02")) {
		t.Fatalf("magic: %x", raw[:8])
	}
	got, err := DecodeSite(raw)
	if err != nil || !reflect.DeepEqual(got, s) {
		t.Fatalf("%v\n got %+v\nwant %+v", err, got, s)
	}
	again, _ := got.Encode()
	if !bytes.Equal(again, raw) {
		t.Fatal("re-encoding differs")
	}
}

// The vector: the hash of one name under one site, fixed by the domain
// string, and recomputed here from the rule in docs/spec.md section 2.1.
func TestNameHashVector(t *testing.T) {
	var site [32]byte
	for i := range site {
		site[i] = byte(i)
	}
	h := sha256.Sum256(append(append([]byte("bweb site name v1"), site[:]...), "www.example.com"...))
	if NameHash(site, "WWW.Example.com.") != h {
		t.Fatal("NameHash does not fold case and the trailing dot")
	}
	const want = "c6d42d16f20653ed0386e2ecf83e903d334b31af2b08d946a3fba0c38cd9710f"
	if got := hex.EncodeToString(h[:]); got != want {
		t.Fatalf("NameHash vector changed: %s", got)
	}
}

func TestSiteV2Refusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edit   func(*Site)
		reason string
	}{
		{"no names", func(s *Site) { s.Names = nil }, "hosts"},
		{"names not ascending", func(s *Site) { s.Names[0], s.Names[1] = s.Names[1], s.Names[0] }, "list"},
		{"names repeated", func(s *Site) { s.Names[1] = s.Names[0] }, "list"},
		{"status 200", func(s *Site) { s.Redirects[1].Status = 200 }, "redirect"},
		{"prefix without slash", func(s *Site) { s.Redirects[1].Prefix = "old/" }, "redirect"},
		{"target with a space", func(s *Site) { s.Redirects[1].Target = "/a b" }, "redirect"},
		{"target http", func(s *Site) { s.Redirects[0].Target = "http://docs.example.com/" }, "redirect"},
		{"target to an address", func(s *Site) { s.Redirects[0].Target = "https://192.0.2.1/" }, "redirect"},
		{"target with a query", func(s *Site) { s.Redirects[0].Target = "https://docs.example.com/?a" }, "redirect"},
		{"target with a user", func(s *Site) { s.Redirects[0].Target = "https://u@docs.example.com/" }, "redirect"},
		{"target protocol-relative", func(s *Site) { s.Redirects[1].Target = "//evil.example/" }, "redirect"},
		{"too many rules", func(s *Site) {
			for len(s.Redirects) <= MaxRedirects {
				s.Redirects = append(s.Redirects, s.Redirects[1])
			}
		}, "list"},
	} {
		s := site2()
		tc.edit(s)
		_, err := DecodeSite(encodeRaw(t, s))
		if got := Reason(err); got != tc.reason {
			t.Errorf("%s: %v (%s), want %s", tc.name, err, got, tc.reason)
		}
	}
	// A version 1 record with version 2's fields, and the reverse, are
	// refused by the encoder.
	s := site()
	s.Redirects = site2().Redirects
	if _, err := s.Encode(); Reason(err) != "version" {
		t.Fatal(err)
	}
	s = site2()
	s.Hosts = []string{"docs.example.com"}
	if _, err := s.Encode(); Reason(err) != "version" {
		t.Fatal(err)
	}
	// An unknown version is refused as a magic: a node never serves a site
	// by a record it cannot read whole.
	raw := encodeRaw(t, site2())
	i := bytes.Index(raw, []byte("bws\x02"))
	raw[i+3] = 3
	if _, err := DecodeSite(raw); Reason(err) != "magic" {
		t.Fatal(err)
	}
}

// encodeRaw writes a record without the encoder's own check, so a decoder
// refusal can be tested.
func encodeRaw(t *testing.T, s *Site) []byte {
	t.Helper()
	raw, err := encode(s.fields(), s.Extra)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAnswersAndRedirects(t *testing.T) {
	s := site2()
	for name, want := range map[string]bool{"docs.example.com": true, "WWW.docs.example.com.": true, "other.example.com": false} {
		if s.Answers(name) != want {
			t.Errorf("Answers(%q) = %v", name, !want)
		}
	}
	v1 := site()
	if !v1.Answers("docs.example.com") || v1.Answers("x.example.com") {
		t.Fatal("version 1 Answers")
	}
	for _, tc := range []struct{ name, path, loc string }{
		{"www.docs.example.com", "/a/b.html", "https://docs.example.com/a/b.html"},
		{"docs.example.com", "/old/x/y", "/new/x/y"},
		{"docs.example.com", "/old/", "/new/"},
		{"docs.example.com", "/old", ""},
		{"docs.example.com", "/guide", "/guide/"},
		{"docs.example.com", "/guide/a", ""},
		{"docs.example.com", "/index.html", ""},
	} {
		loc, _, ok := s.RedirectFor(tc.name, tc.path)
		if loc != tc.loc || ok != (tc.loc != "") {
			t.Errorf("RedirectFor(%s, %s) = %q %v, want %q", tc.name, tc.path, loc, ok, tc.loc)
		}
	}
}

func TestSameChainNeverBackToV1(t *testing.T) {
	a, b := site2(), site()
	b.Seq = a.Seq + 1
	if SameChain(a, b) {
		t.Fatal("a version 1 token followed a version 2 one")
	}
	c := site2()
	c.Seq = a.Seq + 1
	if !SameChain(a, c) || !SameChain(site(), func() *Site { x := site2(); x.Seq = 4; return x }()) {
		t.Fatal("same chain")
	}
}

// TestRedirectNoOpenRedirect holds a rule's tail to a path on the target:
// a backslash, raw or encoded, matches no rule, a tail is percent-encoded,
// and no location starts with "//" or "/\".
func TestRedirectNoOpenRedirect(t *testing.T) {
	s := site2()
	s.Redirects = []Redirect{{Prefix: "/old/", Target: "/", Status: 301}}
	for _, tc := range []struct{ path, loc string }{
		{"/old/%5Cevil.com", ""},
		{"/old/%5cevil.com", ""},
		{"/old/\\evil.com", ""},
		{"/old//evil.com", ""},
		{"/old/%0d%0aSet-Cookie:x=1", "/%0d%0aSet-Cookie:x=1"},
		{"/old/a\r\nb", "/a%0D%0Ab"},
		{"/old/50%", "/50%25"},
		{"/old/a b", "/a%20b"},
		{"/old/x/y", "/x/y"},
	} {
		loc, _, ok := s.RedirectFor("docs.example.com", tc.path)
		if loc != tc.loc || ok != (tc.loc != "") {
			t.Errorf("RedirectFor(%q) = %q %v, want %q", tc.path, loc, ok, tc.loc)
		}
	}
	for _, r := range []Redirect{
		{Prefix: "/a/", Target: "/\\evil.example/", Status: 301},
		{Prefix: "/a\\/", Target: "/b/", Status: 301},
		{Prefix: "/a/", Target: "https://x.example/\\", Status: 301},
	} {
		if r.check() == nil {
			t.Errorf("rule %+v passed", r)
		}
	}
}

// TestFoldNameASCII refuses a name that is not ASCII, so no Unicode case
// rule (the Kelvin sign lowers to "k") makes another name one of a site's.
func TestFoldNameASCII(t *testing.T) {
	if f, ok := FoldName("Docs.Example.COM."); !ok || f != "docs.example.com" {
		t.Fatalf("FoldName = %q %v", f, ok)
	}
	if f, _ := FoldName("a.example.."); f != "a.example." {
		t.Fatalf("more than one dot taken: %q", f)
	}
	s := site2()
	if _, ok := FoldName("Key.example"); ok {
		t.Fatal("non-ASCII folded")
	}
	if s.Answers("DOCS.EXAMPLE.CO\u041c") || s.Answers("docs.example.com..") {
		t.Fatal("answered a name it does not carry")
	}
}
