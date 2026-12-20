package check

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lightwebinc/bweb/internal/web"
	"github.com/lightwebinc/bweb/siterec"
)

// MaxPins is the most pins one question names: a host record lists at most
// four TLS keys (bdns host record key 10).
const MaxPins = 4

// MaxObservePaths is the most paths one /v1/observe names.
const MaxObservePaths = 16

// tlsWithin bounds one TLS handshake of a pin check.
const tlsWithin = 10 * time.Second

// pinQuestion is the TLS part of a /v1/check question (bdns docs/render.md
// section 5.4): the name asked for, the port of the TLS server and the
// hashes of the keys it may present.
type pinQuestion struct {
	name    string
	tlsPort int
	pins    []string
}

func parsePins(q url.Values) (*pinQuestion, error) {
	p := &pinQuestion{name: strings.ToLower(strings.TrimSuffix(q.Get("name"), ".")), tlsPort: 443}
	if p.name != "" && !siterec.ValidHost(p.name) {
		return nil, badRequest("name is a lower-case DNS host name")
	}
	if v := q.Get("tls_port"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 65535 {
			return nil, badRequest("tls_port is a port, 1 to 65535")
		}
		p.tlsPort = n
	}
	seen := map[string]bool{}
	for _, h := range q["pin"] {
		if len(h) != 64 || strings.ToLower(h) != h {
			return nil, badRequest("a pin is 64 lower-case hex digits, the SHA-256 of a SubjectPublicKeyInfo")
		}
		if _, err := hex.DecodeString(h); err != nil {
			return nil, badRequest("a pin is 64 lower-case hex digits, the SHA-256 of a SubjectPublicKeyInfo")
		}
		if !seen[h] {
			seen[h] = true
			p.pins = append(p.pins, h)
		}
	}
	if len(p.pins) > MaxPins {
		return nil, badRequest(fmt.Sprintf("at most %d pins", MaxPins))
	}
	return p, nil
}

// hostFor is the name the challenge asks for: the question's, which the
// site's record must answer to, or the record's first host name. A
// version 2 record names its hosts by hash only, so its question names one.
func (p *pinQuestion) hostFor(rec *siterec.Site) (string, error) {
	if p.name != "" {
		if !rec.Answers(p.name) {
			return "", badRequest("the site's record does not answer to " + p.name)
		}
		return p.name, nil
	}
	if len(rec.Hosts) == 0 {
		return "", badRequest("the site's record names its hosts by hash: name is required")
	}
	return rec.Hosts[0], nil
}

// key is the part of a verdict's cache key the TLS question adds.
func (p *pinQuestion) key() string {
	if len(p.pins) == 0 {
		return ""
	}
	return strconv.Itoa(p.tlsPort) + " " + strings.Join(p.pins, ",")
}

// SPKIHash is the SHA-256 of a certificate's SubjectPublicKeyInfo, hex: what
// a host record's key 10 lists and a TLSA 3 1 1 record holds.
func SPKIHash(rawSPKI []byte) string {
	sum := sha256.Sum256(rawSPKI)
	return hex.EncodeToString(sum[:])
}

// presented dials addr with SNI name and returns the hash of the leaf
// certificate's key. No chain is verified: the pin is the check.
func presented(ctx context.Context, addr, name string) (string, error) {
	d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: tlsWithin}, Config: &tls.Config{ServerName: name, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}} //nolint:gosec // DANE-EE: the key's hash is compared with the pins, no authority is trusted
	ctx, cancel := context.WithTimeout(ctx, tlsWithin)
	defer cancel()
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	certs := conn.(*tls.Conn).ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return "", errors.New("no certificate")
	}
	return SPKIHash(certs[0].RawSubjectPublicKeyInfo), nil
}

// pinCheck adds the TLS key's verdict to srv: a completed handshake with a
// key not among the pins fails it. No handshake (refused, reset, timeout,
// an alert, no certificate for the name) leaves the challenge's verdict as
// it is, with tls "", only while the server (site, address, tls_port and
// pins) has not shown a listed key: a new member holds no certificate for
// a front-door name until it is answered (bdns docs/render.md section
// 5.4). Once it has, within pinnedFor, no handshake fails it. The dial
// runs in a challenge slot.
func (c *Checker) pinCheck(ctx context.Context, srv Server, ip net.IP, name string, q *pinQuestion, site string) Server {
	got := ""
	srv.TLS = &got
	if srv.Unjudged || !c.allowed(ip) {
		return srv
	}
	if !c.takeSlot(ctx) {
		return unjudgedEntry(c, srv, "no challenge slot came free in time for the TLS key (check.max_checks)")
	}
	h, err := presented(ctx, net.JoinHostPort(ip.String(), strconv.Itoa(q.tlsPort)), name)
	<-c.slots
	mem := site + " " + ip.String() + " " + q.key()
	if err != nil {
		why := "tls key: no handshake at port " + strconv.Itoa(q.tlsPort) + ": " + err.Error()
		if c.wasPinned(mem) {
			srv.Pass, srv.Reason = false, why+" (a listed key was shown before)"
			return srv
		}
		if srv.Reason == "" {
			srv.Reason = why
		}
		return srv
	}
	got = h
	for _, p := range q.pins {
		if subtle.ConstantTimeCompare([]byte(p), []byte(h)) == 1 {
			c.markPinned(mem)
			return srv
		}
	}
	srv.Pass, srv.Reason = false, "tls key "+h+" is not among the pins"
	return srv
}

// wasPinned reports a server that showed a listed key within pinnedFor.
func (c *Checker) wasPinned(k string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	at, ok := c.pinned[k]
	return ok && c.Now().Sub(at) < pinnedFor
}

// markPinned remembers a server that showed a listed key: with maxPinned
// kept, the expired go first, then one at random.
func (c *Checker) markPinned(k string) {
	now := c.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.pinned[k]; !ok && len(c.pinned) >= maxPinned {
		for x, at := range c.pinned {
			if now.Sub(at) >= pinnedFor {
				delete(c.pinned, x)
			}
		}
		for x := range c.pinned {
			if len(c.pinned) < maxPinned {
				break
			}
			delete(c.pinned, x)
		}
	}
	c.pinned[k] = now
}

// ObservedURL is one path of an /v1/observe answer.
type ObservedURL struct {
	Path     string            `json:"path"`
	Status   int               `json:"status"`
	ETag     string            `json:"etag"`
	Headers  map[string]string `json:"headers"`
	Location string            `json:"location"`
}

// ObserveAnswer is the body of a 200 to /v1/observe.
type ObserveAnswer struct {
	Site     string        `json:"site"`
	Name     string        `json:"name"`
	State    string        `json:"state"`
	URLs     []ObservedURL `json:"urls"`
	Manifest string        `json:"manifest"`
}

// ManifestPath is the domain's manifest (BRC-68, BRC-169, BRC-180).
const ManifestPath = "/manifest.json"

// serveObserve is GET /v1/observe: what a reader should observe for the
// site at the name, computed from the record the checker reads and the
// store, never by fetching a server.
func (c *Checker) serveObserve(w http.ResponseWriter, r *http.Request) {
	code, body := c.answerWith(r, func(ctx context.Context, req *request) (any, error) { return c.observe(ctx, req) })
	c.Metrics.request("observe", code)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if code == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="bweb check"`)
	}
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func (c *Checker) observe(ctx context.Context, req *request) (*ObserveAnswer, error) {
	name := strings.ToLower(strings.TrimSuffix(req.q.Get("name"), "."))
	if !siterec.ValidHost(name) {
		return nil, badRequest("name is a lower-case DNS host name")
	}
	paths := req.q["path"]
	if len(paths) == 0 {
		paths = []string{"/", ManifestPath}
	}
	if len(paths) > MaxObservePaths {
		return nil, badRequest(fmt.Sprintf("at most %d paths", MaxObservePaths))
	}
	for _, p := range paths {
		if !strings.HasPrefix(p, "/") || len(p) > 1024 || strings.ContainsAny(p, "?#") || !printable(p) {
			return nil, badRequest("a path starts with / and is printable ASCII with no space, query or fragment")
		}
		if _, err := url.ParseRequestURI(p); err != nil {
			return nil, badRequest("a path is a request URI: " + err.Error())
		}
	}
	p, err := c.prepare(ctx, req)
	if err != nil {
		return nil, err
	}
	if !p.site.Answers(name) {
		return nil, badRequest("the site's record does not answer to " + name)
	}
	obs, err := web.Observe(ctx, p.ref.Reference, p.site, name, paths)
	if errors.Is(err, web.ErrObservePath) {
		return nil, badRequest(err.Error())
	}
	if err != nil {
		return nil, unjudged("%v", err)
	}
	ans := &ObserveAnswer{Site: req.hex, Name: name, State: p.state, URLs: make([]ObservedURL, len(obs))}
	for i, o := range obs {
		ans.URLs[i] = ObservedURL{Path: o.Path, Status: o.Status, ETag: o.ETag, Headers: o.Headers, Location: o.Location}
		if o.Path == ManifestPath && o.Status == http.StatusOK {
			ans.Manifest = base64.StdEncoding.EncodeToString(o.Body())
		}
	}
	return ans, nil
}

// printable is printable ASCII with no space.
func printable(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] >= 0x7f {
			return false
		}
	}
	return true
}
