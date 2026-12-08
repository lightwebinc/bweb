package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// sigV4 recomputes a request's Signature Version 4 signature from what
// arrived, by the specification's steps and not by the store's code: the
// query is parsed and encoded again here.
func sigV4(r *http.Request, secret string) string {
	q := r.URL.Query()
	names := make([]string, 0, len(q))
	for n := range q {
		names = append(names, n)
	}
	sort.Strings(names)
	var parts []string
	for _, n := range names {
		parts = append(parts, strings.ReplaceAll(url.QueryEscape(n), "+", "%20")+"="+strings.ReplaceAll(url.QueryEscape(q.Get(n)), "+", "%20"))
	}
	date := r.Header.Get("X-Amz-Date")
	canonical := strings.Join([]string{r.Method, r.URL.EscapedPath(), strings.Join(parts, "&"),
		"host:" + r.Host, "x-amz-content-sha256:" + r.Header.Get("X-Amz-Content-Sha256"), "x-amz-date:" + date, "",
		"host;x-amz-content-sha256;x-amz-date", r.Header.Get("X-Amz-Content-Sha256")}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	scope := date[:8] + "/us-east-1/s3/aws4_request"
	mac := func(k []byte, s string) []byte { h := hmac.New(sha256.New, k); h.Write([]byte(s)); return h.Sum(nil) }
	k := mac(mac(mac(mac([]byte("AWS4"+secret), date[:8]), "us-east-1"), "s3"), "aws4_request")
	return hex.EncodeToString(mac(k, "AWS4-HMAC-SHA256\n"+date+"\n"+scope+"\n"+hex.EncodeToString(sum[:])))
}

// A listing is signed over its query as sent, pages by start-after, and
// reads keys the XML escapes.
func TestStoreList(t *testing.T) {
	keys := []string{"a b/ü&1.html", "css/site.css", "index.html", "z+y=1/~x.js"}
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := regexp.MustCompile(`Signature=([0-9a-f]{64})$`).FindStringSubmatch(r.Header.Get("Authorization"))
		if m == nil || m[1] != sigV4(r, "sk") {
			http.Error(w, "<Error><Code>SignatureDoesNotMatch</Code><Message>signature</Message></Error>", http.StatusForbidden)
			return
		}
		if r.URL.Path != "/docs" || r.URL.Query().Get("list-type") != "2" {
			http.Error(w, "not a listing", http.StatusBadRequest)
			return
		}
		after := r.URL.Query().Get("start-after")
		asked = append(asked, after)
		var b strings.Builder
		n := 0
		for _, k := range keys {
			if k > after && n < 3 {
				esc := strings.NewReplacer("&", "&amp;", "<", "&lt;").Replace(k)
				fmt.Fprintf(&b, "<Contents><Key>%s</Key><ETag>&quot;e%d&quot;</ETag><Size>%d</Size></Contents>", esc, n, 10+n)
				n++
			}
		}
		more := after == ""
		_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><ListBucketResult><IsTruncated>%t</IsTruncated>%s</ListBucketResult>`, more, b.String())
	}))
	defer srv.Close()
	s, err := NewS3Store(StoreConfig{Endpoint: srv.URL, Region: "us-east-1", AccessKey: "AK", Secret: "sk"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	page, more, err := s.List(ctx, "docs", "")
	if err != nil || !more || len(page) != 3 || page[0].Key != keys[0] || page[0].ETag != `"e0"` || page[2].Size != 12 {
		t.Fatalf("first page: %+v %t %v", page, more, err)
	}
	page, more, err = s.List(ctx, "docs", page[2].Key)
	if err != nil || more || len(page) != 1 || page[0].Key != keys[3] {
		t.Fatalf("second page: %+v %t %v", page, more, err)
	}
	// A key with every kind of byte a query must encode is signed as sent.
	if _, _, err := s.List(ctx, "docs", keys[3]); err != nil {
		t.Fatalf("after %q: %v", keys[3], err)
	}
	if _, _, err := s.List(ctx, "docs", keys[0]); err != nil {
		t.Fatalf("after %q: %v", keys[0], err)
	}
	if len(asked) != 4 || asked[1] != "index.html" || asked[2] != keys[3] || asked[3] != keys[0] {
		t.Fatalf("asked after %q", asked)
	}
	bad, _ := NewS3Store(StoreConfig{Endpoint: srv.URL, Region: "us-east-1", AccessKey: "AK", Secret: "other"})
	if _, _, err := bad.List(ctx, "docs", ""); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("a wrong secret: %v", err)
	}
}

// pagedLister lists keys k0..kN-1 of size i+1, three a page.
type pagedLister struct {
	n     int
	fail  bool
	calls int
}

func (p *pagedLister) List(_ context.Context, _, after string) ([]Object, bool, error) {
	p.calls++
	if p.fail {
		return nil, false, errors.New("no listing")
	}
	var out []Object
	for i := 0; i < p.n; i++ {
		k := fmt.Sprintf("k%03d", i)
		if k <= after {
			continue
		}
		if len(out) == 3 {
			return out, true, nil
		}
		out = append(out, Object{Key: k, Size: uint64(i + 1)})
	}
	return out, false, nil
}

// A bucket's size is every page's objects added up, the next page asked
// after the last key; a listing that fails is an error, not a size.
func TestBucketBytes(t *testing.T) {
	l := &pagedLister{n: 10}
	if n, err := BucketBytes(context.Background(), l, "b"); err != nil || n != 55 || l.calls != 4 {
		t.Fatalf("ten objects: %d %v, %d pages", n, err, l.calls)
	}
	if n, err := BucketBytes(context.Background(), &pagedLister{}, "b"); err != nil || n != 0 {
		t.Fatalf("empty: %d %v", n, err)
	}
	if _, err := BucketBytes(context.Background(), &pagedLister{n: 4, fail: true}, "b"); err == nil {
		t.Fatal("a failed listing gave a size")
	}
	if _, err := BucketBytes(context.Background(), emptyMore{}, "b"); err == nil {
		t.Fatal("an empty page that says more follow gave a size")
	}
}

// emptyMore answers an empty page that says more follow.
type emptyMore struct{}

func (emptyMore) List(context.Context, string, string) ([]Object, bool, error) { return nil, true, nil }
