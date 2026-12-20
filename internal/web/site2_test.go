package web

import (
	"bytes"
	"fmt"
	"sort"
	"testing"

	"github.com/lightwebinc/bweb/siterec"
)

// record2 is a version 2 record for id that answers names, with rules.
func record2(id byte, names []string, rules ...siterec.Redirect) *siterec.Site {
	rec := &siterec.Site{Version: 2, Redirects: rules}
	rec.Site[0] = id
	for _, n := range names {
		rec.Names = append(rec.Names, siterec.NameHash(rec.Site, n))
	}
	sort.Slice(rec.Names, func(i, j int) bool { return bytes.Compare(rec.Names[i][:], rec.Names[j][:]) < 0 })
	return rec
}

// A version 2 record's names are matched by hash at the request; a name two
// records claim is served by neither; a name the configuration binds wins.
func TestVersion2SitesByHash(t *testing.T) {
	s, _, _ := testServer(t, "")
	old := s.sites.Load()
	bound := old.bound["one.example"]
	www := siterec.NameHash(record2(1, nil).Site, "www.three.example")
	three := &Site{ID: "site_three", Bucket: "b1", Index: "index.html", Public: true, Claimed: true,
		Record: record2(1, []string{"three.example", "www.three.example", "both.example", "one.example"},
			siterec.Redirect{Name: &www, Prefix: "/", Target: "https://three.example/", Status: 301},
			siterec.Redirect{Prefix: "/old/", Target: "/about/", Status: 308})}
	four := &Site{ID: "site_four", Bucket: "b2", Index: "index.html", Public: true, Claimed: true,
		Record: record2(2, []string{"both.example"})}
	s.SetSites([]*Site{bound, three, four})

	if w := get(s, "GET", "three.example", "/"); w.Code != 200 || w.Body.String() != "home" || w.Header().Get("Bweb-Site") != "site_three" {
		t.Fatalf("by hash: %d %q", w.Code, w.Body.String())
	}
	if w := get(s, "GET", "Three.Example.:8080", "/about/"); w.Code != 200 || w.Body.String() != "about" {
		t.Fatalf("by hash, case and port: %d", w.Code)
	}
	if w := get(s, "GET", "both.example", "/"); w.Code != 404 {
		t.Fatalf("a name two records claim: %d", w.Code)
	}
	if w := get(s, "GET", "one.example", "/"); w.Header().Get("Bweb-Site") != "site_one" {
		t.Fatalf("a bound name went to a record: %v", w.Header())
	}
	if w := get(s, "GET", "www.three.example", "/a/b?q=1"); w.Code != 301 || w.Header().Get("Location") != "https://three.example/a/b" {
		t.Fatalf("redirect for a name: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := get(s, "HEAD", "three.example", "/old/x/"); w.Code != 308 || w.Header().Get("Location") != "/about/x/" {
		t.Fatalf("redirect for any name: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := get(s, "GET", "nobody.example", "/"); w.Code != 404 {
		t.Fatalf("unknown name: %d", w.Code)
	}
}

// A redirect's tail comes from the escaped path: an encoded backslash or a
// path that would read as another host gets no redirect, and an encoded
// line break stays encoded.
func TestRedirectEscapedTail(t *testing.T) {
	s, _, _ := testServer(t, "")
	site := &Site{ID: "site_three", Bucket: "b1", Index: "index.html", Public: true, Claimed: true,
		Record: record2(1, []string{"three.example"}, siterec.Redirect{Prefix: "/old/", Target: "/", Status: 301})}
	s.SetSites([]*Site{site})
	for _, p := range []string{"/old/%5Cevil.com", "/old/%5cevil.com/"} {
		if w := get(s, "GET", "three.example", p); w.Code == 301 {
			t.Errorf("%s: redirected to %q", p, w.Header().Get("Location"))
		}
	}
	if w := get(s, "GET", "three.example", "/old//evil.com"); w.Header().Get("Location") != "/evil.com" {
		t.Fatalf("a doubled slash is cleaned to a path here: %q", w.Header().Get("Location"))
	}
	if w := get(s, "GET", "three.example", "/old/%0d%0aSet-Cookie:%20x=1"); w.Code != 301 || w.Header().Get("Location") != "/%0d%0aSet-Cookie:%20x=1" || w.Header().Get("Set-Cookie") != "" {
		t.Fatalf("encoded line break: %d %q", w.Code, w.Header().Get("Location"))
	}
}

// A name asked for is kept in the table's index, known or not, and a name
// that is not ASCII reaches no site.
func TestSiteTableIndex(t *testing.T) {
	s, _, _ := testServer(t, "")
	site := &Site{ID: "site_three", Bucket: "b1", Index: "index.html", Public: true, Claimed: true,
		Record: record2(1, []string{"three.example", "kelvin.example"})}
	s.SetSites([]*Site{site})
	tab := s.sites.Load()
	if tab.site("three.example") != site || tab.site("nobody.example") != nil {
		t.Fatal("match")
	}
	if !tab.unknown["nobody.example"] {
		t.Fatal("unknown name not kept")
	}
	if tab.index["three.example"] != site {
		t.Fatal("known name not indexed")
	}
	if w := get(s, "GET", "Kelvin.example", "/"); w.Code != 404 {
		t.Fatalf("non-ASCII name: %d", w.Code)
	}
	// Random names past the bound evict, never grow the cache, and never
	// crowd out a name a site answers.
	for i := range maxUnknown + 500 {
		if tab.site(fmt.Sprintf("r%d.example", i)) != nil {
			t.Fatal("a random name matched")
		}
	}
	if len(tab.unknown) != maxUnknown || tab.index["three.example"] != site || tab.site("three.example") != site {
		t.Fatalf("unknown %d, known kept %v", len(tab.unknown), tab.index["three.example"] == site)
	}
}
