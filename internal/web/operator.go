package web

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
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
	return nil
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
	limit   *perAddr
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
	return &Operator{Desk: &abuse.Desk{Dir: c.Dir, DenyFile: denyFile, Key: key, Recognized: rec, Policy: c.Policy},
		Contact: c.Contact, Policy: c.Policy, limit: &perAddr{per: c.PerMinute, seen: map[string]*window{}}}, nil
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
		if !o.limit.take(clientAddr(r)) {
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

// clientAddr is the request's remote address without its port.
func clientAddr(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

// perAddr bounds reports per remote address per minute.
type perAddr struct {
	mu   sync.Mutex
	per  int
	seen map[string]*window
}

type window struct {
	start time.Time
	n     int
}

func (p *perAddr) take(addr string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if len(p.seen) > 10000 {
		p.seen = map[string]*window{}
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
