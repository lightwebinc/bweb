package web

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/lightwebinc/bcommon/chaincfg"
)

// CheckConfig is the loopback checker's settings (bweb check,
// docs/check.md). It reads a site's record and advertisements from the
// node's engine (engine.url), the site's content from the bstore
// gateway's S3 face (store.endpoint), and proves both against its own
// header source.
type CheckConfig struct {
	// Listen is the checker's address: a loopback address and a port.
	Listen string `json:"listen,omitempty"`
	// TokenFile, when set, holds a bearer token every request must carry.
	TokenFile string `json:"token_file,omitempty"`
	// CacheSeconds is how long a verdict stands (default and at most 60).
	CacheSeconds int `json:"cache_seconds,omitempty"`
	// MaxChecks bounds the challenges run at once (default 8), MaxAddrs
	// the addresses one request names (default 16), and MaxServers the
	// entries one advertised answer challenges (default 64).
	MaxChecks  int `json:"max_checks,omitempty"`
	MaxAddrs   int `json:"max_addrs,omitempty"`
	MaxServers int `json:"max_servers,omitempty"`
	// Samples is the reads in one challenge (default 3: the directory
	// path, an absent key and one drawn key); FirstByteMS the bound on
	// each read's first byte (default 2000).
	Samples     int `json:"samples,omitempty"`
	FirstByteMS int `json:"first_byte_ms,omitempty"`
	// Private are address ranges (CIDR) a challenge may dial although
	// they are loopback, private, link-local or reserved. None by default.
	Private []string `json:"private,omitempty"`
	// Network and Headers name the header source every proof is checked
	// against, as the host block's keys: an empty Headers is
	// woc:<network>.
	Network string `json:"network,omitempty"`
	Headers string `json:"headers,omitempty"`

	token   string
	private []*net.IPNet
}

// Token is the bearer token read from TokenFile, or empty.
func (k CheckConfig) Token() string { return k.token }

// PrivateNets are the Private ranges, parsed.
func (k CheckConfig) PrivateNets() []*net.IPNet { return k.private }

// HeadersSpec is the header source in force.
func (k CheckConfig) HeadersSpec() (string, error) {
	return chaincfg.Spec{Network: k.Network, Headers: k.Headers}.HeadersSpec()
}

// LoopbackAddr reports whether addr is a loopback address and a port, as
// the checker's listen must be: an IP literal, never a name or an empty
// host (which is every address).
func LoopbackAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%q is not an address and a port", addr)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%q is not a loopback address: the checker answers its own node only (127.0.0.1 or [::1])", addr)
	}
	if port == "" {
		return fmt.Errorf("%q names no port", addr)
	}
	return nil
}

// sameListen reports whether two listen addresses take the same address
// and port once resolved: the same port, and the same address or either
// one every address (an empty or unspecified host).
func sameListen(a, b string) bool {
	ra, errA := net.ResolveTCPAddr("tcp", a)
	rb, errB := net.ResolveTCPAddr("tcp", b)
	if errA != nil || errB != nil {
		return a == b
	}
	if ra.Port != rb.Port {
		return false
	}
	every := func(ip net.IP) bool { return ip == nil || ip.IsUnspecified() }
	return every(ra.IP) || every(rb.IP) || ra.IP.Equal(rb.IP)
}

// checkCheck checks the check block. With no listen, it must be empty.
func (c *Config) checkCheck() error {
	k := &c.Check
	if k.Listen == "" {
		if k.TokenFile != "" || k.CacheSeconds != 0 || k.MaxChecks != 0 || k.MaxAddrs != 0 || k.MaxServers != 0 || k.Samples != 0 ||
			k.FirstByteMS != 0 || len(k.Private) != 0 || k.Network != "" || k.Headers != "" {
			return errors.New("check: listen is required with any other check setting")
		}
		return nil
	}
	if err := LoopbackAddr(k.Listen); err != nil {
		return fmt.Errorf("check: listen: %w", err)
	}
	for name, a := range map[string]string{"listen": c.Listen, "metrics_listen": c.MetricsListen, "pprof_listen": c.PprofListen} {
		if a != "" && sameListen(a, k.Listen) {
			return fmt.Errorf("check.listen and %s (%s) take the same address and port", name, a)
		}
	}
	if k.TokenFile != "" {
		b, err := os.ReadFile(k.TokenFile)
		if err != nil {
			return fmt.Errorf("check: %w", err)
		}
		if k.token = strings.TrimSpace(string(b)); k.token == "" {
			return fmt.Errorf("check: token_file %s is empty", k.TokenFile)
		}
	}
	for _, b := range []struct {
		v         *int
		d, lo, hi int
		name      string
	}{
		{&k.CacheSeconds, 60, 1, 60, "cache_seconds"},
		{&k.MaxChecks, 8, 1, 256, "max_checks"},
		{&k.MaxAddrs, 16, 1, 256, "max_addrs"},
		{&k.MaxServers, 64, 1, 1024, "max_servers"},
		{&k.Samples, 3, 1, 64, "samples"},
		{&k.FirstByteMS, 2000, 1, 60000, "first_byte_ms"},
	} {
		if *b.v == 0 {
			*b.v = b.d
		}
		if *b.v < b.lo || *b.v > b.hi {
			return fmt.Errorf("check: %s is from %d to %d", b.name, b.lo, b.hi)
		}
	}
	k.private = nil
	for _, r := range k.Private {
		_, n, err := net.ParseCIDR(r)
		if err != nil {
			return fmt.Errorf("check: private: %q is not a CIDR range", r)
		}
		k.private = append(k.private, n)
	}
	if _, err := k.HeadersSpec(); err != nil {
		return fmt.Errorf("check: %w", err)
	}
	if u, err := url.Parse(c.Engine.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("check: engine.url must be the node's engine, where a site's record and advertisements are read")
	}
	if c.Store.Endpoint == "" {
		return errors.New("check: the checker reads a site's content from the bstore gateway's S3 face: the store block needs endpoint, access_key and a secret")
	}
	if c.Engine.AskTTLSeconds == 0 {
		c.Engine.AskTTLSeconds = 600
	}
	if c.Engine.AskTTLSeconds < 10 || c.Engine.AskTTLSeconds > 7*24*3600 {
		return errors.New("engine: ask_ttl_seconds is from 10 to 604800 (a week)")
	}
	return nil
}
