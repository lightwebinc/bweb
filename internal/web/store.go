package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Store is where the server reads objects. The S3 store reads through the
// node's bstore gateway, which proves every answer before it gives it; a
// reader linked in process is the store to come.
type Store interface {
	// Read asks for an object. head asks for no body. cond carries the
	// request's Range and conditional headers. The answer's Status is 200,
	// 206, 304, 404, 412 or 416; anything else is an error.
	Read(ctx context.Context, bucket, key string, head bool, cond http.Header) (*Answer, error)
}

// Answer is a store's answer to one read. Body is never nil; the caller
// closes it.
type Answer struct {
	Status int
	Header http.Header // Content-Type, Content-Length, ETag, Last-Modified, Content-Range, Accept-Ranges
	Root   string      // the object's closure root, hex, when the store names it
	Body   io.ReadCloser
}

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
}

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
		now: time.Now}, nil
}

func (s *S3Store) Read(ctx context.Context, bucket, key string, head bool, cond http.Header) (*Answer, error) {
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
	if err != nil {
		return nil, err
	}
	switch res.StatusCode {
	case http.StatusOK, http.StatusPartialContent, http.StatusNotModified, http.StatusNotFound,
		http.StatusPreconditionFailed, http.StatusRequestedRangeNotSatisfiable:
	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		res.Body.Close()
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

// sign adds Signature Version 4 headers for a request with no body and no
// query, signing host, x-amz-content-sha256 and x-amz-date.
func (s *S3Store) sign(req *http.Request, path string) {
	t := s.now().UTC()
	date, day := t.Format("20060102T150405Z"), t.Format("20060102")
	req.Header.Set("X-Amz-Date", date)
	req.Header.Set("X-Amz-Content-Sha256", emptySHA256)
	const signed = "host;x-amz-content-sha256;x-amz-date"
	canonical := strings.Join([]string{req.Method, path, "",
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
