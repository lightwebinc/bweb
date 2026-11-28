package web

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/lightwebinc/bweb/internal/abuse"
)

// OperatorPath answers who runs this node and where to report abuse;
// ReportPath takes reports (POST).
const (
	OperatorPath = "/.well-known/bweb/operator"
	ReportPath   = "/.well-known/bweb/report"
)

// OperatorConfig is the operator's abuse desk: a contact and a policy every
// reader and reporter can find, reports taken at ReportPath and kept under
// Dir, the reporters whose reports apply at once, and the key that signs
// each decision in Dir/actions.log. It needs deny_file: a refusal is an
// entry there.
type OperatorConfig struct {
	Contact    string   `json:"contact"`              // the abuse contact: an address or a URL
	Policy     string   `json:"policy,omitempty"`     // the policy URL, linked from every refusal
	Dir        string   `json:"dir"`                  // reports (queue/, done/) and actions.log
	KeyFile    string   `json:"key_file"`             // the operator's key, 64 hex digits (bweb abuse keygen)
	Recognized []string `json:"recognized,omitempty"` // reporter keys whose reports are applied at once
	PerMinute  int      `json:"reports_per_minute,omitempty"`
	MaxQueue   int      `json:"max_queue,omitempty"` // reports waiting from reporters not recognized (default 1,000)
	// TrustedProxies are the front servers (addresses or CIDRs) whose
	// X-Forwarded-For names the reporter's address for the per-address
	// bound. Any other request is bounded by its own address, and the
	// header is never read from it.
	TrustedProxies []string `json:"trusted_proxies,omitempty"`
}

func (o *OperatorConfig) check(denyFile string) error {
	if o.Contact == "" || o.Dir == "" || o.KeyFile == "" {
		return errors.New("operator: contact, dir and key_file are required")
	}
	if denyFile == "" {
		return errors.New("operator: needs deny_file, where a refusal is written")
	}
	for _, k := range o.Recognized {
		if b, err := hex.DecodeString(k); err != nil || len(b) != 33 || strings.ToLower(k) != k {
			return fmt.Errorf("operator.recognized: %q is not a key in 66 lower-case hex digits", k)
		}
	}
	if o.PerMinute == 0 {
		o.PerMinute = 10
	}
	if o.PerMinute < 1 {
		return errors.New("operator: reports_per_minute is at least 1")
	}
	if o.MaxQueue < 0 {
		return errors.New("operator: max_queue is at least 0")
	}
	if _, err := parseNets(o.TrustedProxies); err != nil {
		return err
	}
	return nil
}

// parseNets reads addresses and CIDRs.
func parseNets(list []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range list {
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("operator.trusted_proxies: %q is not an address or a CIDR", s)
		}
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

// LoadKey reads a key file: 64 hex digits.
func LoadKey(path string) (*ec.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	k, err := ec.PrivateKeyFromHex(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, fmt.Errorf("%s: not a key in 64 hex digits", path)
	}
	return k, nil
}

// Operator serves the operator routes.
type Operator struct {
	Desk    *abuse.Desk
	Contact string
	Policy  string
	limit   *AddrLimit
	proxies []netip.Prefix
}

// NewOperator opens the desk c names, with the deny list at denyFile.
func NewOperator(c *OperatorConfig, denyFile string) (*Operator, error) {
	key, err := LoadKey(c.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("operator: %w", err)
	}
	rec := map[string]bool{}
	for _, k := range c.Recognized {
		rec[k] = true
	}
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return nil, err
	}
	proxies, err := parseNets(c.TrustedProxies)
	if err != nil {
		return nil, err
	}
	return &Operator{Desk: &abuse.Desk{Dir: c.Dir, DenyFile: denyFile, Key: key, Recognized: rec, Policy: c.Policy, MaxQueue: c.MaxQueue},
		Contact: c.Contact, Policy: c.Policy, limit: NewAddrLimit(c.PerMinute), proxies: proxies}, nil
}

// route answers the operator paths; false for any other path.
func (o *Operator) route(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case OperatorPath:
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]string{"contact": o.Contact, "policy": o.Policy, "report": ReportPath,
			"operator_key": hex.EncodeToString(o.Desk.Key.PubKey().Compressed())})
		return true
	case ReportPath:
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "POST a report", http.StatusMethodNotAllowed)
			return true
		}
		if !o.limit.Take(o.clientAddr(r)) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "too many reports from this address", http.StatusTooManyRequests)
			return true
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, abuse.MaxReport+1))
		if err != nil {
			http.Error(w, "unreadable", http.StatusBadRequest)
			return true
		}
		status, id, err := o.Desk.Take(raw)
		w.Header().Set("Content-Type", "application/json")
		if errors.Is(err, abuse.ErrQueueFull) {
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return true
		}
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return true
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"status": status, "id": id})
		return true
	}
	return false
}

// clientAddr is the reporter's address: the connection's, or, when the
// connection is from a trusted front server, the right-most address of
// X-Forwarded-For that is not itself a trusted proxy.
func (o *Operator) clientAddr(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		h = r.RemoteAddr
	}
	if !o.trusted(h) {
		return h
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		a := strings.TrimSpace(hops[i])
		if a == "" {
			continue
		}
		if !o.trusted(a) {
			return a
		}
	}
	return h
}

func (o *Operator) trusted(addr string) bool {
	a, err := netip.ParseAddr(addr)
	if err != nil {
		return false
	}
	a = a.Unmap()
	for _, p := range o.proxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// AddrLimit bounds requests per remote address per minute.
type AddrLimit struct {
	mu   sync.Mutex
	per  int
	seen map[string]*window
}

type window struct {
	start time.Time
	n     int
}

// NewAddrLimit bounds requests to per a minute from each address.
func NewAddrLimit(per int) *AddrLimit { return &AddrLimit{per: per, seen: map[string]*window{}} }

// Take counts a request from addr, and reports whether it is within the
// bound.
func (p *AddrLimit) Take(addr string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if len(p.seen) > 10000 {
		// Past windows only: a busy address keeps its count.
		for a, w := range p.seen {
			if now.Sub(w.start) > time.Minute {
				delete(p.seen, a)
			}
		}
	}
	w := p.seen[addr]
	if w == nil || now.Sub(w.start) > time.Minute {
		w = &window{start: now}
		p.seen[addr] = w
	}
	if w.n >= p.per {
		return false
	}
	w.n++
	return true
}
