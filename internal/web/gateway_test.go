package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lightwebinc/bcommon/homelock"
)

// writerBody is a body the store writes itself: parts, then an error.
type writerBody struct {
	parts  []string
	err    error
	closed int
}

func (b *writerBody) WriteTo(w io.Writer) (int64, error) {
	var n int64
	for _, p := range b.parts {
		k, err := io.WriteString(w, p)
		n += int64(k)
		if err != nil {
			return n, err
		}
	}
	return n, b.err
}
func (b *writerBody) Read([]byte) (int, error) {
	return 0, errors.New("read of a body that writes itself")
}
func (b *writerBody) Close() error { b.closed++; return nil }

// bodyStore answers every read of index.html with one body, and 404
// otherwise.
// It reads in a slot, as the gateway store does: the slot's wrapper is part
// of what the server is given.
type bodyStore struct {
	body *writerBody
	*limiter
}

func (s bodyStore) Read(ctx context.Context, _, key string, _ bool, _ http.Header) (*Answer, error) {
	return s.limited(ctx, func() (*Answer, error) {
		if key != "index.html" {
			return &Answer{Status: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return &Answer{Status: 200, Header: http.Header{"Content-Type": {"text/html"}, "Etag": {`"e"`}}, Body: s.body}, nil
	})
}

func bodyServer(t *testing.T, b *writerBody) *Server {
	t.Helper()
	cfg := &Config{Listen: ":0", Store: StoreConfig{Gateway: "/etc/bstore/s3d.json"}, Sites: []Site{
		{ID: "s", Hosts: []string{"one.example"}, Bucket: "b1", Public: true, Headers: []HeaderRule{{Set: map[string]string{"Cache-Control": "max-age=60"}}}}}}
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	d, err := OpenDeny("")
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(cfg, bodyStore{b, newLimiter(StoreConfig{MaxReads: 1, ReadWaitMS: 50})}, d)
	s.logf = t.Logf
	return s
}

// A body the store writes itself is sent whole, under the object's headers
// and the site's rules.
func TestWriterBodyIsSent(t *testing.T) {
	b := &writerBody{parts: []string{"he", "llo"}}
	w := get(bodyServer(t, b), "GET", "one.example", "/")
	if w.Code != 200 || w.Body.String() != "hello" {
		t.Fatalf("%d %q", w.Code, w.Body.String())
	}
	if w.Header().Get("Etag") != `"e"` || w.Header().Get("Cache-Control") != "max-age=60" {
		t.Fatalf("headers %v", w.Header())
	}
	if b.closed != 1 {
		t.Fatalf("the body was closed %d times", b.closed)
	}
}

// An empty object is a 200 with no bytes.
func TestWriterBodyEmpty(t *testing.T) {
	w := get(bodyServer(t, &writerBody{}), "GET", "one.example", "/")
	if w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Etag") != `"e"` {
		t.Fatalf("%d %q %v", w.Code, w.Body.String(), w.Header())
	}
}

// A read that fails before its first byte is answered as a failed read:
// 503 with Retry-After, and none of the object's headers.
func TestWriterBodyFailsBeforeTheFirstByte(t *testing.T) {
	for name, c := range map[string]struct {
		err   error
		retry string
	}{
		"shed":  {fmt.Errorf("%w: no provider served the bytes", ErrSlowDown), "1"},
		"other": {errors.New("refused"), "5"},
	} {
		b := &writerBody{err: c.err}
		w := get(bodyServer(t, b), "GET", "one.example", "/")
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != c.retry {
			t.Fatalf("%s: %d, Retry-After %q", name, w.Code, w.Header().Get("Retry-After"))
		}
		for _, h := range []string{"Etag", "Cache-Control"} {
			if v := w.Header().Get(h); v != "" {
				t.Errorf("%s: the failure carries %s: %s", name, h, v)
			}
		}
		if b.closed != 1 {
			t.Errorf("%s: the body was closed %d times", name, b.closed)
		}
	}
}

// A read that fails after bytes were sent keeps its status: the answer is
// cut short, not replaced.
func TestWriterBodyFailsAfterTheFirstByte(t *testing.T) {
	w := get(bodyServer(t, &writerBody{parts: []string{"par"}, err: errors.New("a blob did not come")}), "GET", "one.example", "/")
	if w.Code != 200 || w.Body.String() != "par" {
		t.Fatalf("%d %q", w.Code, w.Body.String())
	}
}

// A head never writes a body, whatever the store gave.
func TestWriterBodyHead(t *testing.T) {
	b := &writerBody{parts: []string{"hello"}}
	w := get(bodyServer(t, b), "HEAD", "one.example", "/")
	if w.Code != 200 || w.Body.Len() != 0 || b.closed != 1 {
		t.Fatalf("%d %q closed %d", w.Code, w.Body.String(), b.closed)
	}
}

func TestStoreConfigGatewayOrEndpoint(t *testing.T) {
	site := []Site{{ID: "a", Hosts: []string{"a.example"}, Bucket: "b"}}
	ok := &Config{Listen: ":1", Store: StoreConfig{Gateway: "/etc/bstore/s3d.json", GatewayS3: true}, Sites: site}
	if err := ok.check(); err != nil {
		t.Fatal(err)
	}
	if ok.Store.MaxReads != 24 {
		t.Fatalf("max_reads default %d", ok.Store.MaxReads)
	}
	for name, st := range map[string]StoreConfig{
		"both":              {Gateway: "/g.json", Endpoint: "http://x", AccessKey: "k", Secret: "s"},
		"gateway and a key": {Gateway: "/g.json", AccessKey: "k"},
		"gateway_s3 alone":  {GatewayS3: true, Endpoint: "http://x", AccessKey: "k", Secret: "s"},
		"neither":           {},
	} {
		if (&Config{Listen: ":1", Store: st, Sites: site}).check() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A body that writes itself still does once it holds a slot, and one that
// does not is not made to: the server picks its path by this.
func TestSlotKeepsABodysWriter(t *testing.T) {
	l := newLimiter(StoreConfig{MaxReads: 2})
	w, err := l.limited(context.Background(), func() (*Answer, error) { return &Answer{Status: 200, Body: &writerBody{parts: []string{"x"}}}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := w.Body.(io.WriterTo); !ok {
		t.Fatal("the slot hid the body's WriteTo")
	}
	// A LimitReader only reads (NopCloser passes a strings.Reader's WriteTo on).
	r, err := l.limited(context.Background(), func() (*Answer, error) {
		return &Answer{Status: 200, Body: io.NopCloser(io.LimitReader(strings.NewReader("x"), 1))}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Body.(io.WriterTo); ok {
		t.Fatal("a body that only reads was given a WriteTo")
	}
	_ = w.Body.Close()
	_ = r.Body.Close()
	if len(l.slots) != 0 {
		t.Fatalf("%d slot(s) still held", len(l.slots))
	}
}

// A gateway read holds a slot until its body is closed, as an S3 read does.
func TestLimiterCountsGatewayReads(t *testing.T) {
	l := newLimiter(StoreConfig{MaxReads: 1, ReadWaitMS: 20})
	a, err := l.limited(context.Background(), func() (*Answer, error) {
		return &Answer{Status: 200, Body: io.NopCloser(strings.NewReader("x"))}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.limited(context.Background(), func() (*Answer, error) { t.Fatal("read with no slot"); return nil, nil }); !errors.Is(err, ErrBusy) {
		t.Fatalf("second read: %v, want busy", err)
	}
	_ = a.Body.Close()
	b, err := l.limited(context.Background(), func() (*Answer, error) {
		return &Answer{Status: 200, Body: io.NopCloser(strings.NewReader("x"))}, nil
	})
	if err != nil {
		t.Fatalf("after the slot came back: %v", err)
	}
	_ = b.Body.Close()
}

// gatewayConfig writes a gateway configuration with one writing identity,
// gw, whose home is not made: a gateway opened on it takes the home's
// lease, then fails on the wallet that is not there.
func gatewayConfig(t *testing.T) (cfg, home string) {
	t.Helper()
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	home = filepath.Join(data, "identities", "gw")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg = filepath.Join(dir, "gateway.json")
	const unused = "http://127.0.0.1:1"
	b, err := json.Marshal(map[string]any{
		"data": data, "node": unused, "settle": "rpc:" + unused + "/rpc", "headers": unused,
		"hosts": []string{unused}, "providers": []string{unused}, "identities": []string{"gw"}, "listen": "127.0.0.1:0",
		"buckets": []map[string]string{{"bucket": "site_abcdefghij",
			"owner": "02c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee5", "id": strings.Repeat("ab", 32)}},
		"access_keys": []map[string]string{{"id": "TESTACCESSKEY", "secret": "test-secret-not-secret", "identity": "gw"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg, home
}

// The gateway in this process leases its identities' homes under
// store.host_id, as `bstore s3d run` does under BSTORE_HOST_ID: a home
// leased to that id opens, one leased to another is refused until
// -take-lease.
func TestGatewayStoreLeaseHostID(t *testing.T) {
	cfg, home := gatewayConfig(t)
	unlock, err := homelock.Lock(context.Background(), home, homelock.Options{HostID: "gateway-1"})
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	open := func(c StoreConfig) error {
		c.Gateway = cfg
		g, err := NewGatewayStore(context.Background(), c, t.Logf)
		if err == nil {
			_ = g.Close()
			t.Fatal("a gateway with no wallet opened")
		}
		return err
	}
	if err := open(StoreConfig{HostID: "gateway-2"}); !errors.Is(err, homelock.ErrLeased) {
		t.Fatalf("another host id: %v, want the lease's refusal", err)
	}
	if err := open(StoreConfig{}); !errors.Is(err, homelock.ErrLeased) {
		t.Fatalf("no host id: %v, want the lease's refusal", err)
	}
	if err := open(StoreConfig{HostID: "gateway-1"}); errors.Is(err, homelock.ErrLeased) {
		t.Fatalf("the lease's own host id was refused: %v", err)
	}
	if err := open(StoreConfig{HostID: "gateway-2", TakeLease: true}); errors.Is(err, homelock.ErrLeased) {
		t.Fatalf("-take-lease was refused: %v", err)
	}
	if err := open(StoreConfig{HostID: "gateway-1"}); !errors.Is(err, homelock.ErrLeased) {
		t.Fatalf("after the lease moved: %v, want the lease's refusal", err)
	}
}

// store.host_id needs store.gateway, and with none given the gateway's
// leases take host.host_id.
func TestStoreHostID(t *testing.T) {
	site := []Site{{ID: "a", Hosts: []string{"a.example"}, Bucket: "b"}}
	c := &Config{Listen: ":1", Store: StoreConfig{Gateway: "/g.json"}, Sites: site}
	c.Host.Data, c.Host.HostID, c.Host.Network = "/var/lib/bweb", "node-1", "test"
	if err := c.check(); err != nil || c.Store.HostID != "node-1" {
		t.Fatalf("host.host_id fallback: %q %v", c.Store.HostID, err)
	}
	c = &Config{Listen: ":1", Store: StoreConfig{Gateway: "/g.json", HostID: "gw-1"}, Sites: site}
	c.Host.Data, c.Host.HostID, c.Host.Network = "/var/lib/bweb", "node-1", "test"
	if err := c.check(); err != nil || c.Store.HostID != "gw-1" {
		t.Fatalf("store.host_id: %q %v", c.Store.HostID, err)
	}
	c = &Config{Listen: ":1", Store: StoreConfig{Endpoint: "http://x", AccessKey: "k", Secret: "s", HostID: "gw-1"}, Sites: site}
	if c.check() == nil {
		t.Fatal("store.host_id without store.gateway was accepted")
	}
	o := gatewayOptions(StoreConfig{HostID: "gw-1", TakeLease: true, GatewayS3: true}, nil)
	if o.HostID != "gw-1" || !o.TakeLease || !o.S3 {
		t.Fatalf("options %+v", o)
	}
}
