package challenge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lightwebinc/bweb/siterec"
)

// content is a site's objects, by key.
type content map[string][]byte

func etagOf(b []byte) string {
	h := sha256.Sum256(b)
	return `"` + hex.EncodeToString(h[:8]) + `"`
}

// siteContent is a small site with one object large enough to be sampled
// by range.
func siteContent() content {
	big := make([]byte, sampleWhole+3<<20)
	for i := range big {
		big[i] = byte(i*7 + i>>11)
	}
	return content{"index.html": []byte("<h1>home</h1>"), "404.html": []byte("<h1>not here</h1>"), "css/site.css": []byte("body{}"),
		"js/app.js": []byte("console.log(1)"), "about/index.html": []byte("<h1>about</h1>"), "media/film.bin": big}
}

// store is the publisher's store over content: a Reference that pages two
// keys at a time and answers one byte range.
type store struct {
	objs content
	fail bool
	bad  map[string]bool // keys listed and not served
}

func (s *store) List(_ context.Context, _, after string) ([]Object, bool, error) {
	if s.fail {
		return nil, false, errors.New("store down")
	}
	var keys []string
	for k := range s.objs {
		if k > after {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	more := len(keys) > 2
	if more {
		keys = keys[:2]
	}
	var out []Object
	for _, k := range keys {
		out = append(out, Object{Key: k, ETag: etagOf(s.objs[k]), Size: uint64(len(s.objs[k]))})
	}
	return out, more, nil
}

func (s *store) Read(_ context.Context, _, key string, head bool, cond http.Header) (*Answer, error) {
	if s.fail || s.bad[key] {
		return nil, errors.New("store down")
	}
	b, ok := s.objs[key]
	if !ok {
		return &Answer{Status: http.StatusNotFound, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	a := &Answer{Status: http.StatusOK, Header: http.Header{}}
	a.Header.Set("ETag", etagOf(b))
	if rng := cond.Get("Range"); rng != "" {
		var from, to int
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &from, &to); err != nil || from > to || to >= len(b) {
			return nil, fmt.Errorf("range %q", rng)
		}
		b, a.Status = b[from:to+1], http.StatusPartialContent
	}
	a.Header.Set("Content-Length", fmt.Sprint(len(b)))
	if head {
		b = nil
	}
	a.Body = io.NopCloser(bytes.NewReader(b))
	return a, nil
}

// server is a web server over content, as bweb answers a site: the index
// document at a directory path, the error document with 404 for a key it
// does not hold. Its faults are set by the fields.
type server struct {
	objs    content
	wrong   bool          // every body's first byte is flipped
	noETag  bool          // answers a validator of its own
	delay   time.Duration // before the first byte
	plain   bool          // answers 404 with no error document
	wantHos string
	hits    int
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.hits++
	if s.wantHos != "" && r.Host != s.wantHos {
		http.Error(w, "no such site", http.StatusNotFound)
		return
	}
	time.Sleep(s.delay)
	key := strings.TrimPrefix(r.URL.Path, "/")
	if key == "" || strings.HasSuffix(key, "/") {
		key += "index.html"
	}
	b, ok := s.objs[key]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		if !s.plain {
			_, _ = w.Write(s.objs["404.html"])
		}
		return
	}
	if s.wrong {
		b = append([]byte{b[0] ^ 1}, b[1:]...)
	}
	tag := etagOf(s.objs[key])
	if s.noETag {
		tag = `"mine"`
	}
	w.Header().Set("ETag", tag)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
}

func serve(t *testing.T, s *server) string {
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return srv.URL
}

// The addresses a challenge does not dial unless told it may: the rule is
// bcommon's resolve.IsPublic, and these are the ranges it must go on
// refusing here.
func TestPublicAddr(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "10.1.2.3", "192.168.1.1", "172.16.0.1", "169.254.1.1", "100.64.0.1", "100.127.255.254", "192.0.0.8",
		"198.18.0.1", "198.19.255.254", "0.0.0.0", "0.1.2.3", "224.0.0.1", "240.0.0.1", "255.255.255.255", "192.0.2.1", "198.51.100.1", "203.0.113.7",
		"::1", "fe80::1", "fc00::1", "ff02::1", "64:ff9b::a00:1", "64:ff9b:1::1", "2001:db8::1", "2002:a00:1::1", "::", "::ffff:10.1.2.3", "::ffff:127.0.0.1"} {
		if PublicAddr(net.ParseIP(a)) {
			t.Errorf("%s is dialed", a)
		}
	}
	if PublicAddr(nil) {
		t.Error("no address is dialed")
	}
	for _, a := range []string{"8.8.8.8", "100.63.255.255", "100.128.0.1", "198.17.255.255", "198.20.0.1", "192.0.1.1", "2606:4700::1", "::ffff:8.8.8.8"} {
		if !PublicAddr(net.ParseIP(a)) {
			t.Errorf("%s is refused", a)
		}
	}
}

// A client that is not private refuses a non-public address at the dial,
// before anything is sent, and a private one dials it.
func TestClientRefusesNonPublic(t *testing.T) {
	hit := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit = true }))
	defer srv.Close()
	if _, err := NewClient(false).Get(srv.URL); !errors.Is(err, errPrivate) || hit {
		t.Fatalf("a loopback server: err %v, reached %v", err, hit)
	}
	resp, err := NewClient(true).Get(srv.URL)
	if err != nil || !hit {
		t.Fatalf("a private client: err %v, reached %v", err, hit)
	}
	_ = resp.Body.Close()
}

// What a challenge holds a server to, fault by fault, and what it does not
// blame a server for.
func TestChallenge(t *testing.T) {
	ctx := context.Background()
	objs := siteContent()
	st := &store{objs: objs}
	newCh := func() *Challenge {
		ch := &Challenge{Ref: st, Bucket: "docs", Host: "www.example.com", Index: "index.html", Error: "404.html", Samples: 12, FirstByte: 2 * time.Second, Private: true}
		if err := ch.Prepare(ctx); err != nil {
			t.Fatal(err)
		}
		return ch
	}
	ch := newCh()
	if len(ch.keys) != len(objs) {
		t.Fatalf("%d keys listed of %d", len(ch.keys), len(objs))
	}
	// A key no path answers is never drawn: a directory marker, an empty
	// segment.
	objs["media/"], objs["a//b.txt"], objs["../up"] = []byte{}, []byte("x"), []byte("y")
	if marked := newCh(); len(marked.keys) != len(objs)-3 {
		t.Fatalf("%d keys drawn from, of %d servable", len(marked.keys), len(objs)-3)
	}
	delete(objs, "media/")
	delete(objs, "a//b.txt")
	delete(objs, "../up")
	run := func(ch *Challenge, s *server) Result {
		t.Helper()
		res, err := ch.Run(ctx, serve(t, s))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := run(ch, &server{objs: objs, wantHos: "www.example.com"}); !res.Pass() || res.Samples != 12 {
		t.Fatalf("a good server: %+v", res)
	}
	for name, s := range map[string]*server{
		"wrong bytes": {objs: objs, wrong: true}, "its own validator": {objs: objs, noETag: true},
		"a plain 404": {objs: objs, plain: true}, "another site's name": {objs: objs, wantHos: "other.example.com"},
	} {
		if res := run(ch, s); res.Pass() || res.Samples != 12 || len(res.Failures) != res.Samples-res.Passed {
			t.Errorf("%s passed: %+v", name, res)
		}
	}
	// Only the absent key fails a server whose one fault is its 404.
	if res := run(ch, &server{objs: objs, plain: true}); res.Passed != 11 {
		t.Errorf("a plain 404: %+v", res)
	}
	slow := newCh()
	slow.FirstByte = 20 * time.Millisecond
	if res := run(slow, &server{objs: objs, delay: 60 * time.Millisecond}); res.Passed != 0 || !strings.Contains(res.Failures[0], "first byte") {
		t.Errorf("a slow server: %+v", res)
	}
	// A server slow enough to outlast its challenge fails the reads not
	// made, and the challenge ends.
	short := newCh()
	short.Budget = 150 * time.Millisecond
	began := time.Now()
	if res := run(short, &server{objs: objs, delay: 100 * time.Millisecond}); res.Pass() || res.Samples != 12 || time.Since(began) > 3*time.Second ||
		!strings.Contains(res.Failures[len(res.Failures)-1], "time ran out") {
		t.Errorf("a server that outlasts its challenge: %+v after %v", res, time.Since(began))
	}
	if b := (&Challenge{Samples: 8, FirstByte: 2 * time.Second}).budget(); b != 96*time.Second {
		t.Errorf("budget %v", b)
	}
	if b := (&Challenge{Samples: 1024, FirstByte: time.Minute}).budget(); b != maxBudget {
		t.Errorf("budget %v", b)
	}
	// One read is a drawn key and nothing else.
	one := newCh()
	one.Samples = 1
	if res := run(one, &server{objs: objs}); !res.Pass() || res.Samples != 1 {
		t.Errorf("one sample: %+v", res)
	}
	// A server that is not there fails every read; an address a publisher
	// will not dial fails them unread.
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	if res, err := ch.Run(ctx, gone.URL); err != nil || res.Passed != 0 || res.Samples != 12 {
		t.Errorf("a server that is gone: %+v %v", res, err)
	}
	public := newCh()
	public.Private = false
	s := &server{objs: objs}
	if res := run(public, s); res.Passed != 0 || s.hits != 0 || !strings.Contains(res.Failures[0], "private") {
		t.Errorf("a loopback address: %+v, %d reads", res, s.hits)
	}
	// The challenger's own store failing is no verdict on the server.
	st.fail = true
	if _, err := ch.Run(ctx, serve(t, &server{objs: objs})); err == nil {
		t.Error("a store that is down gave a verdict")
	}
	st.fail = false
	// One object the store lists and cannot serve is drawn around: the
	// server is still judged on twelve reads, none of that object.
	var unreadable string
	for k := range objs {
		if k != "index.html" && k != "404.html" {
			unreadable = k
			break
		}
	}
	st.bad = map[string]bool{unreadable: true}
	met := 0
	for range 200 {
		res := run(ch, &server{objs: objs, wantHos: "www.example.com"})
		if !res.Pass() || res.Samples != 12 {
			t.Fatalf("one unreadable object: %+v", res)
		}
		for _, k := range res.Unread {
			if k != unreadable {
				t.Fatalf("%s was left unread, the unreadable one is %s", k, unreadable)
			}
		}
		if met += len(res.Unread); met > 0 {
			break
		}
	}
	if met == 0 {
		t.Fatal("the unreadable object was never drawn in 200 challenges")
	}
	// Every drawn object unreadable: the draws run out and there is no
	// verdict, and the error says how many draws were lost.
	st.bad = map[string]bool{}
	for k := range objs {
		if k != "index.html" && k != "404.html" {
			st.bad[k] = true
		}
	}
	only := &Challenge{Ref: st, Bucket: "docs", Host: "www.example.com", Index: "index.html", Error: "404.html", Samples: 12, FirstByte: 2 * time.Second, Private: true}
	if err := only.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	only.keys = slices.DeleteFunc(only.keys, func(o Object) bool { return !st.bad[o.Key] })
	if res, err := only.Run(ctx, serve(t, &server{objs: objs, wantHos: "www.example.com"})); err == nil || !strings.Contains(err.Error(), "draws met an object") {
		t.Fatalf("a store that serves no drawn object gave a verdict: %+v, %v", res, err)
	}
	st.bad = nil
	// A site with no error document: an absent key is a plain 404.
	none := newCh()
	none.Error = ""
	if res := run(none, &server{objs: objs, plain: true}); !res.Pass() {
		t.Errorf("no error document: %+v", res)
	}
	empty := &Challenge{Ref: &store{objs: content{}}, Bucket: "docs", Host: "www.example.com", Samples: 3, FirstByte: time.Second}
	if err := empty.Prepare(ctx); !errors.Is(err, ErrNoKeys) {
		t.Errorf("an empty bucket: %v", err)
	}
}

// New takes what a challenge reads from the site's record, and a client
// of the caller's own is the one samples are read with.
func TestNew(t *testing.T) {
	ctx := context.Background()
	objs := siteContent()
	st := &store{objs: objs}
	site := &siterec.Site{Bucket: "docs", Hosts: []string{"www.example.com", "example.com"}, Index: "index.html", Error: "404.html"}
	ch, err := New(st, site, 6, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if ch.Bucket != "docs" || ch.Host != "www.example.com" || ch.Index != "index.html" || ch.Error != "404.html" || ch.Samples != 6 || ch.FirstByte != 2*time.Second {
		t.Fatalf("%+v", ch)
	}
	if _, err := New(st, &siterec.Site{Bucket: "docs"}, 6, time.Second); err == nil {
		t.Error("a site with no host made a challenge")
	}
	if _, err := New(nil, site, 6, time.Second); err == nil {
		t.Error("no reference made a challenge")
	}
	// Private is off: the default client would refuse the loopback server,
	// and the caller's own client reads it.
	ch.Client = &http.Client{}
	if err := ch.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	if res, err := ch.Run(ctx, serve(t, &server{objs: objs, wantHos: "www.example.com"})); err != nil || !res.Pass() || res.Samples != 6 {
		t.Fatalf("the caller's client: %+v %v", res, err)
	}
}
