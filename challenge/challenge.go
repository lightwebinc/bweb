// Package challenge is bweb's serving challenge (docs/spec.md section 7): a
// handful of ordinary reads of a site at a server's advertised address,
// each held to what the challenger's own store says the object is. The
// store is a bstore reader that proves every answer before it gives it
// (for a publisher, its own gateway), so what a sample is compared with is
// the site's proven content.
//
// A challenger makes one Challenge per site (New, from the site's record,
// or the struct itself), calls Prepare once, and then Run once per server,
// with the URL of that server's advertisement (siterec.Advertisement.URL).
// bweb's hosting race and any other program that audits a site's servers
// run the same code.
package challenge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/lightwebinc/bstore/storerec"

	"github.com/lightwebinc/bweb/siterec"
)

// Reference is where a challenger reads what a site's objects are: its
// own store. bweb's store (a bstore gateway, over S3 or in process) is one.
type Reference interface {
	// List answers a page of the bucket's objects in key order, after the
	// key given, and whether there are more.
	List(ctx context.Context, bucket, after string) ([]Object, bool, error)
	// Read reads one object (its headers alone with head), with the
	// request's Range and conditional headers in cond.
	Read(ctx context.Context, bucket, key string, head bool, cond http.Header) (*Answer, error)
}

// Object is one object of a listing.
type Object struct {
	Key  string
	ETag string
	Size uint64
}

// Answer is a store's answer to one read. Body is never nil; the caller
// closes it. A Body that is an io.WriterTo is written by it: the store
// fetches and checks as it writes, and an error from it before its first
// byte means the read failed with nothing sent.
type Answer struct {
	Status int
	Header http.Header // Content-Type, Content-Length, ETag, Last-Modified, Content-Range, Accept-Ranges
	Root   string      // the object's closure root, hex, when the store names it
	Body   io.ReadCloser
}

// Bounds of a challenge.
const (
	// sampleWhole is the largest object a sample reads whole; a larger one
	// is sampled by one range of sampleRange bytes at a drawn offset.
	sampleWhole = 4 << 20
	sampleRange = 1 << 20
	// maxKeys is how many of a site's keys a challenge draws from: the
	// first that many in key order.
	maxKeys = 100_000
	// sampleTimeout bounds one sample, whatever the server does, and
	// maxBudget one server's whole challenge.
	sampleTimeout = 60 * time.Second
	maxBudget     = 5 * time.Minute
)

// Challenge is one site's serving challenge, run against any number of
// servers.
type Challenge struct {
	Ref    Reference
	Bucket string // the bucket's S3 name at the store
	Host   string // the site's host name a sample asks for
	Index  string // the index document
	Error  string // the error document's key, or empty
	// Samples is how many reads a challenge makes, the directory and
	// absent-key reads among them.
	Samples int
	// FirstByte is the most a sample's first byte may take, from the
	// request to the first byte of the answer.
	FirstByte time.Duration
	// Private allows a server at a loopback, private or link-local
	// address. Off, such an address is refused before anything is sent: an
	// advertisement is anyone's, and its URL must not point a challenger
	// at its own network.
	Private bool
	// Budget is the most one server's challenge may take; zero is a bound
	// from the reads and the first-byte bound (budget).
	Budget time.Duration
	// Client is the HTTP client samples are read with; nil is NewClient
	// with Private. A client of the caller's own is used as it is: Private
	// then has no effect, and the client's own dialer, timeouts and
	// redirect policy apply.
	Client *http.Client

	keys   []Object
	client *http.Client
}

// New is the challenge of a site's record: its bucket, its first host name,
// its index and error documents. samples is how many reads it makes and
// firstByte the bound on each one's first byte (a race takes both from its
// terms, siterec.Terms CheckC and FirstByte).
func New(ref Reference, site *siterec.Site, samples int, firstByte time.Duration) (*Challenge, error) {
	if ref == nil {
		return nil, errors.New("a challenge reads the site's content from a store: no reference given")
	}
	bucket, ok := storerec.S3Name(site.Bucket)
	if !ok {
		return nil, fmt.Errorf("bucket %s has no S3 name", site.Bucket)
	}
	if len(site.Hosts) == 0 {
		return nil, errors.New("the site names no host")
	}
	return &Challenge{Ref: ref, Bucket: bucket, Host: site.Hosts[0], Index: site.Index, Error: site.Error, Samples: samples, FirstByte: firstByte}, nil
}

// Result is what one challenge found.
type Result struct {
	Samples int
	Passed  int
	// Failures says why each failed sample failed, the path first.
	Failures []string
	// Unread are keys the challenger's own store listed and could not
	// serve: no sample was made of them.
	Unread []string
}

// Pass is the verdict: every sample passed, and at least one was taken.
func (r Result) Pass() bool { return r.Samples > 0 && r.Passed == r.Samples }

// ErrNoKeys is a site whose bucket holds no object a path answers: there
// is nothing to sample.
var ErrNoKeys = errors.New("the site's bucket holds no object to sample")

// errPrivate is a server address a challenge will not dial.
var errPrivate = errors.New("the address is loopback, private or link-local (publisher.challenge_private allows it)")

// Prepare reads the site's keys from the store. It is called once, before
// any server is challenged, so every server is sampled from the same keys.
func (c *Challenge) Prepare(ctx context.Context) error {
	c.keys = nil
	after := ""
	for len(c.keys) < maxKeys {
		page, more, err := c.Ref.List(ctx, c.Bucket, after)
		if err != nil {
			return fmt.Errorf("listing the site's bucket at the store: %w", err)
		}
		for _, o := range page {
			// Only a key a site can serve at its own path is drawn: one
			// with an empty, "." or ".." segment (a directory marker
			// among them) has no path that answers it.
			if siterec.ValidKey(o.Key) {
				c.keys = append(c.keys, o)
			}
		}
		if !more || len(page) == 0 {
			break
		}
		after = page[len(page)-1].Key
	}
	if len(c.keys) == 0 {
		return ErrNoKeys
	}
	c.client = c.Client
	if c.client == nil {
		// Private is read at each dial, so it holds as set when Run is.
		c.client = newClient(func() bool { return c.Private })
	}
	return nil
}

// NewClient is the HTTP client a challenge reads with: a redirect is read
// as the answer it is, and, unless private, a loopback, private,
// link-local, shared, reserved or NAT64 address is refused before anything
// is sent.
func NewClient(private bool) *http.Client { return newClient(func() bool { return private }) }

func newClient(private func() bool) *http.Client {
	dial := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		if private() {
			return nil
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		if ip := net.ParseIP(host); ip == nil || !publicAddr(ip) {
			return errPrivate
		}
		return nil
	}}
	return &http.Client{
		Transport: &http.Transport{DialContext: dial.DialContext, MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: sampleTimeout, DisableCompression: true},
		// A redirect is not the object: it is read as the answer it is.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// notPublic are the address blocks a challenge does not dial beyond the
// ones net.IP names itself: shared address space (RFC 6598), the IETF
// protocol assignments (RFC 6890), benchmarking (RFC 2544) and the NAT64
// prefix (RFC 6052), which maps onto IPv4 addresses of any kind.
var notPublic = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{"100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15", "64:ff9b::/96"} {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic(err)
		}
		out = append(out, n)
	}
	return out
}()

// PublicAddr reports an address NewClient(false) dials: not loopback,
// private, link-local, multicast, unspecified, shared, reserved for
// protocols or benchmarking, or NAT64. A caller with a client of its own
// (a dialer pinned to one address, say) holds its addresses to the same
// rule with it.
func PublicAddr(ip net.IP) bool { return publicAddr(ip) }

// publicAddr reports an address a challenge may dial without
// challenge_private: not loopback, private, link-local, multicast,
// unspecified, or in one of the notPublic blocks.
func publicAddr(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, n := range notPublic {
		if n.Contains(ip) {
			return false
		}
	}
	return true
}

// budget is the most one server's whole challenge may take: each read its
// first-byte bound and ten seconds to arrive, and never more than
// maxBudget. Reads not made when it runs out fail.
func (c *Challenge) budget() time.Duration {
	if c.Budget > 0 {
		return c.Budget
	}
	return min(time.Duration(max(c.Samples, 1))*(c.FirstByte+10*time.Second), maxBudget)
}

// draw is a number below n from the system's random source.
func draw(n int) int {
	if n <= 1 {
		return 0
	}
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		panic(err) // the system's random source failed
	}
	return int(v.Int64())
}

// Run challenges the server at base, an advertisement's URL: the directory
// path and an absent key once each when there is room for them, and drawn
// keys for the rest. It needs Prepare. A sample the challenger itself
// could not judge (its store did not answer) is an error, not a failure:
// the server is not blamed for it.
func (c *Challenge) Run(ctx context.Context, base string) (Result, error) {
	var res Result
	if c.client == nil {
		return res, errors.New("the challenge is not prepared")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return res, fmt.Errorf("the advertised URL %q is not an http or https origin", base)
	}
	base = u.Scheme + "://" + u.Host
	outer := ctx
	ctx, cancel := context.WithTimeout(ctx, c.budget())
	defer cancel()
	// spent reports the server's time run out, and fails the reads not
	// made: a server that answers slowly enough to outlast its challenge
	// has not passed it.
	spent := func(left int) bool {
		if ctx.Err() == nil || outer.Err() != nil {
			return false
		}
		for ; left > 0; left-- {
			res.Samples++
			res.Failures = append(res.Failures, "not read: the challenge's time ran out")
		}
		return true
	}
	note := func(path string, err error) {
		res.Samples++
		if err == nil {
			res.Passed++
			return
		}
		res.Failures = append(res.Failures, path+": "+err.Error())
	}
	n := max(c.Samples, 1)
	if n >= 3 {
		// The directory path answers the index document, and an absent
		// key the error document (with none set, a plain 404).
		refErr, srvErr := c.sample(ctx, base, "/", c.Index, http.StatusOK)
		if refErr == nil {
			note("/", srvErr)
			n--
		} else if spent(n) {
			return res, nil
		} else if !errors.Is(refErr, errNoObject) {
			return res, refErr
		}
		var b [8]byte
		_, _ = rand.Read(b[:])
		absent := "/bweb-absent-" + hex.EncodeToString(b[:])
		refErr, srvErr = c.sample(ctx, base, absent, c.Error, http.StatusNotFound)
		switch {
		case refErr == nil:
			note(absent, srvErr)
			n--
		case errors.Is(refErr, errNoObject):
			// The site names an error document its bucket does not hold:
			// nothing to compare, so the sample is only the status.
			note(absent, c.status(ctx, base, absent, http.StatusNotFound))
			n--
		case spent(n):
			return res, nil
		default:
			return res, refErr
		}
	}
	// An object the challenger's own store lists and cannot serve now (its
	// providers are away) is no sample: another key is drawn in its place,
	// a bounded number of times, so one such object does not stop a race.
	// A store that serves nothing still ends the challenge unjudged, and so
	// does one whose failures used up the challenge's time. The index and
	// error documents above are not drawn around: without them the
	// directory and absent-key reads have nothing to be held to.
	redraws := 2*n + 4
	// unjudged is the challenge's time run out after the store's own
	// failures took some of it: the server is not failed for reads its
	// challenger had no time left to make.
	unjudged := func() error {
		if len(res.Unread) == 0 || ctx.Err() == nil || outer.Err() != nil {
			return nil
		}
		return fmt.Errorf("the store could not serve %d listed object(s) (the first: %s) and the challenge's time ran out", len(res.Unread), res.Unread[0])
	}
	for i := 0; i < n; i++ {
		if outer.Err() != nil {
			return res, outer.Err()
		}
		if err := unjudged(); err != nil {
			return res, err
		}
		if spent(n - i) {
			return res, nil
		}
		k := c.keys[draw(len(c.keys))]
		path := (&url.URL{Path: "/" + k.Key}).EscapedPath()
		refErr, srvErr := c.sample(ctx, base, path, k.Key, http.StatusOK)
		if refErr != nil {
			if errors.Is(refErr, errNoObject) {
				// Deleted since the listing: not the server's fault, and
				// not a sample.
				continue
			}
			res.Unread = append(res.Unread, k.Key)
			if err := unjudged(); err != nil {
				return res, err
			}
			if redraws == 0 {
				return res, fmt.Errorf("%d draws met an object the store could not serve: %w", len(res.Unread), refErr)
			}
			redraws--
			i--
			continue
		}
		note(path, srvErr)
	}
	if res.Samples == 0 {
		return res, ErrNoKeys
	}
	return res, nil
}

// errNoObject is a key the store does not hold.
var errNoObject = errors.New("the store holds no such object")

// status is a sample of the status alone.
func (c *Challenge) status(ctx context.Context, base, path string, want int) error {
	ctx, cancel := context.WithTimeout(ctx, sampleTimeout)
	defer cancel()
	res, _, err := c.get(ctx, base+path, "")
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != want {
		return fmt.Errorf("status %d, want %d", res.StatusCode, want)
	}
	return nil
}

// get asks the server for a URL with the site's host name, and answers
// how long the first byte of the answer took.
func (c *Challenge) get(ctx context.Context, target, rng string) (*http.Response, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Host = c.Host
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	var first time.Time
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{GotFirstResponseByte: func() { first = time.Now() }}))
	start := time.Now()
	res, err := c.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, 0, err
	}
	if first.IsZero() {
		first = time.Now()
	}
	return res, first.Sub(start), nil
}

// sample reads key from the store and path from the server and holds the
// server's answer to the store's: the status wanted, the same ETag (for an
// object read as itself), the same bytes, and a first byte within the
// bound. An object above sampleWhole is read as one drawn range from both.
// The first error is the challenger's own (its store): the sample was not
// taken. The second is the server's: the sample failed.
func (c *Challenge) sample(ctx context.Context, base, path, key string, want int) (refErr, srvErr error) {
	ctx, cancel := context.WithTimeout(ctx, sampleTimeout)
	defer cancel()
	if key == "" {
		return errNoObject, nil
	}
	head, err := c.Ref.Read(ctx, c.Bucket, key, true, http.Header{})
	if err != nil {
		return fmt.Errorf("the store, asked for %s: %w", key, err), nil
	}
	_ = head.Body.Close()
	if head.Status == http.StatusNotFound {
		return errNoObject, nil
	}
	if head.Status != http.StatusOK {
		return fmt.Errorf("the store answered %d for %s", head.Status, key), nil
	}
	var size uint64
	_, _ = fmt.Sscan(head.Header.Get("Content-Length"), &size)
	rng := ""
	// Only an object read as itself is sampled by range: the index and
	// error documents are small, and a 404 carries no range.
	if size > sampleWhole && want == http.StatusOK && path != "/" {
		off := uint64(draw(int(min(size-sampleRange, 1<<62)))) //nolint:gosec // an object's size
		rng = fmt.Sprintf("bytes=%d-%d", off, off+sampleRange-1)
	}
	cond := http.Header{}
	if rng != "" {
		cond.Set("Range", rng)
	}
	ref, err := c.Ref.Read(ctx, c.Bucket, key, false, cond)
	if err != nil {
		return fmt.Errorf("the store, asked for %s: %w", key, err), nil
	}
	defer func() { _ = ref.Body.Close() }()
	if ref.Status == http.StatusNotFound {
		return errNoObject, nil
	}
	if (rng == "" && ref.Status != http.StatusOK) || (rng != "" && ref.Status != http.StatusPartialContent) {
		return fmt.Errorf("the store answered %d for %s", ref.Status, key), nil
	}
	rh := sha256.New()
	n, err := io.Copy(rh, ref.Body)
	if err != nil {
		return fmt.Errorf("the store, reading %s: %w", key, err), nil
	}

	res, took, err := c.get(ctx, base+path, rng)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if rng != "" {
		want = http.StatusPartialContent
	}
	if res.StatusCode != want {
		return nil, fmt.Errorf("status %d, want %d", res.StatusCode, want)
	}
	if took > c.FirstByte {
		return nil, fmt.Errorf("the first byte took %d ms, over the bound of %d", took.Milliseconds(), c.FirstByte.Milliseconds())
	}
	// A validator is the object's own: an error document answered with
	// 404 is held to its bytes only.
	if want != http.StatusNotFound {
		if got, exp := res.Header.Get("ETag"), ref.Header.Get("ETag"); exp != "" && strings.TrimPrefix(got, "W/") != exp {
			return nil, fmt.Errorf("ETag %s, want %s", got, exp)
		}
	}
	sh := sha256.New()
	m, err := io.Copy(sh, io.LimitReader(res.Body, n+1))
	if err != nil {
		return nil, fmt.Errorf("reading the answer: %w", err)
	}
	if m != n || !strings.EqualFold(hex.EncodeToString(sh.Sum(nil)), hex.EncodeToString(rh.Sum(nil))) {
		return nil, fmt.Errorf("the bytes are not the object's (%d read, %d expected)", m, n)
	}
	return nil, nil
}
