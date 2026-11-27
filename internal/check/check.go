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
	"bytes"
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

// MaxCache is the longest a verdict stands.
const MaxCache = 60 * time.Second

// newAsk is how long after a site's topics are first asked an unknown site
// is answered 503, not 404: its record may still be on its way.
const newAsk = 30 * time.Second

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
	// nothing. Keep is web.KeepAsking unless set.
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

	once    sync.Once
	slots   chan struct{}
	base    context.Context
	mu      sync.Mutex
	cache   map[string]verdict
	flights map[string]*flight
	sites   map[string]*siteState
}

// Server is one server's verdict, as an answer lists it.
type Server struct {
	Address string `json:"address"`
	Port    int    `json:"port"`
	URL     string `json:"url"`
	Pass    bool   `json:"pass"`
	Checked string `json:"checked"`
	Samples int    `json:"samples"`
	Passed  int    `json:"passed"`
	Reason  string `json:"reason"`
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
	err  error
}

// siteState is what the checker keeps of one site: its ask and its
// prepared challenges.
type siteState struct {
	id       [32]byte
	used     time.Time // the last request about it
	askedAt  time.Time // the site's first ask
	settings map[string][]string
	asked    string
	stop     context.CancelFunc
	stopped  <-chan struct{}

	prepMu sync.Mutex // held while the site is read and its bucket listed
	prep   *prepared
}

// prepared is a site's record and its listing, read once and shared by
// every challenge of the site while it is young.
type prepared struct {
	site *siterec.Site
	txid string
	at   time.Time
	ref  *memoRef
	mu   sync.Mutex
	chs  map[string]*challenge.Challenge
}

// errUnjudged is an answer the checker cannot give: 503.
type errUnjudged struct{ err error }

func (e errUnjudged) Error() string { return e.err.Error() }
func (e errUnjudged) Unwrap() error { return e.err }

func unjudged(format string, args ...any) error { return errUnjudged{fmt.Errorf(format, args...)} }

// errUnknown is a site the engine holds no token of: 404.
var errUnknown = errors.New("the engine holds no token of the site")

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
			c.Keep = web.KeepAsking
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
		c.flights = map[string]*flight{}
		c.sites = map[string]*siteState{}
		c.Metrics.slotsBound(c.MaxChecks)
	})
}

// Run keeps the checker's state trimmed until ctx ends: verdicts past
// their time and the asks of sites nobody has asked about for an ask's
// lifetime. The asks it keeps alive end with ctx.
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
	idle := max(c.AskTTL, 2*c.CacheTTL)
	for k, s := range c.sites {
		if now.Sub(s.used) >= idle {
			// Not withdrawn: the ask lapses at the engine after its
			// lifetime, as a stopped bweb's does.
			if s.stop != nil {
				s.stop()
			}
			delete(c.sites, k)
		}
	}
	c.topicsLocked()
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
	return mux
}

// badRequest is a query the checker refuses: 400.
type badRequest string

func (b badRequest) Error() string { return string(b) }

func (c *Checker) serve(w http.ResponseWriter, r *http.Request, endpoint string, do func(context.Context, [32]byte, string, bool, url.Values) ([]Server, error)) {
	code, body := c.answer(r, do)
	c.Metrics.request(endpoint, code)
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

func (c *Checker) answer(r *http.Request, do func(context.Context, [32]byte, string, bool, url.Values) ([]Server, error)) (int, any) {
	if c.Token != "" {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(c.Token)) != 1 {
			return http.StatusUnauthorized, errBody{"a bearer token is required"}
		}
	}
	if r.Method != http.MethodGet {
		return http.StatusMethodNotAllowed, errBody{"GET only"}
	}
	q := r.URL.Query()
	hexID := q.Get("site")
	id, ok := siteID(hexID)
	if !ok {
		return http.StatusBadRequest, errBody{"site is the site id, 64 lower-case hex digits"}
	}
	fresh := false
	switch q.Get("fresh") {
	case "", "0":
	case "1":
		fresh = true
	default:
		return http.StatusBadRequest, errBody{"fresh is 1 or absent"}
	}
	servers, err := do(r.Context(), id, hexID, fresh, q)
	var bad badRequest
	switch {
	case err == nil:
		if servers == nil {
			servers = []Server{}
		}
		return http.StatusOK, Answer{Site: hexID, Servers: servers}
	case errors.As(err, &bad):
		return http.StatusBadRequest, errBody{err.Error()}
	case errors.Is(err, errUnknown):
		return http.StatusNotFound, errBody{err.Error()}
	default:
		// The checker's own sources (the engine, the headers, the store)
		// did not let it judge: no verdict, and none kept.
		c.Logf("bweb check: site %s: cannot judge: %v", hexID, err)
		c.Metrics.unjudged()
		return http.StatusServiceUnavailable, errBody{err.Error()}
	}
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

// check is GET /v1/check: each address named, at the port named.
func (c *Checker) check(ctx context.Context, id [32]byte, hexID string, fresh bool, q url.Values) ([]Server, error) {
	port, err := strconv.Atoi(q.Get("port"))
	if err != nil || port < 1 || port > 65535 {
		return nil, badRequest("port is a port, 1 to 65535")
	}
	var ips []net.IP
	seen := map[string]bool{}
	for _, a := range q["addr"] {
		ip := net.ParseIP(a)
		if ip == nil {
			return nil, badRequest(fmt.Sprintf("addr %q is not an IP address", a))
		}
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		if !seen[ip.String()] {
			seen[ip.String()] = true
			ips = append(ips, ip)
		}
	}
	if len(ips) == 0 {
		return nil, badRequest("addr names at least one address")
	}
	if len(ips) > c.MaxAddrs {
		return nil, badRequest(fmt.Sprintf("at most %d addresses a request (check.max_addrs)", c.MaxAddrs))
	}
	p, err := c.prepare(ctx, id, hexID, fresh)
	if err != nil {
		return nil, err
	}
	out := make([]Server, len(ips))
	errs := make([]error, len(ips))
	var wg sync.WaitGroup
	for i, ip := range ips {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hp := net.JoinHostPort(ip.String(), strconv.Itoa(port))
			srv := Server{Address: ip.String(), Port: port, URL: "http://" + hp}
			out[i], errs[i] = c.judge(ctx, "check "+hexID+" "+hp, fresh, func() (Server, error) {
				return c.challenge(ctx, p, srv, ip, "")
			})
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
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
func (c *Checker) advertised(ctx context.Context, id [32]byte, hexID string, fresh bool, _ url.Values) ([]Server, error) {
	p, err := c.prepare(ctx, id, hexID, fresh)
	if err != nil {
		return nil, err
	}
	ads, err := c.ads(ctx, id, hexID)
	if err != nil {
		return nil, err
	}
	var targets []target
	for _, ad := range ads {
		u, err := url.Parse(ad.URL)
		if err != nil || u.Hostname() == "" {
			continue
		}
		port, _ := strconv.Atoi(u.Port())
		if port == 0 {
			port = map[string]int{"http": 80, "https": 443}[u.Scheme]
		}
		var ips []net.IP
		if ip := net.ParseIP(u.Hostname()); ip != nil {
			ips = []net.IP{ip}
		} else {
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			addrs, err := c.Resolve(rctx, u.Hostname())
			cancel()
			if err != nil || len(addrs) == 0 {
				c.Logf("bweb check: site %s: advertised %s does not resolve: %v", hexID, ad.URL, err)
				continue
			}
			seen := map[string]bool{}
			for _, a := range addrs {
				if ip := net.ParseIP(a); ip != nil && !seen[ip.String()] {
					seen[ip.String()] = true
					ips = append(ips, ip)
				}
			}
			sort.Slice(ips, func(i, j int) bool { return bytes.Compare(ips[i].To16(), ips[j].To16()) < 0 })
		}
		for _, ip := range ips {
			if v4 := ip.To4(); v4 != nil {
				ip = v4
			}
			targets = append(targets, target{url: ad.URL, ip: ip, port: port})
		}
	}
	out := make([]Server, len(targets))
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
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
			out[i], errs[i] = c.judge(ctx, "advertised "+hexID+" "+t.url+" "+hp, fresh, func() (Server, error) {
				return c.challenge(ctx, p, srv, t.ip, t.url)
			})
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return out, nil
}

// judge is a verdict for key: the one kept, unless fresh or past its time;
// the one being made, if another request is making it; or a new one.
func (c *Checker) judge(ctx context.Context, key string, fresh bool, do func() (Server, error)) (Server, error) {
	c.mu.Lock()
	if v, ok := c.cache[key]; ok && !fresh && c.Now().Sub(v.at) < c.CacheTTL {
		c.mu.Unlock()
		c.Metrics.cacheHit()
		return v.srv, nil
	}
	if f := c.flights[key]; f != nil {
		c.mu.Unlock()
		select {
		case <-f.done:
			return f.srv, f.err
		case <-ctx.Done():
			return Server{}, unjudged("%v", ctx.Err())
		}
	}
	f := &flight{done: make(chan struct{})}
	c.flights[key] = f
	c.mu.Unlock()
	f.srv, f.err = do()
	c.mu.Lock()
	delete(c.flights, key)
	if f.err == nil {
		c.cache[key] = verdict{f.srv, c.Now()}
	}
	c.mu.Unlock()
	close(f.done)
	return f.srv, f.err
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
// itself.
func (c *Checker) challenge(ctx context.Context, p *prepared, srv Server, ip net.IP, pin string) (Server, error) {
	srv.Checked = c.Now().UTC().Format(time.RFC3339)
	if !c.allowed(ip) {
		srv.Reason = fmt.Sprintf("the address %s is loopback, private, link-local or reserved, and no range in check.private allows it", ip)
		c.Metrics.check("refused", 0)
		return srv, nil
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
	ch, err := p.challenge(ctx, kind, c.Samples, c.FirstByte, set)
	if err != nil {
		return srv, err
	}
	select {
	case c.slots <- struct{}{}:
	default:
		waited := c.Now()
		select {
		case c.slots <- struct{}{}:
			c.Metrics.slotWait(c.Now().Sub(waited))
		case <-ctx.Done():
			return srv, unjudged("waiting for a challenge slot: %v", ctx.Err())
		}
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
		return srv, unjudged("challenging %s: %v", srv.Address, err)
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
	return srv, nil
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
// fresh.
func (c *Checker) prepare(ctx context.Context, id [32]byte, hexID string, fresh bool) (*prepared, error) {
	st := c.touch(id, hexID, "")
	st.prepMu.Lock()
	defer st.prepMu.Unlock()
	if p := st.prep; p != nil && !fresh && c.Now().Sub(p.at) < c.CacheTTL {
		return p, nil
	}
	rec, txid, err := c.site(ctx, id, hexID)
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
	c.touch(id, hexID, web.SiteBucket(rec))
	if c.Ref == nil {
		return nil, unjudged("no store to read the site's content from")
	}
	st.prep = &prepared{site: rec, txid: txid, at: c.Now(), ref: &memoRef{Reference: c.Ref, pages: map[string]memoPage{}},
		chs: map[string]*challenge.Challenge{}}
	return st.prep, nil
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
	set(ch)
	if err := ch.Prepare(ctx); err != nil {
		return nil, unjudged("%v", err)
	}
	p.chs[kind] = ch
	return ch, nil
}

// touch notes a request about a site and keeps its ask current: the
// site's topic from the first request, the bucket's once its record is
// read (bucket non-empty).
func (c *Checker) touch(id [32]byte, hexID, bucket string) *siteState {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.sites[hexID]
	if st == nil {
		st = &siteState{id: id}
		c.sites[hexID] = st
	}
	st.used = c.Now()
	if c.AskTTL <= 0 || c.Engine == "" {
		return st
	}
	if bucket == "" && st.settings != nil {
		return st // the bucket, once known, is kept
	}
	settings := web.TopicSettings(id, bucket)
	key := fmt.Sprint(settings)
	if key == st.asked {
		return st
	}
	if st.stop != nil {
		st.stop()
	} else {
		st.askedAt = c.Now()
	}
	actx, stop := context.WithCancel(c.base)
	st.settings, st.asked, st.stop = settings, key, stop
	st.stopped = c.Keep(actx, &engineask.Asker{URL: c.Engine, ID: "bweb-check-" + hexID, TTL: c.AskTTL, Settings: settings, Logf: c.Logf}, st.stopped)
	c.topicsLocked()
	return st
}

// site is the site's latest token the engine answers that proves itself:
// mined under the checker's headers, a site token, of this site. The
// engine is the node's own, but the checker holds it to the chain as the
// race does.
func (c *Checker) site(ctx context.Context, id [32]byte, hexID string) (*siterec.Site, string, error) {
	outs, err := c.Lookup(ctx, map[string]string{"kind": "site", "site": hexID})
	if err != nil {
		return nil, "", unjudged("the engine, asked for the site's record: %v", err)
	}
	var best *siterec.Site
	var txid string
	for _, o := range outs {
		tx, err := transaction.NewTransactionFromBEEF(o.Beef)
		if err != nil {
			continue
		}
		if ok, err := chaintoken.MinedCheck(ctx, tx, c.Headers); err != nil {
			return nil, "", unjudged("the headers, asked about site token %s: %v", tx.TxID(), err)
		} else if !ok {
			c.Logf("bweb check: site %s: token %s has no proof that holds; passed over", hexID, tx.TxID())
			continue
		}
		rec, vout, err := siterec.ReadSite(tx)
		if err != nil || uint32(vout) != o.OutputIndex || rec.Site != id { //nolint:gosec // an output index
			continue
		}
		if best == nil || rec.Seq > best.Seq {
			best, txid = rec, tx.TxID().String()
		}
	}
	if best == nil {
		return nil, "", errUnknown
	}
	return best, txid, nil
}

// ads are the site's live advertisements that prove themselves (mined
// under the checker's headers, well formed, signed by their host, for the
// site, not expired), one a host: the one that expires last, as the race
// keeps them. In host order.
func (c *Checker) ads(ctx context.Context, id [32]byte, hexID string) ([]*siterec.Advertisement, error) {
	outs, err := c.Lookup(ctx, map[string]string{"kind": "ads", "site": hexID})
	if err != nil {
		return nil, unjudged("the engine, asked for the site's advertisements: %v", err)
	}
	now := uint64(c.Now().Unix()) //nolint:gosec // a clock after 1970
	byHost := map[string]*siterec.Advertisement{}
	for _, o := range outs {
		tx, err := transaction.NewTransactionFromBEEF(o.Beef)
		if err != nil {
			continue
		}
		if ok, err := chaintoken.MinedCheck(ctx, tx, c.Headers); err != nil {
			return nil, unjudged("the headers, asked about advertisement %s: %v", tx.TxID(), err)
		} else if !ok {
			c.Logf("bweb check: site %s: advertisement %s has no proof that holds; passed over", hexID, tx.TxID())
			continue
		}
		ad, err := siterec.ReadAd(tx, o.OutputIndex)
		if err != nil || ad.Site != id || ad.Expiry <= now {
			continue
		}
		h := hex.EncodeToString(ad.Host)
		if cur := byHost[h]; cur == nil || ad.Expiry > cur.Expiry {
			byHost[h] = ad
		}
	}
	hosts := make([]string, 0, len(byHost))
	for h := range byHost {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	out := make([]*siterec.Advertisement, len(hosts))
	for i, h := range hosts {
		out[i] = byHost[h]
	}
	return out, nil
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
