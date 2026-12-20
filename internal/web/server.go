package web

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lightwebinc/bweb/siterec"
)

// HealthPath answers 200 on any host name.
const HealthPath = "/.well-known/bweb/health"

// GatePath is the fixed front's question before it asks for a certificate
// for a name (Caddy's on_demand_tls ask): GET GatePath?domain=<name>.
const GatePath = "/.well-known/bweb/gate"

// SettlePath takes a publisher's remittance for a race's settlement
// (POST, docs/spec.md section 7), on any host name, when the node
// advertises.
const SettlePath = "/.well-known/bweb/settle"

// TermsPath answers the node's own hosting terms (GET), on any host name,
// when the node advertises.
const TermsPath = "/.well-known/bweb/terms"

// maxPath bounds a request path: an S3 key is at most 1,024 bytes.
const maxPath = 1100

// writeIdle is how long one write of an answer may wait on its reader.
const writeIdle = 30 * time.Second

// Server answers readers.
type Server struct {
	sites atomic.Pointer[siteTable]
	store Store
	deny  *Deny
	// denyGen is the load of the deny list whose problems were logged.
	denyGen atomic.Uint64
	logf    func(string, ...any)
	// Policy is the operator's policy URL, named in every refusal
	// (Link rel="blocked-by", RFC 7725).
	Policy string
	// Operator, when set, answers the operator and report routes.
	Operator *Operator
	// Host, when set, answers the host's own routes (SettlePath,
	// TermsPath): the node advertises, and is paid by races.
	Host     http.Handler
	failures oncePerSecond
	gates    gateThrottle
	// Metrics, when set, counts every answer.
	Metrics *Metrics
}

// gateThrottle bounds the gate's yes answers: each is a certificate the
// front may try to obtain, and a site's names are its own claim (a watched
// record's names are not proven to be the owner's). At most gatePerName
// yes answers a name and gatePerSite a site in each gateWindow; past them
// the gate answers 429 until the window turns. At most gateKeys names and
// sites are counted in a window; past that a new one is refused too.
type gateThrottle struct {
	mu    sync.Mutex
	start time.Time
	n     map[string]int
}

const (
	gateWindow  = time.Hour
	gatePerName = 4
	gatePerSite = 40
	gateKeys    = 1 << 14
)

// allow counts a yes answer for name of site, or reports that it is over.
func (g *gateThrottle) allow(now time.Time, name, site string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.n == nil || now.Sub(g.start) >= gateWindow {
		g.start, g.n = now, map[string]int{}
	}
	kn, ks := "n:"+name, "s:"+site
	if g.n[kn] >= gatePerName || g.n[ks] >= gatePerSite {
		return false
	}
	if len(g.n)+2 > gateKeys && (g.n[kn] == 0 || g.n[ks] == 0) {
		return false
	}
	g.n[kn]++
	g.n[ks]++
	return true
}

// oncePerSecond counts events and lets one a second be reported.
type oncePerSecond struct {
	mu   sync.Mutex
	last time.Time
	n    int
}

// allow counts an event and returns how many were counted since the last
// one reported, or 0 when this one is not to be reported.
func (o *oncePerSecond) allow(now time.Time) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.n++
	if now.Sub(o.last) < time.Second {
		return 0
	}
	n := o.n
	o.last, o.n = now, 0
	return n
}

// refreshDeny reads the deny list again when it changed, and logs once a
// load the lines of it that are not entries: a mistyped refusal refuses
// nothing, and the operator is told.
func (s *Server) refreshDeny() {
	s.deny.Refresh()
	g := s.deny.Generation()
	if s.denyGen.Swap(g) == g {
		return
	}
	for _, p := range s.deny.Report() {
		s.logf("bweb: deny list: %s", p)
	}
}

// NewServer is a server for the sites of c, reading from store.
func NewServer(c *Config, store Store, deny *Deny) *Server {
	s := &Server{store: store, deny: deny, logf: log.Printf}
	s.refreshDeny()
	var static []*Site
	for i := range c.Sites {
		if c.Sites[i].Bucket != "" {
			static = append(static, &c.Sites[i])
		}
	}
	s.SetSites(static)
	return s
}

// siteTable is the sites served, by name. A name the configuration binds
// (bound) wins. Otherwise a name is a record's claim: one version 1 record
// that lists it (claimed), or a version 2 record whose name hashes hold its
// hash (hashed, matched at the request, since a hash cannot be listed by
// name). A name two records claim is served by neither.
//
// Each version 2 record salts its hashes with its own site id, so a name
// is matched by one hash a record. The table keeps what each name it has
// been asked for resolved to, built anew with each table at every reload:
// a name asked again, known or unknown, costs one lookup and no hash. A
// name a site answers is kept in index (at most maxIndexed); a name no
// site answers in unknown, at most maxUnknown, one evicted for each new
// one past that, so random Host headers neither grow it without bound
// nor crowd out the names sites answer.
type siteTable struct {
	bound   map[string]*Site
	claimed map[string]*Site
	hashed  []*Site

	mu      sync.Mutex
	index   map[string]*Site // names a site answers
	unknown map[string]bool  // names no site answers
}

// maxIndexed bounds a table's index of names sites answer: past it, a new
// one is matched by hashing, and not kept. maxUnknown bounds the names no
// site answers: past it, one is evicted (map order, which Go randomizes)
// for each new one.
const (
	maxIndexed = 1 << 14
	maxUnknown = 4096
)

// site is the site that answers name (as hostOf gives it), or nil.
func (t *siteTable) site(name string) *Site {
	if t == nil || name == "" {
		return nil
	}
	if s := t.bound[name]; s != nil {
		return s
	}
	if len(t.hashed) == 0 {
		return t.claimed[name]
	}
	t.mu.Lock()
	s, known := t.index[name]
	none := t.unknown[name]
	t.mu.Unlock()
	if known || none {
		return s
	}
	s = t.match(name)
	t.mu.Lock()
	switch {
	case s != nil && len(t.index) < maxIndexed:
		t.index[name] = s
	case s == nil:
		if len(t.unknown) >= maxUnknown {
			for k := range t.unknown {
				delete(t.unknown, k)
				break
			}
		}
		t.unknown[name] = true
	}
	t.mu.Unlock()
	return s
}

// match is site's answer for a name the configuration does not bind.
func (t *siteTable) match(name string) *Site {
	found := t.claimed[name]
	for _, s := range t.hashed {
		if s.Record.Answers(name) {
			if found != nil {
				return nil
			}
			found = s
		}
	}
	return found
}

// SetSites replaces the sites served. A name two sites carry goes to the
// first. Requests in flight finish on the site they started with.
func (s *Server) SetSites(sites []*Site) {
	t := &siteTable{bound: map[string]*Site{}, claimed: map[string]*Site{}, index: map[string]*Site{}, unknown: map[string]bool{}}
	for _, site := range sites {
		m := t.bound
		if site.Claimed {
			m = t.claimed
			if site.Record != nil && site.Record.Version == 2 {
				t.hashed = append(t.hashed, site)
				continue
			}
		}
		for _, h := range site.Hosts {
			if _, taken := m[h]; !taken {
				m[h] = site
			}
		}
	}
	s.sites.Store(t)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.Metrics == nil || r.URL.Path == HealthPath {
		s.serve(w, r)
		return
	}
	start := time.Now()
	c := &counted{ResponseWriter: w}
	site := "none"
	s.Metrics.flight(1)
	// Deferred: a handler that panics is recovered by net/http, and must
	// not leave a request in flight for good.
	defer func() {
		s.Metrics.flight(-1)
		end := time.Now()
		if c.code == 0 {
			// Nothing was written: the reader left before the answer
			// (nginx's 499), or the handler wrote an empty 200.
			c.code, c.first = http.StatusOK, end
			if r.Context().Err() != nil {
				c.code = StatusClientClosed
			}
		}
		s.Metrics.request(site, c.code, c.bytes, c.first.Sub(start), end.Sub(start))
	}()
	site = s.serve(c, r)
}

// StatusClientClosed is the status a request is counted under when its
// reader left before any answer was written. It is never sent.
const StatusClientClosed = 499

// serve answers a request and returns the id of the site it was for, or
// "none".
func (s *Server) serve(w http.ResponseWriter, r *http.Request) string {
	if r.URL.Path == HealthPath {
		// Liveness, on any host name: what a front server or a DNS health
		// check asks. It says the server answers, not that a site is whole.
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, "ok\n")
		return "none"
	}
	if r.URL.Path == GatePath {
		s.gate(w, r)
		return "none"
	}
	if s.Operator != nil && s.Operator.route(w, r) {
		return "none"
	}
	if s.Host != nil && (r.URL.Path == SettlePath || r.URL.Path == TermsPath) {
		s.Host.ServeHTTP(w, r)
		return "none"
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return "none"
	}
	site := s.sites.Load().site(hostOf(r.Host))
	if site == nil || !site.Public {
		http.Error(w, "no such site", http.StatusNotFound)
		return "none"
	}
	w.Header().Set("Bweb-Site", site.ID)
	s.refreshDeny()
	if by := refuses(s.deny, site, hostOf(r.Host)); by != "" {
		s.unavailable(w, by)
		return site.ID
	}
	// The path is taken as sent, cleaned: no dot segments reach the store.
	p := r.URL.Path
	if len(p) > maxPath {
		http.Error(w, "path too long", http.StatusRequestURITooLong)
		return site.ID
	}
	if p == "" || p[0] != '/' {
		http.Error(w, "bad path", http.StatusBadRequest)
		return site.ID
	}
	dir := strings.HasSuffix(p, "/")
	p = path.Clean(p)
	// A redirect rule of the site's record (version 2) answers before the
	// store is read: the record decides it, as it decides headers.
	// The rule's tail is taken from the path as sent, escaped, never from
	// its decoded bytes.
	if site.Record != nil {
		rp := path.Clean(r.URL.EscapedPath())
		if dir && rp != "/" {
			rp += "/"
		}
		if loc, status, ok := site.Record.RedirectFor(hostOf(r.Host), rp); ok {
			w.Header().Set("Location", loc)
			w.WriteHeader(status)
			return site.ID
		}
	}
	key := strings.TrimPrefix(p, "/")
	if dir || key == "" {
		if key != "" {
			key += "/"
		}
		key += site.Index
	}
	head := r.Method == http.MethodHead
	a, err := s.store.Read(r.Context(), site.Bucket, key, head, r.Header)
	if err != nil {
		s.fail(w, err)
		return site.ID
	}
	if a.Status == http.StatusNotFound {
		_ = a.Body.Close()
		// A path that names a directory without its slash is sent to it.
		if !dir && key != "" {
			if d, err := s.store.Read(r.Context(), site.Bucket, key+"/"+site.Index, true, nil); err == nil {
				_ = d.Body.Close()
				if d.Status == http.StatusOK {
					target := p + "/"
					if r.URL.RawQuery != "" {
						target += "?" + r.URL.RawQuery
					}
					http.Redirect(w, r, target, http.StatusMovedPermanently)
					return site.ID
				}
			}
		}
		s.notFound(r.Context(), w, site, head)
		return site.ID
	}
	defer func() { _ = a.Body.Close() }()
	if s.denied(a) {
		s.unavailable(w, "object")
		return site.ID
	}
	s.send(w, site, "/"+key, a, a.Status, head)
	return site.ID
}

// denied reports whether the object an answer carries is on the deny list,
// by its closure root or by its content hash (the ETag).
func (s *Server) denied(a *Answer) bool {
	return s.deny.Has("root", a.Root) || s.deny.Has("sha256", strings.Trim(a.Header.Get("Etag"), `"`))
}

// notFound answers 404 with the site's error document, when it has one.
func (s *Server) notFound(ctx context.Context, w http.ResponseWriter, site *Site, head bool) {
	if site.Error != "" {
		if a, err := s.store.Read(ctx, site.Bucket, site.Error, head, nil); err == nil {
			defer func() { _ = a.Body.Close() }()
			if a.Status == http.StatusOK && !s.denied(a) {
				// The error document is not the thing asked for: it carries
				// no validator a cache could pin to the missing path.
				a.Header.Del("Etag")
				a.Header.Del("Last-Modified")
				a.Header.Del("Accept-Ranges")
				s.send(w, site, "/"+site.Error, a, http.StatusNotFound, head)
				return
			}
		}
	}
	http.Error(w, "not found", http.StatusNotFound)
}

// send writes an answer: the store's headers, then the site's rules for
// copyBufs are the buffers answers are copied through. One made for every
// answer was a twelfth of the server's CPU at 17,000 small answers a second,
// and most of what its collector had to clear.
var copyBufs = sync.Pool{New: func() any { b := make([]byte, 64<<10); return &b }}

// the path, then the body.
func (s *Server) send(w http.ResponseWriter, site *Site, p string, a *Answer, status int, head bool) {
	h := w.Header()
	for name, v := range a.Header {
		h[name] = v
	}
	set := map[string]bool{}
	for _, r := range site.Headers {
		if !strings.HasPrefix(p, r.Prefix) || !strings.HasSuffix(p, r.Suffix) {
			continue
		}
		for name, v := range r.Set {
			// The node's own headers name what it serves (Bweb-Site,
			// Bweb-Root): a site's rules never set them, or a site could
			// pass its pages off as another's to whoever reports them.
			if c := http.CanonicalHeaderKey(name); !set[c] && !strings.HasPrefix(c, "Bweb-") {
				set[c] = true
				h.Set(c, v)
			}
		}
	}
	// The object's closure root, as the store proved it: what a deny entry
	// root: names. Not for the error document, which is not what was asked.
	if hexRoot(a.Root) && status != http.StatusNotFound {
		h.Set("Bweb-Root", a.Root)
	}
	if head || status == http.StatusNotModified {
		w.WriteHeader(status)
		return
	}
	// A reader that stops taking bytes must not hold a read of the store
	// open: each write has writeIdle to be taken, however long the whole
	// answer runs.
	rc := http.NewResponseController(w)
	if wt, ok := a.Body.(io.WriterTo); ok {
		// The store fetches and checks as it writes, so the status waits
		// for the first byte: a read that fails before it is answered as a
		// failed read, not as an object cut short.
		lw := &lazyWriter{w: w, rc: rc, status: status}
		_, err := wt.WriteTo(lw)
		switch {
		case !lw.started && err != nil && lw.err == nil:
			clear(h)
			s.fail(w, err)
		case !lw.started:
			w.WriteHeader(status)
		case lw.err != nil:
			s.logf("bweb: %s%s: the reader went away or stalled: %v", site.ID, p, lw.err)
		case err != nil:
			// Fewer bytes than the Content-Length sent: the connection is
			// closed, so the reader sees the answer cut short.
			s.logf("bweb: %s%s: the answer was cut short: %v", site.ID, p, err)
		}
		return
	}
	w.WriteHeader(status)
	bp := copyBufs.Get().(*[]byte)
	defer copyBufs.Put(bp)
	buf := *bp
	for {
		n, rerr := a.Body.Read(buf)
		if n > 0 {
			_ = rc.SetWriteDeadline(time.Now().Add(writeIdle))
			if _, werr := w.Write(buf[:n]); werr != nil {
				s.logf("bweb: %s%s: the reader went away or stalled: %v", site.ID, p, werr)
				return
			}
		}
		if rerr == io.EOF {
			return
		}
		if rerr != nil {
			s.logf("bweb: %s%s: the answer was cut short: %v", site.ID, p, rerr)
			return
		}
	}
}

// lazyWriter sends the status before the first byte, and holds each write
// to writeIdle.
type lazyWriter struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	status  int
	started bool
	err     error // the reader's side failed
}

func (l *lazyWriter) Write(p []byte) (int, error) {
	if !l.started {
		l.started = true
		l.w.WriteHeader(l.status)
	}
	_ = l.rc.SetWriteDeadline(time.Now().Add(writeIdle))
	n, err := l.w.Write(p)
	if err != nil {
		l.err = err
	}
	return n, err
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	if errors.Is(err, context.Canceled) {
		return // the reader left; there is nobody to answer
	}
	// A store that refuses reads refuses thousands a second: one line a
	// second says so, with how many it stands for.
	if n := s.failures.allow(time.Now()); n > 0 {
		s.logf("bweb: %v (%d refused or failed since the last line)", err, n)
	}
	retry := "5"
	if errors.Is(err, ErrBusy) || errors.Is(err, ErrSlowDown) {
		retry = "1"
	}
	w.Header().Set("Retry-After", retry)
	http.Error(w, "the store did not answer", http.StatusServiceUnavailable)
}

// unavailable answers 451 for a deny entry: the operator's policy is
// linked (RFC 7725 blocked-by), and the refusal counted by what matched.
func (s *Server) unavailable(w http.ResponseWriter, by string) {
	if s.Policy != "" {
		w.Header().Set("Link", "<"+s.Policy+">; rel=\"blocked-by\"")
	}
	s.Metrics.refusal(by)
	http.Error(w, "unavailable: this server refuses this content under its operator's policy", http.StatusUnavailableForLegalReasons)
}

// hostOf is a Host header without its port, folded by siterec.FoldName
// (ASCII only, lower case, one trailing dot off), or "" for a name that is
// not ASCII: no site answers it.
func hostOf(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	f, _ := siterec.FoldName(h)
	return f
}

// hexRoot reports a closure root as a store names it: 64 lower-case hex
// digits. Anything else (an S3 endpoint's metadata is the uploader's to set)
// is not passed on.
func hexRoot(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// gate answers the fixed front's question: may it ask for a certificate for
// this name? 200 only when the name is one of a public site this node
// serves and neither the name, the site nor its owner is denied; 403
// otherwise, and 429 past the throttle (gateThrottle). Only the front on this host asks: a request that came through
// a proxy (it carries X-Forwarded-For or Forwarded) or from an address that
// is not loopback is answered 404, as a path with no site, so the gate
// tells no reader which names this node serves.
func (s *Server) gate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	addr, perr := netip.ParseAddr(ip)
	if err != nil || perr != nil || !addr.Unmap().IsLoopback() || r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("Forwarded") != "" {
		http.Error(w, "no such site", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name, ascii := siterec.FoldName(r.URL.Query().Get("domain"))
	if !ascii || !siterec.ValidHost(name) {
		http.Error(w, "not a host name", http.StatusForbidden)
		return
	}
	site := s.sites.Load().site(name)
	if site == nil || !site.Public {
		http.Error(w, "no public site here answers to that name", http.StatusForbidden)
		return
	}
	s.refreshDeny()
	if by := refuses(s.deny, site, name); by != "" {
		http.Error(w, "denied by "+by, http.StatusForbidden)
		return
	}
	if !s.gates.allow(time.Now(), name, site.ID) {
		http.Error(w, "too many certificate asks for this name or site; try later", http.StatusTooManyRequests)
		return
	}
	_, _ = io.WriteString(w, "ok\n")
}
