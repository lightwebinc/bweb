package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/lightwebinc/bweb/challenge"
)

// Store is where the server reads objects: a bstore gateway, which proves
// every answer before it gives it. The S3 store reads through a gateway
// beside the server; the gateway store runs the gateway in the server's
// own process.
type Store interface {
	// Read asks for an object. head asks for no body. cond carries the
	// request's Range and conditional headers. The answer's Status is 200,
	// 206, 304, 404, 412 or 416; anything else is an error.
	Read(ctx context.Context, bucket, key string, head bool, cond http.Header) (*Answer, error)
}

// Answer is a store's answer to one read. Body is never nil; the caller
// closes it. A Body that is an io.WriterTo is written by it: the store
// fetches and checks as it writes, and an error from it before its first
// byte means the read failed with nothing sent.
// It is the challenge package's type, so a Store is a challenge Reference.
type Answer = challenge.Answer

// condHeaders are the request headers a store is given.
var condHeaders = []string{"Range", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since"}

// passHeaders are the answer headers a reader is given.
var passHeaders = []string{"Content-Type", "Content-Length", "Etag", "Last-Modified", "Content-Range", "Accept-Ranges"}

// S3Store reads from an S3 endpoint, path style, Signature Version 4.
type S3Store struct {
	endpoint  *url.URL
	region    string
	accessKey string
	secret    string
	client    *http.Client
	now       func() time.Time
	*limiter
}

// limiter bounds a store's reads in flight and counts them: a read holds a
// slot from its request until its answer's body is closed, and one that
// finds every slot taken waits for one, a bounded time.
type limiter struct {
	slots   chan struct{}
	wait    time.Duration
	metrics *Metrics
}

func newLimiter(c StoreConfig) *limiter {
	if c.MaxReads <= 0 {
		c.MaxReads = 24
	}
	if c.ReadWaitMS <= 0 {
		c.ReadWaitMS = 2000
	}
	return &limiter{slots: make(chan struct{}, c.MaxReads), wait: time.Duration(c.ReadWaitMS) * time.Millisecond}
}

// Instrument has the store count its reads in m.
func (s *limiter) Instrument(m *Metrics) {
	if m == nil {
		return
	}
	s.metrics = m
	m.slotsBound.Set(float64(cap(s.slots)))
	m.storeInFlight = func() float64 { return float64(len(s.slots)) }
}

// ErrSlowDown is a read the store refused because it is shedding load.
var ErrSlowDown = errors.New("store: the store refused the read (503)")

// slowDownBound is the message of an S3 error body, or what there is of it.
func slowDownBound(body []byte) string {
	s := string(body)
	if i, j := strings.Index(s, "<Message>"), strings.Index(s, "</Message>"); i >= 0 && j > i {
		return s[i+len("<Message>") : j]
	}
	return strings.TrimSpace(s)
}

// ErrBusy is a read refused because every slot to the store stayed taken
// for the whole wait.
var ErrBusy = errors.New("store: too many reads in flight")

// NewS3Store is a store over the endpoint c names.
func NewS3Store(c StoreConfig) (*S3Store, error) {
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("store endpoint %q is not an http or https URL", c.Endpoint)
	}
	return &S3Store{endpoint: u, region: c.Region, accessKey: c.AccessKey, secret: c.Secret,
		// A store that accepts a request and never answers it must not hold
		// a reader forever.
		client: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64, IdleConnTimeout: 90 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		now: time.Now, limiter: newLimiter(c)}, nil
}

// slotBody gives its slot back when the answer's body is closed.
type slotBody struct {
	io.ReadCloser
	release func()
}

func (b *slotBody) Close() error {
	err := b.ReadCloser.Close()
	b.release()
	return err
}

// slotWriterBody is a slotBody over a body that writes itself: the wrapper
// must not hide that, or the server would read it through a pipe and send
// its status before the store had a first byte.
type slotWriterBody struct {
	slotBody
	io.WriterTo
}

func (s *S3Store) Read(ctx context.Context, bucket, key string, head bool, cond http.Header) (*Answer, error) {
	return s.limited(ctx, func() (*Answer, error) { return s.read(ctx, bucket, key, head, cond) })
}

// limited runs one read in a slot.
func (s *limiter) limited(ctx context.Context, read func() (*Answer, error)) (*Answer, error) {
	// A slot is held from the request until the answer's body is closed.
	asked := time.Now()
	t := time.NewTimer(s.wait)
	select {
	case s.slots <- struct{}{}:
		t.Stop()
	case <-t.C:
		s.metrics.storeRead("busy", time.Since(asked), 0)
		return nil, ErrBusy
	case <-ctx.Done():
		t.Stop()
		s.metrics.storeRead("canceled", time.Since(asked), 0)
		return nil, ctx.Err()
	}
	got := time.Now()
	var once sync.Once
	release := func() { once.Do(func() { <-s.slots }) }
	a, err := read()
	if err != nil {
		release()
		result := "error"
		switch {
		case errors.Is(err, ErrSlowDown):
			result = "slow_down"
		case ctx.Err() != nil:
			result = "canceled"
		}
		s.metrics.storeRead(result, got.Sub(asked), time.Since(got))
		return nil, err
	}
	result := "ok"
	if a.Status == http.StatusNotFound {
		result = "not_found"
	}
	s.metrics.storeRead(result, got.Sub(asked), time.Since(got))
	if wt, ok := a.Body.(io.WriterTo); ok {
		a.Body = &slotWriterBody{slotBody{a.Body, release}, wt}
	} else {
		a.Body = &slotBody{a.Body, release}
	}
	return a, nil
}

func (s *S3Store) read(ctx context.Context, bucket, key string, head bool, cond http.Header) (*Answer, error) {
	method := http.MethodGet
	if head {
		method = http.MethodHead
	}
	path := "/" + uriEncode(bucket) + "/" + uriEncode(key)
	// RawPath makes the path go out exactly as it is signed.
	u := &url.URL{Scheme: s.endpoint.Scheme, Host: s.endpoint.Host, Path: "/" + bucket + "/" + key, RawPath: path}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, err
	}
	if req.URL.EscapedPath() != path {
		return nil, fmt.Errorf("store: key %q cannot be sent as it is signed", key)
	}
	for _, h := range condHeaders {
		if v := cond.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	s.sign(req, path)
	res, err := s.client.Do(req)
	if err != nil && ctx.Err() == nil && !isTimeout(err) {
		// A connection the store closed while it sat idle fails the first
		// request sent on it. A read changes nothing, so it is sent once
		// more, signed again.
		s.sign(req, path)
		res, err = s.client.Do(req)
	}
	if err != nil {
		return nil, err
	}
	switch res.StatusCode {
	case http.StatusOK, http.StatusPartialContent, http.StatusNotModified, http.StatusNotFound,
		http.StatusPreconditionFailed, http.StatusRequestedRangeNotSatisfiable:
	case http.StatusServiceUnavailable:
		// The store is shedding load (a gateway's SlowDown names the bound
		// that refused in its body).
		body, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		_ = res.Body.Close()
		return nil, fmt.Errorf("%w: %s", ErrSlowDown, slowDownBound(body))
	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		_ = res.Body.Close()
		return nil, fmt.Errorf("store: %s %s: %s", method, path, res.Status)
	}
	a := &Answer{Status: res.StatusCode, Header: http.Header{}, Root: res.Header.Get("X-Amz-Meta-Bstore-Root"), Body: res.Body}
	for _, h := range passHeaders {
		if v := res.Header.Get(h); v != "" {
			a.Header.Set(h, v)
		}
	}
	return a, nil
}

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// Object is one object of a listing: the challenge package's type.
type Object = challenge.Object

// Lister lists a bucket's objects in key order, a page at a time after a
// key: the S3 face and the in-process gateway both do.
type Lister interface {
	List(ctx context.Context, bucket, after string) ([]Object, bool, error)
}

// maxSizePages bounds the pages BucketBytes reads: a million objects.
const maxSizePages = 1000

// BucketBytes is the bytes a bucket's objects hold, as l lists them.
func BucketBytes(ctx context.Context, l Lister, bucket string) (uint64, error) {
	var n uint64
	after := ""
	for i := 0; i < maxSizePages; i++ {
		objs, more, err := l.List(ctx, bucket, after)
		if err != nil {
			return 0, err
		}
		for _, o := range objs {
			n += o.Size
		}
		if more && len(objs) == 0 {
			return 0, fmt.Errorf("bucket %s: an empty page says more follow", bucket)
		}
		if !more {
			return n, nil
		}
		after = objs[len(objs)-1].Key
	}
	return 0, fmt.Errorf("bucket %s lists more than %d pages", bucket, maxSizePages)
}

// listXML is the part of a ListObjectsV2 answer List reads.
type listXML struct {
	IsTruncated bool `xml:"IsTruncated"`
	Contents    []struct {
		Key  string `xml:"Key"`
		ETag string `xml:"ETag"`
		Size uint64 `xml:"Size"`
	} `xml:"Contents"`
}

// maxListing bounds one page of a listing as it is read.
const maxListing = 4 << 20

// List is one page of a bucket's objects whose keys come after the key
// given, in key order (ListObjectsV2), and whether there are more. It
// takes no read slot: a listing is a publisher's, not a reader's.
func (s *S3Store) List(ctx context.Context, bucket, after string) ([]Object, bool, error) {
	path := "/" + uriEncode(bucket)
	query := "list-type=2"
	if after != "" {
		query += "&start-after=" + queryEncode(after)
	}
	u := &url.URL{Scheme: s.endpoint.Scheme, Host: s.endpoint.Host, Path: "/" + bucket, RawPath: path, RawQuery: query}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, false, err
	}
	s.signQuery(req, path, query)
	res, err := s.client.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxListing+1))
	if err != nil {
		return nil, false, err
	}
	if res.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("store: listing %s: %s: %s", bucket, res.Status, slowDownBound(body[:min(len(body), 2048)]))
	}
	if len(body) > maxListing {
		return nil, false, fmt.Errorf("store: listing %s: a page of more than %d bytes", bucket, maxListing)
	}
	var page listXML
	if err := xml.Unmarshal(body, &page); err != nil {
		return nil, false, fmt.Errorf("store: listing %s: %w", bucket, err)
	}
	out := make([]Object, 0, len(page.Contents))
	for _, c := range page.Contents {
		out = append(out, Object{Key: c.Key, ETag: c.ETag, Size: c.Size})
	}
	return out, page.IsTruncated, nil
}

// queryEncode is Signature Version 4's encoding of a query value: every
// byte but the unreserved ones.
func queryEncode(s string) string { return strings.ReplaceAll(uriEncode(s), "/", "%2F") }

// sign adds Signature Version 4 headers for a request with no body and no
// query, signing host, x-amz-content-sha256 and x-amz-date.
func (s *S3Store) sign(req *http.Request, path string) { s.signQuery(req, path, "") }

// signQuery is sign for a request whose query is given as it is sent: its
// parameters in name order, each value encoded by queryEncode.
func (s *S3Store) signQuery(req *http.Request, path, query string) {
	t := s.now().UTC()
	date, day := t.Format("20060102T150405Z"), t.Format("20060102")
	req.Header.Set("X-Amz-Date", date)
	req.Header.Set("X-Amz-Content-Sha256", emptySHA256)
	const signed = "host;x-amz-content-sha256;x-amz-date"
	canonical := strings.Join([]string{req.Method, path, query,
		"host:" + s.endpoint.Host, "x-amz-content-sha256:" + emptySHA256, "x-amz-date:" + date, "",
		signed, emptySHA256}, "\n")
	scope := day + "/" + s.region + "/s3/aws4_request"
	sum := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + date + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	k := hmacSHA256([]byte("AWS4"+s.secret), day)
	k = hmacSHA256(k, s.region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.accessKey+"/"+scope+
		", SignedHeaders="+signed+", Signature="+hex.EncodeToString(hmacSHA256(k, toSign)))
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// uriEncode is Signature Version 4's encoding of a path: every byte but
// the unreserved ones and the slash.
func uriEncode(s string) string {
	const hexd = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~', c == '/':
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexd[c>>4])
			b.WriteByte(hexd[c&15])
		}
	}
	return b.String()
}
