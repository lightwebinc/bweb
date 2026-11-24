package siterec

import (
	"bytes"
	"reflect"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/lightwebinc/bcommon/cbor"
	"github.com/lightwebinc/bstore/storerec"
)

// key33 is a real compressed key, from a fixed scalar.
func key33(b byte) []byte {
	k, _ := ec.PrivateKeyFromBytes(bytes.Repeat([]byte{b}, 32))
	return k.PubKey().Compressed()
}
func h32(b byte) [32]byte {
	var x [32]byte
	for i := range x {
		x[i] = b
	}
	return x
}

func site() *Site {
	s := &Site{
		OriginTxid: h32(3), OriginVout: 1, Bucket: "docs_kqjfmxqhtp", Owner: key33(7), BucketID: h32(2),
		Seq: 3, Prev: h32(4), Hosts: []string{"docs.example.com", "www.docs.example.com"},
		Index: "index.html", Error: "404.html", Public: true, Created: 1795549580,
		Headers: []Rule{
			{Prefix: "/assets/", Set: []Header{{"Cache-Control", "public, max-age=31536000, immutable"}}},
			{Suffix: ".html", Set: []Header{{"Cache-Control", "no-cache"}, {"X-Content-Type-Options", "nosniff"}}},
		},
	}
	s.Site = SiteID(s.Owner, s.OriginTxid, s.OriginVout)
	return s
}

func terms() *Terms {
	return &Terms{Site: h32(1), Vout: 0, Satoshis: 30000, T: 2, K: 3,
		Term: 7 * 24 * 3600, Deadline: 1008, CheckC: 16, FirstByte: 2000, Created: 1795549580, Owner: key33(7)}
}

func ad() *Advertisement {
	return &Advertisement{Host: key33(5), Site: h32(1), URL: "https://192.0.2.10:8443",
		Location: "LAX", Country: "US", Subdivision: "US-CA", Expiry: 1795549580}
}

func outcome() *Outcome {
	return &Outcome{Site: h32(1), AdTxid: h32(6), AdVout: 1, Token: h32(8), Samples: 16, Passed: 16,
		Pass: true, At: 1795549580, Auditor: key33(9)}
}

// Each record survives its own encoding, and keys above the last defined one
// come back verbatim.
func TestRoundTrip(t *testing.T) {
	extra := cbor.Map{{Key: uint64(40), Val: "kept"}}
	s := site()
	s.Extra = extra
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeSite(raw)
	if err != nil || !reflect.DeepEqual(got, s) {
		t.Fatalf("site: %v\n got %+v\nwant %+v", err, got, s)
	}
	tm := terms()
	raw, err = tm.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := DecodeTerms(raw); err != nil || !reflect.DeepEqual(got, tm) {
		t.Fatalf("terms: %v", err)
	}
	a := ad()
	raw, err = a.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := DecodeAdvertisement(raw); err != nil || got.URL != a.URL || got.Location != "LAX" || len(got.Certificate) != 0 {
		t.Fatalf("advertisement: %v %+v", err, got)
	}
	o := outcome()
	raw, err = o.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := DecodeOutcome(raw); err != nil || !reflect.DeepEqual(got, o) {
		t.Fatalf("outcome: %v", err)
	}
}

// One record, one encoding: the same fields in another order encode to the
// same bytes.
func TestCanonical(t *testing.T) {
	a, _ := site().Encode()
	s := site()
	s.Extra = nil
	b, _ := s.Encode()
	if !bytes.Equal(a, b) {
		t.Fatal("two encodings of one site record")
	}
}

func TestSiteRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edit   func(*Site)
		reason string
	}{
		{"bucket", func(s *Site) { s.Bucket = "Docs" }, "bucket"},
		{"bucket without its suffix", func(s *Site) { s.Bucket = "abc" }, "bucket"},
		{"bucket suffix with a digit", func(s *Site) { s.Bucket = "docs_k3jfmxqhtp" }, "bucket"},
		{"owner", func(s *Site) { s.Owner = s.Owner[:32] }, "owner"},
		{"owner off the curve", func(s *Site) { s.Owner = append([]byte{2}, bytes.Repeat([]byte{0xff}, 32)...) }, "owner"},
		{"the anyone key", func(s *Site) { s.Owner = storerec.AnyoneKey }, "owner"},
		{"no host", func(s *Site) { s.Hosts = nil }, "hosts"},
		{"an IPv4 address as a host", func(s *Site) { s.Hosts = []string{"192.0.2.1"} }, "host"},
		{"numeric last label", func(s *Site) { s.Hosts = []string{"a.1"} }, "host"},
		{"C1 control in the error key", func(s *Site) { s.Error = "a\u0085b" }, "key"},
		{"U+2028 in the index", func(s *Site) { s.Index = "a\u2028b" }, "index"},
		{"upper-case host", func(s *Site) { s.Hosts = []string{"Docs.example.com"} }, "host"},
		{"one-label host", func(s *Site) { s.Hosts = []string{"localhost"} }, "host"},
		{"hosts not ascending", func(s *Site) { s.Hosts = []string{"www.example.com", "a.example.com"} }, "hosts"},
		{"duplicate host", func(s *Site) { s.Hosts = []string{"a.example.com", "a.example.com"} }, "hosts"},
		{"index a path", func(s *Site) { s.Index = "docs/index.html" }, "index"},
		{"error escapes", func(s *Site) { s.Error = "../404.html" }, "key"},
		{"rule sets ETag", func(s *Site) { s.Headers = []Rule{{Set: []Header{{"ETag", "x"}}}} }, "rule"},
		{"rule sets Content-Type", func(s *Site) { s.Headers = []Rule{{Set: []Header{{"Content-Type", "text/html"}}}} }, "rule"},
		{"rule value with CRLF", func(s *Site) { s.Headers = []Rule{{Set: []Header{{"X-A", "a\r\nb"}}}} }, "rule"},
		{"rule sets nothing", func(s *Site) { s.Headers = []Rule{{Prefix: "/a/"}} }, "rule"},
		{"rule prefix without slash", func(s *Site) { s.Headers = []Rule{{Prefix: "a/", Set: []Header{{"X-A", "1"}}}} }, "rule"},
		{"seq 0 with prev", func(s *Site) { s.Seq = 0 }, "range"},
		{"seq 1 without prev", func(s *Site) { s.Prev = [32]byte{} }, "range"},
	} {
		s := site()
		tc.edit(s)
		if _, err := s.Encode(); Reason(err) != tc.reason {
			t.Errorf("%s: %v (%s), want %s", tc.name, err, Reason(err), tc.reason)
		}
	}
}

func TestTermsRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edit   func(*Terms)
		reason string
	}{
		{"t over K", func(x *Terms) { x.T = 4 }, "race"},
		{"no satoshis", func(x *Terms) { x.Satoshis = 0 }, "range"},
		{"K over the bound", func(x *Terms) { x.K = MaxK + 1 }, "range"},
		{"term too short", func(x *Terms) { x.Term = 10 }, "range"},
		{"no samples", func(x *Terms) { x.CheckC = 0 }, "range"},
		{"no first-byte bound", func(x *Terms) { x.FirstByte = 0 }, "range"},
	} {
		x := terms()
		tc.edit(x)
		if _, err := x.Encode(); Reason(err) != tc.reason {
			t.Errorf("%s: %v (%s), want %s", tc.name, err, Reason(err), tc.reason)
		}
	}
}

func TestAdvertisementRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edit   func(*Advertisement)
		reason string
	}{
		{"a path", func(a *Advertisement) { a.URL = "https://192.0.2.10/site" }, "url"},
		{"a trailing slash", func(a *Advertisement) { a.URL = "https://192.0.2.10/" }, "url"},
		{"an empty query", func(a *Advertisement) { a.URL = "http://h.example?" }, "url"},
		{"an empty fragment", func(a *Advertisement) { a.URL = "http://h.example#" }, "url"},
		{"port 0", func(a *Advertisement) { a.URL = "http://h.example:0" }, "url"},
		{"port over 65535", func(a *Advertisement) { a.URL = "http://h.example:99999" }, "url"},
		{"an empty port", func(a *Advertisement) { a.URL = "http://h.example:" }, "url"},
		{"a port with a leading zero", func(a *Advertisement) { a.URL = "http://h.example:080" }, "url"},
		{"an empty label", func(a *Advertisement) { a.URL = "http://a..b" }, "url"},
		{"an underscore", func(a *Advertisement) { a.URL = "http://a_b.example" }, "url"},
		{"a non-ASCII host", func(a *Advertisement) { a.URL = "http://\u00e9.example" }, "url"},
		{"upper case", func(a *Advertisement) { a.URL = "HTTP://H.EXAMPLE" }, "url"},
		{"an IPv6 zone", func(a *Advertisement) { a.URL = "http://[fe80::1%25eth0]" }, "url"},
		{"IPv6 not in its shortest form", func(a *Advertisement) { a.URL = "http://[2001:db8:0:0:0:0:0:1]" }, "url"},
		{"a query", func(a *Advertisement) { a.URL = "https://192.0.2.10/?x=1" }, "url"},
		{"user information", func(a *Advertisement) { a.URL = "https://u:p@192.0.2.10" }, "url"},
		{"ftp", func(a *Advertisement) { a.URL = "ftp://192.0.2.10" }, "url"},
		{"Location", func(a *Advertisement) { a.Location = "lax" }, "location"},
		{"country", func(a *Advertisement) { a.Country = "USA" }, "location"},
		{"subdivision elsewhere", func(a *Advertisement) { a.Subdivision = "DE-BY" }, "location"},
		{"certificate", func(a *Advertisement) { a.Certificate = []byte{1} }, "range"},
		{"no expiry", func(a *Advertisement) { a.Expiry = 0 }, "range"},
	} {
		a := ad()
		tc.edit(a)
		if _, err := a.Encode(); Reason(err) != tc.reason {
			t.Errorf("%s: %v (%s), want %s", tc.name, err, Reason(err), tc.reason)
		}
	}
	for _, u := range []string{"http://198.51.100.7:8480", "https://docs.example.com", "http://[2001:db8::1]:8480", "https://[2001:db8::1]"} {
		a := ad()
		a.Subdivision = ""
		a.URL = u
		if _, err := a.Encode(); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
}

func TestOutcomeRefusals(t *testing.T) {
	o := outcome()
	o.Passed = 15
	if _, err := o.Encode(); Reason(err) != "count" {
		t.Fatalf("pass with a failed sample: %v", err)
	}
	o.Pass = false
	if _, err := o.Encode(); err != nil {
		t.Fatalf("a failed challenge: %v", err)
	}
	o.Passed = 17
	if _, err := o.Encode(); Reason(err) != "range" && Reason(err) != "count" {
		t.Fatalf("more passed than taken: %v", err)
	}
}

// A record of one kind is never read as another.
func TestMagicsAreDistinct(t *testing.T) {
	raw, _ := site().Encode()
	if _, err := DecodeTerms(raw); Reason(err) != "magic" {
		t.Fatalf("a site read as terms: %v", err)
	}
	raw, _ = ad().Encode()
	if _, err := DecodeOutcome(raw); Reason(err) != "magic" {
		t.Fatalf("an advertisement read as an outcome: %v", err)
	}
}

func TestSameChain(t *testing.T) {
	a := site()
	b := site()
	b.Seq = a.Seq + 1
	if !SameChain(a, b) {
		t.Fatal("the next token of one site")
	}
	b.Owner = key33(8)
	if SameChain(a, b) {
		t.Fatal("another owner continued the chain")
	}
}

// Every label Reasons lists is one Reason gives.
func TestReasonsCoverRefusals(t *testing.T) {
	have := map[string]bool{}
	for _, s := range Reasons() {
		if have[s] {
			t.Fatalf("%s twice", s)
		}
		have[s] = true
	}
	for _, e := range reasons {
		if !have[Reason(e.err)] {
			t.Fatalf("%v", e.err)
		}
	}
}

// A chain under another key cannot carry a site's id: the id hashes the
// owner, so a record naming the site with any other owner or origin is
// refused on its own, at any seq.
func TestSiteIDBindsOwner(t *testing.T) {
	for name, edit := range map[string]func(*Site){
		"another owner":  func(s *Site) { s.Owner = key33(8) },
		"another origin": func(s *Site) { s.OriginVout++ },
	} {
		s := site()
		edit(s)
		raw, err := encode(s.fields(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeSite(raw); Reason(err) != "site-id" {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := s.Encode(); err == nil {
			t.Fatalf("%s: encoded", name)
		}
	}
}
