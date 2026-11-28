package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// whoisNode answers as a node does: the site it serves, the object's
// content hash as its ETag and its closure root.
type whoisNode struct{ site, sha, root string }

func (n *whoisNode) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	if n.site != "" {
		w.Header().Set("Bweb-Site", n.site)
	}
	w.Header().Set("ETag", `"`+n.sha+`"`)
	w.Header().Set("Bweb-Root", n.root)
}

// A URL a node serves, turned into what is known of it: the node's word
// (site, hash, root) and the engine's records (owner, bucket, the open race,
// the advertising server), with the deny entries that refuse it, narrowest
// first. A node that does not answer leaves a note, not an error.
func TestWhois(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	x := r.racing()
	defer func() { x.h.Close() }()
	n := r.node(r.serve(&server{objs: x.st.objs}), x.site)
	n.advertise(t, x.site)
	id, err := x.rc.Open(ctx, x.site, offer)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(x.st.objs["index.html"])
	node := &whoisNode{site: x.site, sha: hex.EncodeToString(sum[:]), root: strings.Repeat("ab", 32)}
	srv := httptest.NewServer(node)
	defer srv.Close()
	client := &http.Client{Timeout: 5 * time.Second}
	w, err := LookupURL(ctx, client, r.engURL, srv.URL+"/index.html")
	if err != nil {
		t.Fatal(err)
	}
	if w.Status != 200 || w.Site != x.site || w.SHA256 != node.sha || w.Root != node.root || w.Owner != x.h.Identity() || w.Bucket != docs.Bucket ||
		w.Token == "" || w.Named {
		t.Fatalf("whois: %+v", w)
	}
	if len(w.Races) != 1 || w.Races[0].Terms != id || w.Races[0].Satoshis != offer.Satoshis || len(w.Servers) != 1 || w.Servers[0].Host != n.h.Identity() {
		t.Fatalf("races %+v servers %+v", w.Races, w.Servers)
	}
	want := "root:" + node.root + " sha256:" + node.sha + " site:" + x.site + " owner:" + x.h.Identity()
	if strings.Join(w.Deny, " ") != want {
		t.Fatalf("deny %v, want %s", w.Deny, want)
	}
	// A host name the record names: named, and a host: entry last.
	w, err = LookupURL(ctx, &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(srv.URL, "http://"))
	}}}, r.engURL, "http://www.example.com/index.html")
	if err != nil || !w.Named || w.Deny[len(w.Deny)-1] != "host:www.example.com" {
		t.Fatalf("by name: %+v %v", w, err)
	}
	// No node: a note, and what the engine says of no site is nothing.
	srv.Close()
	w, err = LookupURL(ctx, client, r.engURL, srv.URL+"/")
	if err != nil || len(w.Notes) == 0 || w.Site != "" || len(w.Deny) != 0 {
		t.Fatalf("no node: %+v %v", w, err)
	}
}
