// Package check is bweb's loopback checker, bweb check (docs/check.md): a
// small HTTP service on the node's own loopback that answers whether
// servers serve a site, for a program on the same node that must decide
// which addresses to hand out for it (bdns's renderer). Each verdict is the
// serving challenge (package challenge) run by this node itself, against
// the site's proven content read through the node's bstore gateway. A
// verdict from another node is never taken.
//
// GET /v1/check challenges exact addresses of a site; GET /v1/advertised
// challenges the servers advertising it, each at the addresses its URL
// resolves to. Verdicts are kept a short time (at most 60 s).
package check

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"

	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bcommon/engineask"
	"github.com/lightwebinc/bcommon/lookup"

	"github.com/lightwebinc/bweb/challenge"
	"github.com/lightwebinc/bweb/internal/web"
	"github.com/lightwebinc/bweb/siterec"
)

// Bounds. Fixed, not configured: they keep an answer inside the
// renderer's own 30 s timeout.
const (
	// MaxCache is the longest a verdict stands.
	MaxCache = 60 * time.Second
	// answerWithin bounds a whole answer, from its arrival.
	answerWithin = 25 * time.Second
	// entryWithin bounds one address's verdict, its wait for a slot
	// included; challengeBudget its challenge's reads, so a blackholed
	// address fails and frees its slot well inside entryWithin.
	entryWithin     = 20 * time.Second
	challengeBudget = 15 * time.Second
	// verifyWithin bounds the proofs of one lookup answer against the
	// headers, and listWithin the reading of the site's bucket listing.
	verifyWithin = 5 * time.Second
	listWithin   = 10 * time.Second
	// newAsk is how long after a site's topics are first asked an unknown
	// site is answered 503, not 404: its record may still be on its way.
	newAsk = 30 * time.Second
	// maxUnknown bounds the sites held (and asked for) whose record has
	// not been read.
	maxUnknown = 64
	// resolvers bounds the names one advertised answer resolves at once.
	resolvers = 8
	// maxVerdicts bounds the verdicts kept, and maxPinned the servers
	// remembered as having shown a listed TLS key (pinned): past either,
	// the expired go first, then one at random.
	maxVerdicts = 1 << 14
	maxPinned   = 1 << 14
	// pinnedFor is how long a server is remembered as having shown a
	// listed key after it last did.
	pinnedFor = 24 * time.Hour
	// rateWindow and ratePerClient bound the requests of one client
	// address when no token is set; at most maxClients are counted in a
	// window, and a new one past that is refused.
	rateWindow    = time.Minute
	ratePerClient = 120
	maxClients    = 1 << 12
)

// Checker answers the checker's two requests. Set the fields, then serve
// Handler and call Run.
type Checker struct {
	// Ref is where a challenge reads the site's content: the node's bstore
	// gateway (web.S3Store).
	Ref challenge.Reference
	// Headers proves a site token's and an advertisement's block.
	Headers chaintracker.ChainTracker
	// Lookup asks the engine's ls_bweb a question.
	Lookup func(ctx context.Context, query map[string]string) ([]lookup.Output, error)
	// Resolve answers the addresses a host name resolves to; nil is the
	// system's resolver.
	Resolve func(ctx context.Context, host string) ([]string, error)
	// Token, when set, is the bearer token every request must carry.
	Token string

	// Engine and AskTTL keep the engine carrying each checked site's
	// topics, one ask a site (bweb-check-<site>); a zero AskTTL asks
	// nothing. Keep is bcommon's engineask.Keep unless set.
	Engine string
	AskTTL time.Duration
	Keep   func(ctx context.Context, a *engineask.Asker, after <-chan struct{}) <-chan struct{}

	// CacheTTL is how long a verdict stands, at most MaxCache.
	CacheTTL time.Duration
	// MaxChecks bounds the challenges run at once, MaxAddrs the addresses
	// of one /v1/check, MaxServers the entries one /v1/advertised
	// challenges.
	MaxChecks, MaxAddrs, MaxServers int
	// Samples and FirstByte are each challenge's reads and the bound on a
	// read's first byte.
	Samples   int
	FirstByte time.Duration
	// Private are the ranges a challenge may dial although they are not
	// public addresses (challenge.PublicAddr).
	Private []*net.IPNet

	Now     func() time.Time
	Logf    func(format string, args ...any)
	Metrics *Metrics

	once     sync.Once
	slots    chan struct{}
	base     context.Context
	mu       sync.Mutex
	cache    map[string]verdict
	pinned   map[string]time.Time
	rateAt   time.Time
	rates    map[string]int
	flights  map[string]*flight
	sites    map[string]*siteState
	resolved map[string]resolution
}

// Server is one server's verdict, as an answer lists it.
type Server struct {
	Address string `json:"address"`
	Port    int    `json:"port"`
	URL     string `json:"url"`
	Pass    bool   `json:"pass"`
	// Unjudged is a verdict the checker could not make for this address
	// (its own store failed during the challenge, or the challenge ran out
	// of the checker's time): Pass is false, and nothing is kept.
	Unjudged bool   `json:"unjudged"`
	Checked  string `json:"checked"`
	Samples  int    `json:"samples"`
	Passed   int    `json:"passed"`
	Reason   string `json:"reason"`
	// TLS is the SHA-256 of the SubjectPublicKeyInfo the server presented,
	// hex, "" when no handshake was made: present exactly when the
	// question named pins.
	TLS *string `json:"tls,omitempty"`
}

// Answer is the body of a 200.
type Answer struct {
	Site    string   `json:"site"`
	Servers []Server `json:"servers"`
}

type verdict struct {
	srv Server
	at  time.Time
}

type flight struct {
	done chan struct{}
	srv  Server
}

type resolution struct {
	ips []net.IP
	at  time.Time
}

// siteState is what the checker keeps of one site: its ask and its
// prepared challenges.
type siteState struct {
	id       [32]byte
	used     time.Time // the last request about it
	askedAt  time.Time // the site's first ask
	known    bool      // a record of it has been read
	settings map[string][]string
	asked    string
	stop     context.CancelFunc
	stopped  <-chan struct{}

	prepSem chan struct{} // held while the site is read and its bucket listed
	prep    *prepared
}

// prepared is a site's record and its listing, read once and shared by
// every challenge of the site while it is young.
type prepared struct {
	site  *siterec.Site
	state string // the token read, "<txid>.<vout>"
	at    time.Time
	ref   *memoRef
	mu    sync.Mutex
	chs   map[string]*challenge.Challenge
}

// errUnjudged is an answer the checker cannot give: 503.
type errUnjudged struct{ err error }

func (e errUnjudged) Error() string { return e.err.Error() }
func (e errUnjudged) Unwrap() error { return e.err }

func unjudged(format string, args ...any) error { return errUnjudged{fmt.Errorf(format, args...)} }

// errUnknown is a site the engine holds no token of that proves itself:
// 404.
var errUnknown = errors.New("the engine holds no token of the site whose proof holds")

func (c *Checker) init() {
	c.once.Do(func() {
		if c.CacheTTL <= 0 || c.CacheTTL > MaxCache {
			c.CacheTTL = MaxCache
		}
		if c.MaxChecks <= 0 {
			c.MaxChecks = 8
		}
		if c.MaxAddrs <= 0 {
			c.MaxAddrs = 16
		}
		if c.MaxServers <= 0 {
			c.MaxServers = 64
		}
		if c.Samples <= 0 {
			c.Samples = 3
		}
		if c.FirstByte <= 0 {
			c.FirstByte = 2 * time.Second
		}
		if c.Now == nil {
			c.Now = time.Now
		}
		if c.Logf == nil {
			c.Logf = func(string, ...any) {}
		}
		if c.Keep == nil {
			c.Keep = engineask.Keep
		}
		if c.Resolve == nil {
			c.Resolve = func(ctx context.Context, host string) ([]string, error) {
				addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				out := make([]string, 0, len(addrs))
				for _, a := range addrs {
					out = append(out, a.IP.String())
				}
				return out, err
			}
		}
		if c.base == nil {
			c.base = context.Background()
		}
		c.slots = make(chan struct{}, c.MaxChecks)
		c.cache = map[string]verdict{}
		c.pinned = map[string]time.Time{}
		c.rates = map[string]int{}
		c.flights = map[string]*flight{}
		c.sites = map[string]*siteState{}
		c.resolved = map[string]resolution{}
		c.Metrics.slotsBound(c.MaxChecks)
	})
}

// Run keeps the checker's state trimmed until ctx ends: verdicts and
// resolutions past their time, the asks of sites nobody has asked about
// for an ask's lifetime, and unknown sites whose ask has run its lifetime.
// The asks it keeps alive end with ctx.
func (c *Checker) Run(ctx context.Context) {
	c.init()
	c.mu.Lock()
	c.base = ctx
	c.mu.Unlock()
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		c.sweep()
	}
}

func (c *Checker) sweep() {
	now := c.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range c.cache {
		if now.Sub(v.at) >= c.CacheTTL {
			delete(c.cache, k)
		}
	}
	for k, at := range c.pinned {
		if now.Sub(at) >= pinnedFor {
			delete(c.pinned, k)
		}
	}
	for k, v := range c.resolved {
		if now.Sub(v.at) >= c.CacheTTL {
			delete(c.resolved, k)
		}
	}
	idle := max(c.AskTTL, 2*c.CacheTTL)
	for k, s := range c.sites {
		// An unknown site is dropped once its ask has run its lifetime; any
		// site once nobody has asked about it for that long. Not
		// withdrawn: the ask lapses at the engine, as a stopped bweb's does.
		if now.Sub(s.used) >= idle || (!s.known && now.Sub(s.askedAt) >= idle) {
			c.dropLocked(k, s)
		}
	}
	c.topicsLocked()
}

func (c *Checker) dropLocked(k string, s *siteState) {
	if s.stop != nil {
		s.stop()
	}
	delete(c.sites, k)
}

// topicsLocked sets the topics-asked gauge: the distinct topics the
// checker's asks carry now.
func (c *Checker) topicsLocked() {
	seen := map[string]bool{}
	for _, s := range c.sites {
		if s.stop == nil {
			continue
		}
		for _, t := range s.settings["OVERLAY_TOPICS"] {
			seen[t] = true
		}
	}
	c.Metrics.topics(len(seen))
}

// Listen listens on addr, a loopback address and a port, and refuses any
// other: the checker answers its own node only. The address bound is held
// to the same rule.
func Listen(addr string) (net.Listener, error) {
	if err := web.LoopbackAddr(addr); err != nil {
		return nil, fmt.Errorf("check: listen: %w", err)
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	if a, ok := l.Addr().(*net.TCPAddr); !ok || !a.IP.IsLoopback() {
		_ = l.Close()
		return nil, fmt.Errorf("check: listen: bound %s, which is not loopback", l.Addr())
	}
	return l, nil
}

// Handler serves GET /v1/check and GET /v1/advertised.
func (c *Checker) Handler() http.Handler {
	c.init()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/check", func(w http.ResponseWriter, r *http.Request) { c.serve(w, r, "check", c.check) })
	mux.HandleFunc("/v1/advertised", func(w http.ResponseWriter, r *http.Request) { c.serve(w, r, "advertised", c.advertised) })
	mux.HandleFunc("/v1/observe", c.serveObserve)
	return mux
}

// badRequest is a query the checker refuses: 400.
type badRequest string

func (b badRequest) Error() string { return string(b) }

// request is one request's question and its deadline.
type request struct {
	id       [32]byte
	hex      string
	fresh    bool
	q        url.Values
	deadline time.Time
}

type endpoint func(context.Context, *request) ([]Server, error)

func (c *Checker) serve(w http.ResponseWriter, r *http.Request, name string, do endpoint) {
	code, body := c.answer(r, do)
	c.Metrics.request(name, code)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if code == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="bweb check"`)
	}
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

type errBody struct {
	Error string `json:"error"`
}

// bearer is the token of an Authorization header in the Bearer scheme,
// the scheme's name in any case.
func bearer(h string) (string, bool) {
	scheme, tok, ok := strings.Cut(strings.TrimSpace(h), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	return strings.TrimSpace(tok), true
}

func (c *Checker) answer(r *http.Request, do endpoint) (int, any) {
	return c.answerWith(r, func(ctx context.Context, req *request) (any, error) {
		servers, err := do(ctx, req)
		if err != nil {
			return nil, err
		}
		if servers == nil {
			servers = []Server{}
		}
		return Answer{Site: req.hex, Servers: servers}, nil
	})
}

// answerWith is answer for any endpoint: the token, the method, the site
// id and fresh, then the endpoint's body or the status of its failure.
func (c *Checker) answerWith(r *http.Request, do func(context.Context, *request) (any, error)) (int, any) {
	if c.Token != "" {
		got, ok := bearer(r.Header.Get("Authorization"))
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(c.Token)) != 1 {
			return http.StatusUnauthorized, errBody{"a bearer token is required"}
		}
	} else if !c.rateAllow(r.RemoteAddr) {
		return http.StatusTooManyRequests, errBody{fmt.Sprintf("at most %d requests a minute from one address with no token", ratePerClient)}
	}
	if r.Method != http.MethodGet {
		return http.StatusMethodNotAllowed, errBody{"GET only"}
	}
	q := r.URL.Query()
	req := &request{hex: q.Get("site"), q: q, deadline: time.Now().Add(answerWithin)}
	var ok bool
	if req.id, ok = siteID(req.hex); !ok {
		return http.StatusBadRequest, errBody{"site is the site id, 64 lower-case hex digits"}
	}
	switch q.Get("fresh") {
	case "", "0":
	case "1":
		req.fresh = true
	default:
		return http.StatusBadRequest, errBody{"fresh is 1 or absent"}
	}
	ctx, cancel := context.WithDeadline(r.Context(), req.deadline)
	defer cancel()
	body, err := do(ctx, req)
	var bad badRequest
	switch {
	case err == nil:
		return http.StatusOK, body
	case errors.As(err, &bad):
		return http.StatusBadRequest, errBody{err.Error()}
	case errors.Is(err, errUnknown):
		return http.StatusNotFound, errBody{err.Error()}
	default:
		// The checker's own sources (the engine, the headers, the store)
		// did not let it judge the site at all: no verdict, and none kept.
		c.Logf("bweb check: site %s: cannot judge: %v", req.hex, err)
		c.Metrics.unjudged()
		return http.StatusServiceUnavailable, errBody{err.Error()}
	}
}

// rateAllow counts a request from remote (host:port) when the checker has
// no token: at most ratePerClient a client address each rateWindow.
func (c *Checker) rateAllow(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	now := c.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Sub(c.rateAt) >= rateWindow {
		c.rateAt, c.rates = now, map[string]int{}
	}
	n, seen := c.rates[host]
	if n >= ratePerClient || !seen && len(c.rates) >= maxClients {
		return false
	}
	c.rates[host] = n + 1
	return true
}

func siteID(s string) (id [32]byte, ok bool) {
	if len(s) != 64 || strings.ToLower(s) != s {
		return id, false
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return id, false
	}
	return [32]byte(b), true
}

// norm is an address in the one form answers give it: IPv4 (an
// IPv4-mapped IPv6 address among them) dotted, IPv6 canonical.
func norm(ip net.IP) net.IP {
	if v4 := ip.To4(); v4 != nil {
		return v4
	}
	return ip
}

// check is GET /v1/check: each address named, at the port named. With
// pins, each address's TLS key at tls_port is compared with them too.
func (c *Checker) check(ctx context.Context, req *request) ([]Server, error) {
	port, err := strconv.Atoi(req.q.Get("port"))
	if err != nil || port < 1 || port > 65535 {
		return nil, badRequest("port is a port, 1 to 65535")
	}
	q, err := parsePins(req.q)
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	seen := map[string]bool{}
	for _, a := range req.q["addr"] {
		ip := net.ParseIP(a)
		if ip == nil {
			return nil, badRequest(fmt.Sprintf("addr %q is not an IP address", a))
		}
		ip = norm(ip)
		if !seen[ip.String()] {
			seen[ip.String()] = true
			ips = append(ips, ip)
		}
	}
	if len(ips) == 0 {
		return nil, badRequest("addr names at least one address")
	}
	if len(ips) > c.MaxAddrs {
		return nil, badRequest(fmt.Sprintf("at most %d addresses a request (check.max_addrs): split the question", c.MaxAddrs))
	}
	p, err := c.prepare(ctx, req)
	if err != nil {
		return nil, err
	}
	name, err := q.hostFor(p.site)
	if err != nil {
		return nil, err
	}
	out := make([]Server, len(ips))
	var wg sync.WaitGroup
	for i, ip := range ips {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hp := net.JoinHostPort(ip.String(), strconv.Itoa(port))
			srv := Server{Address: ip.String(), Port: port, URL: "http://" + hp}
			out[i] = c.judge(ctx, req, "check "+req.hex+" "+hp+" "+name+" "+q.key(), srv, func(ctx context.Context) Server {
				srv := c.challengeAs(ctx, p, srv, ip, "", name)
				if len(q.pins) > 0 {
					srv = c.pinCheck(ctx, srv, ip, name, q, req.hex)
				}
				return srv
			})
		}()
	}
	wg.Wait()
	return out, nil
}

// target is one advertised server at one of its addresses.
type target struct {
	url  string
	ip   net.IP
	port int
}

// advertised is GET /v1/advertised: every live, proven advertisement of
// the site, at each address its URL resolves to.
func (c *Checker) advertised(ctx context.Context, req *request) ([]Server, error) {
	p, err := c.prepare(ctx, req)
	if err != nil {
		return nil, err
	}
	ads, err := c.ads(ctx, req)
	if err != nil {
		return nil, err
	}
	// Each advertisement's addresses, its names resolved at once, a
	// bounded number together.
	addrs := make([][]net.IP, len(ads))
	ports := make([]int, len(ads))
	sem := make(chan struct{}, resolvers)
	var wg sync.WaitGroup
	for i, ad := range ads {
		u, err := url.Parse(ad.URL)
		if err != nil || u.Hostname() == "" {
			continue
		}
		ports[i], _ = strconv.Atoi(u.Port())
		if ports[i] == 0 {
			ports[i] = map[string]int{"http": 80, "https": 443}[u.Scheme]
		}
		if ip := net.ParseIP(u.Hostname()); ip != nil {
			addrs[i] = []net.IP{norm(ip)}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			addrs[i] = c.resolve(ctx, req, u.Hostname(), ad.URL)
		}()
	}
	wg.Wait()
	var targets []target
	for i, ad := range ads {
		for _, ip := range addrs[i] {
			targets = append(targets, target{url: ad.URL, ip: ip, port: ports[i]})
		}
	}
	out := make([]Server, len(targets))
	for i, t := range targets {
		srv := Server{Address: t.ip.String(), Port: t.port, URL: t.url}
		if i >= c.MaxServers {
			srv.Checked = c.Now().UTC().Format(time.RFC3339)
			srv.Reason = fmt.Sprintf("not challenged: more than %d advertised addresses (check.max_servers)", c.MaxServers)
			out[i] = srv
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			hp := net.JoinHostPort(t.ip.String(), strconv.Itoa(t.port))
			out[i] = c.judge(ctx, req, "advertised "+req.hex+" "+t.url+" "+hp, srv, func(ctx context.Context) Server {
				return c.challenge(ctx, p, srv, t.ip, t.url)
			})
		}()
	}
	wg.Wait()
	return out, nil
}

// resolve is the addresses a name resolves to, in address order, kept for
// the cache's time. A name that does not resolve has none.
func (c *Checker) resolve(ctx context.Context, req *request, host, adURL string) []net.IP {
	c.mu.Lock()
	r, ok := c.resolved[host]
	c.mu.Unlock()
	if ok && !req.fresh && c.Now().Sub(r.at) < c.CacheTTL {
		return r.ips
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	got, err := c.Resolve(rctx, host)
	if err != nil || len(got) == 0 {
		c.Logf("bweb check: site %s: advertised %s does not resolve: %v", req.hex, adURL, err)
		return nil
	}
	seen := map[string]bool{}
	var ips []net.IP
	for _, a := range got {
		if ip := net.ParseIP(a); ip != nil {
			ip = norm(ip)
			if !seen[ip.String()] {
				seen[ip.String()] = true
				ips = append(ips, ip)
			}
		}
	}
	sort.Slice(ips, func(i, j int) bool {
		a, b := ips[i].To16(), ips[j].To16()
		return string(a) < string(b)
	})
	c.mu.Lock()
	c.resolved[host] = resolution{ips: ips, at: c.Now()}
	c.mu.Unlock()
	return ips
}

// judge is a verdict for key: the one kept, unless fresh or past its
// time; the one being made, if another request is making it and this one
// is not fresh; or a new one. A new verdict is made under a context of its
// own (the checker's, bounded by entryWithin and the asker's deadline), so
// a caller that leaves does not fail the others waiting on it. A verdict
// the checker could not make is not kept.
func (c *Checker) judge(ctx context.Context, req *request, key string, srv Server, do func(context.Context) Server) Server {
	c.mu.Lock()
	if v, ok := c.cache[key]; ok && !req.fresh && c.Now().Sub(v.at) < c.CacheTTL {
		c.mu.Unlock()
		c.Metrics.cacheHit()
		return v.srv
	}
	f := c.flights[key]
	if f == nil || req.fresh {
		// A fresh request never takes a verdict begun before it.
		f = &flight{done: make(chan struct{})}
		c.flights[key] = f
		base := c.base
		c.mu.Unlock()
		go func() {
			deadline := time.Now().Add(entryWithin)
			if req.deadline.Before(deadline) {
				deadline = req.deadline
			}
			fctx, cancel := context.WithDeadline(base, deadline)
			f.srv = do(fctx)
			cancel()
			c.mu.Lock()
			if c.flights[key] == f {
				delete(c.flights, key)
			}
			if !f.srv.Unjudged {
				c.keepLocked(key, f.srv)
			}
			c.mu.Unlock()
			close(f.done)
		}()
	} else {
		c.mu.Unlock()
	}
	select {
	case <-f.done:
		return f.srv
	case <-ctx.Done():
		return unjudgedEntry(c, srv, fmt.Sprintf("no verdict within the answer's time: %v", ctx.Err()))
	}
}

// keepLocked keeps a verdict: with maxVerdicts kept, the expired go
// first, then one at random.
func (c *Checker) keepLocked(key string, srv Server) {
	now := c.Now()
	if _, ok := c.cache[key]; !ok && len(c.cache) >= maxVerdicts {
		for k, v := range c.cache {
			if now.Sub(v.at) >= c.CacheTTL {
				delete(c.cache, k)
			}
		}
		for k := range c.cache {
			if len(c.cache) < maxVerdicts {
				break
			}
			delete(c.cache, k)
		}
	}
	c.cache[key] = verdict{srv, now}
}

func unjudgedEntry(c *Checker, srv Server, why string) Server {
	srv.Pass, srv.Unjudged, srv.Samples, srv.Passed, srv.Reason = false, true, 0, 0, why
	srv.Checked = c.Now().UTC().Format(time.RFC3339)
	return srv
}

// allowed reports an address a challenge may dial.
func (c *Checker) allowed(ip net.IP) bool {
	if challenge.PublicAddr(ip) {
		return true
	}
	for _, n := range c.Private {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// challenge runs the site's challenge against srv at ip. pin is the
// advertised URL to read at ip, or empty to read http://<ip>:<port>
// itself. What the checker itself could not judge is an unjudged entry.
func (c *Checker) challenge(ctx context.Context, p *prepared, srv Server, ip net.IP, pin string) Server {
	return c.challengeAs(ctx, p, srv, ip, pin, "")
}

// challengeAs is challenge with the host name asked for: name, or the
// site's first host name when empty.
func (c *Checker) challengeAs(ctx context.Context, p *prepared, srv Server, ip net.IP, pin, name string) Server {
	srv.Checked = c.Now().UTC().Format(time.RFC3339)
	if !c.allowed(ip) {
		srv.Reason = fmt.Sprintf("the address %s is loopback, private, link-local or reserved, and no range in check.private allows it", ip)
		c.Metrics.check("refused", 0)
		return srv
	}
	var kind string
	var set func(*challenge.Challenge)
	switch {
	case pin != "":
		hp := net.JoinHostPort(ip.String(), strconv.Itoa(srv.Port))
		kind, set = "pin "+pin+" "+hp, func(ch *challenge.Challenge) { ch.Client = pinnedClient(hp) }
	case challenge.PublicAddr(ip):
		kind, set = "guarded", func(*challenge.Challenge) {}
	default:
		// A literal address inside a range the configuration allows.
		kind, set = "private", func(ch *challenge.Challenge) { ch.Private = true }
	}
	if name != "" {
		inner := set
		kind += " name " + name
		set = func(ch *challenge.Challenge) { inner(ch); ch.Host = name }
	}
	ch, err := p.challenge(ctx, kind, c.Samples, c.FirstByte, set)
	if err != nil {
		c.Metrics.check("unjudged", 0)
		return unjudgedEntry(c, srv, err.Error())
	}
	if !c.takeSlot(ctx) {
		c.Metrics.check("unjudged", 0)
		return unjudgedEntry(c, srv, "no challenge slot came free in time (check.max_checks)")
	}
	c.Metrics.inFlight(1)
	start := time.Now()
	base := pin
	if base == "" {
		base = srv.URL
	}
	res, err := ch.Run(ctx, base)
	took := time.Since(start)
	c.Metrics.inFlight(-1)
	<-c.slots
	if err != nil {
		c.Metrics.check("unjudged", took)
		return unjudgedEntry(c, srv, "the checker could not judge: "+err.Error())
	}
	srv.Samples, srv.Passed, srv.Pass = res.Samples, res.Passed, res.Pass()
	srv.Checked = c.Now().UTC().Format(time.RFC3339)
	result := "passed"
	if !srv.Pass {
		result = "failed"
		if len(res.Failures) > 0 {
			srv.Reason = res.Failures[0]
		}
	}
	c.Metrics.check(result, took)
	return srv
}

// takeSlot waits for one of the check.max_checks slots every dial of a
// challenge or a pin check runs in; false when ctx ends first. Free it
// with <-c.slots.
func (c *Checker) takeSlot(ctx context.Context) bool {
	select {
	case c.slots <- struct{}{}:
		return true
	default:
	}
	waited := c.Now()
	select {
	case c.slots <- struct{}{}:
		c.Metrics.slotWait(c.Now().Sub(waited))
		return true
	case <-ctx.Done():
		return false
	}
}

// pinnedClient is the challenge's client dialing one address whatever
// the URL's host names: its timeouts and its refusal of redirects are
// NewClient's, and TLS still names the URL's host.
func pinnedClient(hostPort string) *http.Client {
	base := challenge.NewClient(false)
	tr := base.Transport.(*http.Transport).Clone()
	d := &net.Dialer{Timeout: 10 * time.Second}
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return d.DialContext(ctx, network, hostPort)
	}
	return &http.Client{Transport: tr, CheckRedirect: base.CheckRedirect}
}

// prepare is the site's record and listing: kept while young, unless
// fresh. A request waiting for another's preparation of the same site
// stops waiting when it ends.
func (c *Checker) prepare(ctx context.Context, req *request) (*prepared, error) {
	st, err := c.touch(req.id, req.hex, "")
	if err != nil {
		return nil, err
	}
	select {
	case st.prepSem <- struct{}{}:
	case <-ctx.Done():
		return nil, unjudged("waiting for the site's record: %v", ctx.Err())
	}
	defer func() { <-st.prepSem }()
	c.mu.Lock()
	p := st.prep
	c.mu.Unlock()
	if p != nil && !req.fresh && c.Now().Sub(p.at) < c.CacheTTL {
		return p, nil
	}
	rec, state, err := c.siteState(ctx, req)
	if errors.Is(err, errUnknown) {
		c.mu.Lock()
		young := st.stop != nil && c.Now().Sub(st.askedAt) < newAsk
		c.mu.Unlock()
		if young {
			return nil, unjudged("the site's topic was asked of the engine moments ago and its record has not arrived")
		}
	}
	if err != nil {
		return nil, err
	}
	held, err := c.touch(req.id, req.hex, web.SiteBucket(rec))
	if err != nil {
		return nil, err
	}
	if c.Ref == nil {
		return nil, unjudged("no store to read the site's content from")
	}
	p = &prepared{site: rec, state: state, at: c.Now(), ref: &memoRef{Reference: c.Ref, pages: map[string]memoPage{}},
		chs: map[string]*challenge.Challenge{}}
	// The listing is read here, once, for every challenge of the site: a
	// store that cannot list the site leaves nothing to judge.
	lctx, cancel := context.WithTimeout(ctx, listWithin)
	defer cancel()
	if _, err := p.challenge(lctx, "guarded", c.Samples, c.FirstByte, func(*challenge.Challenge) {}); err != nil {
		return nil, err
	}
	// held is st, or, for a site past the unknown bound, the state now
	// held for it.
	c.mu.Lock()
	held.prep = p
	c.mu.Unlock()
	return p, nil
}

// challenge is the site's challenge for one kind of client, made and
// prepared once: the listing is read once for all of them.
func (p *prepared) challenge(ctx context.Context, kind string, samples int, firstByte time.Duration, set func(*challenge.Challenge)) (*challenge.Challenge, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ch := p.chs[kind]; ch != nil {
		return ch, nil
	}
	ch, err := challenge.New(p.ref, p.site, samples, firstByte)
	if err != nil {
		return nil, unjudged("the site's record: %v", err)
	}
	ch.Budget = min(time.Duration(max(samples, 1))*(firstByte+10*time.Second), challengeBudget)
	set(ch)
	if err := ch.Prepare(ctx); err != nil {
		return nil, unjudged("%v", err)
	}
	p.chs[kind] = ch
	return ch, nil
}

// touch notes a request about a site and keeps its ask current: the
// site's topic from the first request, the bucket's once its record is
// read (bucket non-empty). A new site is refused while maxUnknown sites
// are held whose record has not been read.
func (c *Checker) touch(id [32]byte, hexID, bucket string) (*siteState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.sites[hexID]
	if st == nil {
		st = &siteState{id: id, askedAt: c.Now(), prepSem: make(chan struct{}, 1)}
		if bucket == "" {
			unknown := 0
			for _, s := range c.sites {
				if !s.known {
					unknown++
				}
			}
			if unknown >= maxUnknown {
				// Looked up, but neither held nor asked for: a site whose
				// record the engine already holds is held once it is read.
				return st, nil
			}
		}
		c.sites[hexID] = st
	}
	st.used = c.Now()
	if bucket != "" {
		st.known = true
	}
	if c.AskTTL <= 0 || c.Engine == "" {
		return st, nil
	}
	if bucket == "" && st.settings != nil {
		return st, nil // the bucket, once known, is kept
	}
	settings := web.TopicSettings(id, bucket)
	key := fmt.Sprint(settings)
	if key == st.asked {
		return st, nil
	}
	if st.stop != nil {
		st.stop()
	}
	actx, stop := context.WithCancel(c.base)
	st.settings, st.asked, st.stop = settings, key, stop
	st.stopped = c.Keep(actx, &engineask.Asker{URL: c.Engine, ID: "bweb-check-" + hexID, TTL: c.AskTTL, Settings: settings, Logf: c.Logf}, st.stopped)
	c.topicsLocked()
	return st, nil
}

// siteState is the newest site record whose token proves itself, with
// the token's outpoint, "<txid>.<vout>".
func (c *Checker) siteState(ctx context.Context, req *request) (*siterec.Site, string, error) {
	outs, err := c.Lookup(ctx, map[string]string{"kind": "site", "site": req.hex})
	if err != nil {
		return nil, "", unjudged("the engine, asked for the site's record: %v", err)
	}
	vctx, cancel := context.WithTimeout(ctx, verifyWithin)
	defer cancel()
	var best *siterec.Site
	state := ""
	for _, o := range outs {
		tx, err := transaction.NewTransactionFromBEEF(o.Beef)
		if err != nil {
			continue
		}
		if ok, err := chaintoken.MinedCheck(vctx, tx, c.Headers); err != nil {
			return nil, "", unjudged("the headers, asked about site token %s: %v", tx.TxID(), err)
		} else if !ok {
			c.Logf("bweb check: site %s: token %s has no proof that holds; passed over", req.hex, tx.TxID())
			continue
		}
		rec, vout, err := siterec.ReadSite(tx)
		if err != nil || uint32(vout) != o.OutputIndex || rec.Site != req.id { //nolint:gosec // an output index
			continue
		}
		if best == nil || rec.Seq > best.Seq {
			best, state = rec, fmt.Sprintf("%s.%d", tx.TxID(), vout)
		}
	}
	if best == nil {
		return nil, "", errUnknown
	}
	return best, state, nil
}

// seenAd is an advertisement that proved itself, with its block and txid.
type seenAd struct {
	ad     *siterec.Advertisement
	height uint32
	txid   string
}

// ads are the site's live advertisements that prove themselves (mined
// under the checker's headers, well formed, signed by their host, for the
// site, not expired), one a host as the race keeps them: the one that
// expires last, a tie to the earlier block, then the lower txid. They are
// ordered as the race ranks: by block, then txid. The block is the
// advertisement's own: the checker has no chain view to follow a renewal
// back to the first of its chain, as the race does.
func (c *Checker) ads(ctx context.Context, req *request) ([]*siterec.Advertisement, error) {
	outs, err := c.Lookup(ctx, map[string]string{"kind": "ads", "site": req.hex})
	if err != nil {
		return nil, unjudged("the engine, asked for the site's advertisements: %v", err)
	}
	vctx, cancel := context.WithTimeout(ctx, verifyWithin)
	defer cancel()
	now := uint64(c.Now().Unix()) //nolint:gosec // a clock after 1970
	byHost := map[string]seenAd{}
	for _, o := range outs {
		tx, err := transaction.NewTransactionFromBEEF(o.Beef)
		if err != nil {
			continue
		}
		if ok, err := chaintoken.MinedCheck(vctx, tx, c.Headers); err != nil {
			return nil, unjudged("the headers, asked about advertisement %s: %v", tx.TxID(), err)
		} else if !ok {
			c.Logf("bweb check: site %s: advertisement %s has no proof that holds; passed over", req.hex, tx.TxID())
			continue
		}
		ad, err := siterec.ReadAd(tx, o.OutputIndex)
		if err != nil || ad.Site != req.id || ad.Expiry <= now {
			continue
		}
		s := seenAd{ad: ad, height: tx.MerklePath.BlockHeight, txid: fmt.Sprintf("%s.%d", tx.TxID(), o.OutputIndex)}
		h := hex.EncodeToString(ad.Host)
		cur, ok := byHost[h]
		if !ok || ad.Expiry > cur.ad.Expiry || (ad.Expiry == cur.ad.Expiry && earlier(s, cur)) {
			byHost[h] = s
		}
	}
	list := make([]seenAd, 0, len(byHost))
	for _, s := range byHost {
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool { return earlier(list[i], list[j]) })
	out := make([]*siterec.Advertisement, len(list))
	for i, s := range list {
		out[i] = s.ad
	}
	return out, nil
}

// earlier orders advertisements by block, then txid.
func earlier(a, b seenAd) bool {
	if a.height != b.height {
		return a.height < b.height
	}
	return a.txid < b.txid
}

// memoRef is a Reference whose listing is read once: every challenge of
// one preparation draws from the same keys.
type memoRef struct {
	challenge.Reference
	mu    sync.Mutex
	pages map[string]memoPage
}

type memoPage struct {
	objs []challenge.Object
	more bool
}

func (m *memoRef) List(ctx context.Context, bucket, after string) ([]challenge.Object, bool, error) {
	k := bucket + "\x00" + after
	m.mu.Lock()
	p, ok := m.pages[k]
	m.mu.Unlock()
	if ok {
		return p.objs, p.more, nil
	}
	objs, more, err := m.Reference.List(ctx, bucket, after)
	if err != nil {
		return nil, false, err
	}
	m.mu.Lock()
	m.pages[k] = memoPage{objs, more}
	m.mu.Unlock()
	return objs, more, nil
}
