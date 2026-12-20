package front

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// MissingPath is a path the check asks for that no site should hold.
const MissingPath = "/.bweb-front-check/missing"

// Check sends one fixed set of requests through a front and straight to
// bweb and compares the answers (the contract of docs/front.md).
type Check struct {
	// Name is the host name asked for, a name the front serves.
	Name string
	// Front is the front's https origin, "https://<name>[:port]"; HTTP its
	// port 80 origin, "http://<name>[:port]", or "" to skip line 4.
	Front, HTTP string
	// Dial, when set, is the IP address every connection to the front is
	// made to, at the URL's port, whatever the name resolves to.
	Dial string
	// Bweb is bweb's own origin, "http://127.0.0.1:8480".
	Bweb string
	// Paths are the paths compared; none is "/".
	Paths []string
	// Insecure skips the certificate's verification (a lab authority).
	Insecure bool
	// Timeout bounds each request; zero is 15 s.
	Timeout time.Duration
}

// Difference is one way the front's answer was not bweb's.
type Difference struct {
	Request string
	What    string
}

func (d Difference) String() string { return d.Request + ": " + d.What }

type answer struct {
	status int
	header http.Header
	body   [32]byte
	// encoded is an answer the client decoded (its Content-Encoding is
	// then gone from header).
	encoded bool
}

// sameEntity reports a compressed answer's ETag as the front writes it
// for bweb's tag t: Caddy's "<t>-<encoding>" or NGINX's weak W/<t>.
func sameEntity(t, got string) bool {
	if got == "W/"+t {
		return true
	}
	in := strings.TrimSuffix(strings.TrimPrefix(t, `"`), `"`)
	for _, enc := range []string{"gzip", "zstd", "br"} {
		if got == `"`+in+"-"+enc+`"` {
			return true
		}
	}
	return false
}

func (c *Check) client(front bool) *http.Client {
	t := &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{InsecureSkipVerify: c.Insecure, MinVersion: tls.VersionTLS12}} //nolint:gosec // only when asked, for a lab authority
	if front && c.Dial != "" {
		d := &net.Dialer{Timeout: 10 * time.Second}
		t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			return d.DialContext(ctx, network, net.JoinHostPort(c.Dial, port))
		}
	}
	timeout := c.Timeout
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	return &http.Client{Transport: t, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (c *Check) do(ctx context.Context, cl *http.Client, method, base, p string, hdr http.Header) (*answer, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+p, nil)
	if err != nil {
		return nil, err
	}
	req.Host = c.Name
	for k, v := range hdr {
		req.Header[k] = v
	}
	resp, err := cl.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(resp.Body, 64<<20)); err != nil {
		return nil, err
	}
	return &answer{status: resp.StatusCode, header: resp.Header, body: [32]byte(h.Sum(nil)), encoded: resp.Uncompressed}, nil
}

// Run sends the set and returns every difference; an error is a check
// that could not be made (bweb did not answer).
func (c *Check) Run(ctx context.Context) ([]Difference, error) {
	if _, err := url.Parse(c.Front); err != nil || !strings.HasPrefix(c.Front, "https://") {
		return nil, fmt.Errorf("the front is an https origin: %q", c.Front)
	}
	fc, bc := c.client(true), c.client(false)
	paths := c.Paths
	if len(paths) == 0 {
		paths = []string{"/"}
	}
	paths = append(append([]string(nil), paths...), MissingPath)
	var diffs []Difference
	for _, p := range paths {
		plain, err := c.do(ctx, bc, http.MethodGet, c.Bweb, p, nil)
		if err != nil {
			return nil, fmt.Errorf("bweb, GET %s: %w", p, err)
		}
		reqs := []struct {
			method string
			hdr    http.Header
		}{
			{http.MethodGet, nil},
			{http.MethodHead, nil},
			{http.MethodGet, http.Header{"Range": {"bytes=0-0"}}},
			{http.MethodPost, nil},
		}
		if et := plain.header.Get("ETag"); et != "" {
			reqs = append(reqs, struct {
				method string
				hdr    http.Header
			}{http.MethodGet, http.Header{"If-None-Match": {et}}})
		}
		for _, r := range reqs {
			name := r.method + " " + p
			for k := range r.hdr {
				name += " " + k
			}
			want, err := c.do(ctx, bc, r.method, c.Bweb, p, r.hdr)
			if err != nil {
				return nil, fmt.Errorf("bweb, %s: %w", name, err)
			}
			got, err := c.do(ctx, fc, r.method, c.Front, p, r.hdr)
			if err != nil {
				diffs = append(diffs, Difference{name, "the front did not answer: " + err.Error()})
				continue
			}
			if r.method == http.MethodPost {
				// A refusal: the status and what it allows are the
				// contract; the text of the refusal is each server's own.
				if got.status != want.status || got.header.Get("Allow") != want.header.Get("Allow") {
					diffs = append(diffs, Difference{name, fmt.Sprintf("status %d allowing %q, bweb %d allowing %q", got.status, got.header.Get("Allow"), want.status, want.header.Get("Allow"))})
				}
				continue
			}
			diffs = append(diffs, compare(name, want, got)...)
		}
	}
	if c.HTTP != "" {
		got, err := c.do(ctx, fc, http.MethodGet, c.HTTP, "/", nil)
		switch {
		case err != nil:
			diffs = append(diffs, Difference{"GET http /", "port 80 did not answer: " + err.Error()})
		case got.status != 301 && got.status != 308 || got.header.Get("Location") != "https://"+c.Name+"/":
			diffs = append(diffs, Difference{"GET http /", fmt.Sprintf("port 80 answered %d to %q, not a redirect to https://%s/", got.status, got.header.Get("Location"), c.Name)})
		}
	}
	return diffs, nil
}

// compare is the contract's lines 1 to 3 for one request: the status, the
// body and every header bweb set are the front's too, and the front added
// none but those Added lists, and no cookie.
func compare(name string, want, got *answer) []Difference {
	var out []Difference
	add := func(f string, a ...any) { out = append(out, Difference{name, fmt.Sprintf(f, a...)}) }
	if want.status != got.status {
		add("status %d, bweb %d", got.status, want.status)
		return out
	}
	if want.body != got.body {
		add("body sha256 %s, bweb %s", hex.EncodeToString(got.body[:]), hex.EncodeToString(want.body[:]))
	}
	encoded := got.header.Get("Content-Encoding") != "" || got.encoded
	var keys []string
	for k := range want.header {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if framing[strings.ToLower(k)] {
			continue
		}
		w, g := strings.Join(want.header.Values(k), ", "), strings.Join(got.header.Values(k), ", ")
		if encoded && (strings.EqualFold(k, "Accept-Ranges") || strings.EqualFold(k, "ETag") && sameEntity(w, g)) {
			continue // another representation of the same bytes (the contract's line 3)
		}
		if w != g {
			add("header %s %q, bweb %q", k, g, w)
		}
	}
	keys = keys[:0]
	for k := range got.header {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		lk := strings.ToLower(k)
		if lk == "set-cookie" {
			add("the front set a cookie")
			continue
		}
		if _, ok := want.header[k]; !ok && !Added[lk] && !framing[lk] {
			add("the front added header %s", k)
		}
	}
	return out
}
