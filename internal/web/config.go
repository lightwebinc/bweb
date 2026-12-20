// Package web is the bweb server: a read-only HTTP face over sites kept in
// bstore buckets. It answers GET and HEAD for anyone, takes each site's
// behavior from that site's settings, and reads through a Store.
package web

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/lightwebinc/bcommon/chaincfg"
	"github.com/lightwebinc/bcommon/feepolicy"
	"github.com/lightwebinc/borg/borgrec"
	"github.com/lightwebinc/borg/hostclient"
	"github.com/lightwebinc/bweb/internal/borgread"

	"github.com/lightwebinc/bweb/siterec"
)

// Config is the server's configuration file.
type Config struct {
	// Listen is the address the server answers on. A web server the
	// operator already runs sits in front of it and supplies TLS.
	Listen string `json:"listen"`
	// Store names where objects are read from.
	Store StoreConfig `json:"store"`
	// MetricsListen is an address the server's metrics are served on
	// (/metrics, Prometheus form); PprofListen one for Go's profiles
	// (/debug/pprof). Loopback or a private address: neither is for
	// readers. Optional.
	MetricsListen string `json:"metrics_listen,omitempty"`
	PprofListen   string `json:"pprof_listen,omitempty"`
	// DenyFile is a list of what this server refuses to serve, one entry a
	// line (see Deny). Optional.
	DenyFile string `json:"deny_file,omitempty"`
	// Operator is the abuse desk: a contact, signed reports taken at
	// /.well-known/bweb/report, recognized reporters applied at once, and a
	// signed log of every decision. Needs DenyFile.
	Operator *OperatorConfig `json:"operator,omitempty"`
	// Engine names the node's own overlay engine, where a site's record is
	// read from. Required when a site names no bucket.
	Engine EngineConfig `json:"engine,omitzero"`
	// Host is the node's own wallet and its view of the chain, for what a
	// host publishes itself: its serving advertisements. Optional; a node
	// without it serves and advertises nothing.
	Host HostConfig `json:"host,omitzero"`
	// Publisher is a site owner's side: the wallet that pays for a site's
	// tokens and the engines they are submitted to (bweb site). A node
	// that only serves has none.
	Publisher PublisherConfig `json:"publisher,omitzero"`
	// Check is the loopback checker, bweb check (docs/check.md): it
	// answers whether servers serve a site, for a renderer on the same
	// node. A node that runs no checker has none.
	Check CheckConfig `json:"check,omitzero"`
	// Sites are the sites served. A site that names a bucket takes its
	// settings from this file. A site that names none is read from its
	// record (docs/spec.md section 2): its id is the site id, 64 lower-case
	// hex digits, and everything but hosts comes from the record.
	Sites []Site `json:"sites"`
}

// HostConfig is a host's wallet and chain settings. The chain keys are
// bstore's (bstore docs/provider.md, chaincfg): the same keys mean the
// same thing.
type HostConfig struct {
	// Data is the directory that holds the wallet (bweb init) and the
	// host's state. Mode 0700; it holds a private key.
	Data string `json:"data,omitempty"`
	// HostID is this host's identity for the data directory's lease, for a
	// host with no lasting identity of its own (a container): a value that
	// stays the same across restarts. Empty uses what the system reports.
	HostID string `json:"host_id,omitempty"`
	// TakeLease moves the data directory's lease to this host: set from
	// the -take-lease flag only, never from the file.
	TakeLease bool `json:"-"`
	// HostIDFile is the configuration file HostID was read from: empty
	// when there is none, or when -host-id set it.
	HostIDFile string `json:"-"`
	// Network is main, test or regtest.
	Network string `json:"network,omitempty"`
	// Chain is the chain view (woc:main, woc:test, asset:URL); empty is
	// woc:<network>. Settle is the settlement leg (arcade:URL, arc:URL,
	// rpc:URL); empty is the network's public arcade. Headers is the
	// header source; empty is woc:<network>. A regtest chain names all
	// three.
	Chain   string `json:"chain,omitempty"`
	Settle  string `json:"settle,omitempty"`
	Headers string `json:"headers,omitempty"`
	// ArcadeKey is the bearer token of an arcade or ARC leg; RPCUser and
	// RPCPassFile authenticate an rpc: leg.
	ArcadeKey   string `json:"arcade_key,omitempty"`
	RPCUser     string `json:"rpc_user,omitempty"`
	RPCPassFile string `json:"rpc_pass_file,omitempty"`
	// Fee is the miner fee policy, bstore's fee block; absent is 100
	// satoshis per 1,000 bytes.
	Fee *feepolicy.Config `json:"fee,omitempty"`

	// URL is where this node serves, as readers and auditors reach it: a
	// scheme, a host and optionally a port, nothing else. Set, the node
	// advertises the record sites it serves (docs/spec.md section 4);
	// empty, it advertises nothing.
	URL string `json:"url,omitempty"`
	// Location is the node's IATA metro code, Country its ISO 3166-1
	// alpha-2 code and Subdivision its ISO 3166-2 code (optional).
	Location    string `json:"location,omitempty"`
	Country     string `json:"country,omitempty"`
	Subdivision string `json:"subdivision,omitempty"`
	// Advertise says which served sites are advertised: "terms" (the
	// default), those with hosting terms open; "always", every one.
	Advertise string `json:"advertise,omitempty"`
	// TermSeconds is how long an advertisement lasts (default 86400, at
	// least 600). RenewBeforeSeconds is how long before its expiry it is
	// renewed (default a quarter of the term).
	TermSeconds        int `json:"term_seconds,omitempty"`
	RenewBeforeSeconds int `json:"renew_before_seconds,omitempty"`
	// Terms are what this node asks to serve a site for one term:
	// published at TermsPath, and, with Advertise "terms", applied: a
	// site is advertised only while an open race of its owner meets them.
	Terms *TermsConfig `json:"terms,omitempty"`

	rpcPass string
}

// TermsConfig is a node's own hosting terms (docs/spec.md section 7).
type TermsConfig struct {
	// Minimum is the least, in satoshis, a race's lowest paid rank must
	// get for one term.
	Minimum uint64 `json:"minimum,omitempty"`
	// PerGiBDay is satoshis for each GiB of the site and each day of the
	// term: the price grows with both. Zero prices by Minimum alone.
	PerGiBDay uint64 `json:"per_gib_day,omitempty"`
	// LargestSite is the most bytes a site served may hold; zero is no
	// bound.
	LargestSite uint64 `json:"largest_site_bytes,omitempty"`
	// MinDepth is how many blocks deep a race's terms must be before the
	// node advertises for them: 1, the default, is mined; at most 1,008.
	MinDepth uint32 `json:"min_depth,omitempty"`
}

// MaxTermsDepth bounds TermsConfig.MinDepth: a week of blocks.
const MaxTermsDepth = 1008

// Spec is the chain settings as bstore's chaincfg reads them.
func (h HostConfig) Spec() chaincfg.Spec {
	return chaincfg.Spec{Network: h.Network, Chain: h.Chain, Settle: h.Settle, Headers: h.Headers,
		ArcadeKey: h.ArcadeKey, RPCUser: h.RPCUser, RPCPass: h.rpcPass, RPCID: "bweb", Fee: h.Fee}
}

func (h *HostConfig) check() error {
	if h.Data == "" {
		if h.Network != "" || h.Chain != "" || h.Settle != "" || h.Headers != "" || h.ArcadeKey != "" || h.RPCUser != "" || h.RPCPassFile != "" || h.Fee != nil || h.HostID != "" {
			return errors.New("host: data is required with any other host setting")
		}
		return nil
	}
	if h.RPCPassFile != "" {
		b, err := os.ReadFile(h.RPCPassFile)
		if err != nil {
			return fmt.Errorf("host: %w", err)
		}
		h.rpcPass = strings.TrimSpace(string(b))
	}
	if err := h.Spec().Check(); err != nil {
		return fmt.Errorf("host: %w", err)
	}
	if h.URL == "" {
		if h.Location != "" || h.Country != "" || h.Subdivision != "" || h.Advertise != "" || h.TermSeconds != 0 || h.RenewBeforeSeconds != 0 || h.Terms != nil {
			return errors.New("host: url is required with the advertisement settings")
		}
		return nil
	}
	if t := h.Terms; t != nil {
		if t.MinDepth == 0 {
			t.MinDepth = 1
		}
		if t.MinDepth > MaxTermsDepth {
			return fmt.Errorf("host.terms: min_depth is 1 to %d", MaxTermsDepth)
		}
	}
	if h.Advertise == "" {
		h.Advertise = "terms"
	}
	if h.Advertise != "terms" && h.Advertise != "always" {
		return errors.New(`host: advertise is "terms" or "always"`)
	}
	if h.TermSeconds == 0 {
		h.TermSeconds = 86400
	}
	if h.RenewBeforeSeconds == 0 {
		h.RenewBeforeSeconds = h.TermSeconds / 4
	}
	if h.TermSeconds < 600 || h.TermSeconds > 366*86400 || h.RenewBeforeSeconds < 60 || h.RenewBeforeSeconds >= h.TermSeconds {
		return errors.New("host: term_seconds is from 600 to a year, and renew_before_seconds from 60 to less than the term")
	}
	// The fields as an advertisement carries them: refused here, not at
	// the first mint.
	_, anyKey := ec.PrivateKeyFromBytes([]byte{2}) // any key but the anyone key
	probe := siterec.Advertisement{Host: anyKey.Compressed(), URL: h.URL, Location: h.Location, Country: h.Country, Subdivision: h.Subdivision, Expiry: 1}
	if _, err := probe.Encode(); err != nil {
		return fmt.Errorf("host: url, location, country or subdivision: %w", err)
	}
	return nil
}

// PublisherConfig is a site owner's wallet, chain settings and engines.
// The wallet and chain keys are HostConfig's; the advertisement keys are
// not a publisher's and are refused.
type PublisherConfig struct {
	HostConfig
	// IdentityFile is the bucket owner's identity: a site's key is its
	// bucket owner's key. Empty, the identity is the one bweb init made
	// under data. The coin is kept under data either way, apart from the
	// owner's bstore wallet.
	IdentityFile string `json:"identity_file,omitempty"`
	// Engines are the overlay engines a site's tokens and a race's
	// records are submitted to, and that a race asks for the servers
	// advertising a site: every one of them, since a server publishes its
	// advertisement at its own engine.
	Engines []string `json:"engines,omitempty"`
	// ChallengePrivate lets a race challenge a server whose advertised
	// address is loopback, private or link-local. Off (the default), such
	// an address fails its challenge unread: an advertisement is anyone's,
	// and its URL must not point the publisher's client at its own
	// network.
	ChallengePrivate bool `json:"challenge_private,omitempty"`
	// Org is the borg organization whose permission bweb/write/<site> lets
	// a delegate's entries in a site's bucket be applied (bweb site
	// anchor). Delegates are their keys, named as writers of the bucket
	// (bstore anchor -add-writer). Bstore is the bstore command (default
	// "bstore") and BstoreHome the owner's bstore home it anchors from.
	Org        *OrgConfig `json:"org,omitempty"`
	Delegates  []string   `json:"delegates,omitempty"`
	Bstore     string     `json:"bstore,omitempty"`
	BstoreHome string     `json:"bstore_home,omitempty"`
}

// OrgConfig names a borg organization: its hall, its origin (the 36-byte
// outpoint its chain began on, 72 hex digits) and the hosts its records are
// read from, two or more independent ones.
type OrgConfig struct {
	Hall   string   `json:"hall"`
	Origin string   `json:"origin"`
	Hosts  []string `json:"hosts"`
}

// OriginBytes is the organization's origin.
func (o *OrgConfig) OriginBytes() ([36]byte, error) {
	var out [36]byte
	b, err := hex.DecodeString(o.Origin)
	if err != nil || len(b) != len(out) {
		return out, errors.New("publisher.org: origin is the organization's origin, 72 hex digits")
	}
	copy(out[:], b)
	return out, nil
}

func (o *OrgConfig) check() error {
	if o.Hall == "" || len(o.Hosts) == 0 {
		return errors.New("publisher.org: hall and hosts are required")
	}
	if _, err := o.OriginBytes(); err != nil {
		return err
	}
	if err := borgrec.CheckHall(o.Hall); err != nil {
		return fmt.Errorf("publisher.org: hall %q: %w", o.Hall, err)
	}
	// Two or more independent hosts: one could withhold a revocation
	// unseen (borg hostclient counts a host once by its normalized URL).
	if _, err := hostclient.Clients(o.Hosts, hostclient.Options{}); err != nil {
		return fmt.Errorf("publisher.org: %w", err)
	}
	for _, h := range o.Hosts {
		if u, err := url.Parse(h); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("publisher.org: host %q is not an http URL", h)
		}
	}
	return nil
}

func (p *PublisherConfig) check() error {
	if p.Org != nil {
		if err := p.Org.check(); err != nil {
			return err
		}
	}
	seenD := map[string]bool{}
	for _, d := range p.Delegates {
		if b, err := hex.DecodeString(d); err != nil || len(b) != 33 || strings.ToLower(d) != d {
			return fmt.Errorf("publisher.delegates: %q is not a key in 66 lower-case hex digits", d)
		}
		if seenD[d] {
			return fmt.Errorf("publisher.delegates: %s is named twice", d)
		}
		seenD[d] = true
	}
	if p.Data == "" {
		if p.IdentityFile != "" || len(p.Engines) != 0 || p.ChallengePrivate {
			return errors.New("publisher: data is required with any other publisher setting")
		}
		return p.HostConfig.check()
	}
	if p.URL != "" || p.Location != "" || p.Country != "" || p.Subdivision != "" || p.Advertise != "" || p.TermSeconds != 0 || p.RenewBeforeSeconds != 0 {
		return errors.New("publisher: url, location, country, subdivision, advertise and the term settings are a host's")
	}
	if err := p.HostConfig.check(); err != nil {
		return fmt.Errorf("publisher: %w", err)
	}
	if len(p.Engines) == 0 {
		return errors.New("publisher: engines names at least one overlay engine")
	}
	for _, e := range p.Engines {
		if u, err := url.Parse(e); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("publisher: engine %q is not an http or https URL", e)
		}
	}
	return nil
}

// EngineConfig names the overlay engine on the same host.
type EngineConfig struct {
	// URL is the engine's base URL, such as http://127.0.0.1:8280.
	URL string `json:"url,omitempty"`
	// Submit is where the node's own records (its advertisements) are
	// published: empty for the engine at URL, or an overlay bridge's
	// facade, which hands them to its engine and carries them on the plane
	// to every engine that takes the site's topic, so a race client or a
	// renderer asking any of them finds this node. Lookups still go to URL.
	Submit string `json:"submit,omitempty"`
	// RefreshMS is how often each site's record is read again (default
	// 2000): how soon a new token's settings are served.
	RefreshMS int `json:"refresh_ms,omitempty"`
	// AskTopics has the server ask the engine to carry each record site's
	// topics (POST /admin/topics, engines with topics on demand): the
	// site's own topic and, once its record names the bucket, the bucket's
	// two. Off, the engine's own settings must name them.
	AskTopics bool `json:"ask_topics,omitempty"`
	// AskTTLSeconds is an ask's lifetime (default 600); it is asked again
	// at half of it. An engine refuses one above its own bound.
	AskTTLSeconds int `json:"ask_ttl_seconds,omitempty"`
}

// StoreConfig names the node's bstore gateway: one running in this process
// (Gateway), or the S3 endpoint of one beside it (Endpoint and its key).
type StoreConfig struct {
	// Gateway is the path of a bstore gateway configuration (bstore
	// docs/s3.md). The gateway then runs inside bweb, which reads it by a
	// call: no S3 endpoint, access key or secret is given, and no
	// `bstore s3d run` is started for it.
	Gateway string `json:"gateway,omitempty"`
	// GatewayS3 also serves that gateway's S3 face at its own `listen`,
	// for other clients of the node's store.
	GatewayS3 bool `json:"gateway_s3,omitempty"`
	// HostID is this host's identity for the leases of that gateway's
	// identities (bstore 0.48, bcommon homelock), for a host with no
	// lasting identity of its own (a container): what `bstore s3d run`
	// takes from BSTORE_HOST_ID. Empty is host.host_id, and with that empty
	// too what the system reports.
	HostID string `json:"host_id,omitempty"`
	// TakeLease moves those leases to this host: set from the -take-lease
	// flag only, never from the file.
	TakeLease  bool   `json:"-"`
	Endpoint   string `json:"endpoint,omitempty"` // http://127.0.0.1:9000
	Region     string `json:"region"`
	AccessKey  string `json:"access_key"`
	Secret     string `json:"secret,omitempty"`
	SecretFile string `json:"secret_file,omitempty"`
	// MaxReads bounds the reads in flight to the store (default 24). A
	// gateway sheds reads past its own bound (bstore's limits.reads, 32 by
	// default); staying under it turns a burst into a short wait here
	// instead of refusals there.
	MaxReads int `json:"max_reads,omitempty"`
	// ReadWaitMS is how long a read waits for a slot before it is refused
	// with 503 (default 2000).
	ReadWaitMS int `json:"read_wait_ms,omitempty"`
}

// Site is one site's settings: the S3 website configuration, with the
// names it answers to and the bucket it reads.
type Site struct {
	ID string `json:"id"` // the site identifier; the site id in hex when read from its record
	// Hosts are the names it answers to, lower case, no port. For a site
	// read from its record they are optional: given, they are the names
	// this node binds to the site, whatever the record claims; omitted,
	// the record's names are used.
	Hosts  []string `json:"hosts,omitempty"`
	Bucket string   `json:"bucket,omitempty"` // the bucket's S3 name; empty to read the site from its record
	Owner  string   `json:"-"`                // the owner's key, hex, from the site's record (deny list owner: entries)
	Index  string   `json:"index"`            // the index document suffix, "index.html"
	Error  string   `json:"error"`            // the error document key, "404.html"; optional
	Public bool     `json:"public"`           // only a public site is served
	// Headers are response headers set by path, first match of each name
	// wins, in order.
	Headers []HeaderRule `json:"headers,omitempty"`
	// Record is the site record it was read from, or nil for a site the
	// configuration sets: a version 2 record's name hashes and redirect
	// rules are read from it.
	Record *siterec.Site `json:"-"`
	// Claimed is a site whose names are its record's claim, not names the
	// configuration binds.
	Claimed bool `json:"-"`
}

// HeaderRule sets response headers on paths with a prefix and a suffix
// (either may be empty).
type HeaderRule struct {
	Prefix string            `json:"prefix,omitempty"`
	Suffix string            `json:"suffix,omitempty"`
	Set    map[string]string `json:"set"`
}

// LoadConfig reads and checks a configuration file.
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, h := range []*HostConfig{&c.Host, &c.Publisher.HostConfig} {
		if h.HostID != "" {
			h.HostIDFile = path
		}
	}
	if c.Store.SecretFile != "" {
		b, err := os.ReadFile(c.Store.SecretFile)
		if err != nil {
			return nil, err
		}
		c.Store.Secret = strings.TrimSpace(string(b))
	}
	return &c, c.check()
}

func (c *Config) check() error {
	if c.Operator != nil {
		if err := c.Operator.check(c.DenyFile); err != nil {
			return err
		}
	}
	if c.Engine.Submit != "" {
		if u, err := url.Parse(c.Engine.Submit); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("engine.submit is an http or https URL: an engine or an overlay bridge's facade")
		}
	}
	if c.Listen == "" && c.Check.Listen == "" {
		return errors.New("listen is required")
	}
	side := map[string]string{"listen": c.Listen}
	for name, addr := range map[string]string{"metrics_listen": c.MetricsListen, "pprof_listen": c.PprofListen} {
		if addr == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(addr); err != nil {
			return fmt.Errorf("%s: %q is not an address and a port", name, addr)
		}
		for other, a := range side {
			if a == addr {
				return fmt.Errorf("%s and %s are the same address", name, other)
			}
		}
		side[name] = addr
	}
	if c.Store.Gateway != "" {
		if c.Store.Endpoint != "" || c.Store.AccessKey != "" || c.Store.Secret != "" {
			return errors.New("store: gateway runs the gateway in this process; endpoint, access_key and the secret belong to a gateway beside it, give one or the other")
		}
		if c.Store.HostID == "" {
			c.Store.HostID = c.Host.HostID
		}
	} else {
		if c.Store.GatewayS3 {
			return errors.New("store: gateway_s3 needs gateway")
		}
		if c.Store.HostID != "" {
			return errors.New("store: host_id needs gateway: it names this host to the leases of a gateway in this process")
		}
		if c.Store.Endpoint == "" || c.Store.AccessKey == "" || c.Store.Secret == "" {
			return errors.New("store: gateway, or endpoint, access_key and a secret, is required")
		}
	}
	if c.Store.Region == "" {
		c.Store.Region = "us-east-1"
	}
	if c.Store.MaxReads == 0 {
		c.Store.MaxReads = 24
	}
	if c.Store.ReadWaitMS == 0 {
		c.Store.ReadWaitMS = 2000
	}
	if c.Store.MaxReads < 0 || c.Store.ReadWaitMS < 0 {
		return errors.New("store: max_reads and read_wait_ms are not negative")
	}
	if err := c.Host.check(); err != nil {
		return err
	}
	if err := c.Publisher.check(); err != nil {
		return err
	}
	// A borg organization is read through the host's chain view: its
	// header source must serve header fields, and its spend backend must
	// report the block each "unspent" is as of.
	if c.Publisher.Org != nil && c.Host.Data != "" {
		if err := borgread.CheckSpec(c.Host.Spec()); err != nil {
			return fmt.Errorf("publisher.org: host: %w", err)
		}
	}
	if err := c.checkCheck(); err != nil {
		return err
	}
	if c.Publisher.Data != "" && c.Host.Data != "" && filepath.Clean(c.Publisher.Data) == filepath.Clean(c.Host.Data) {
		return errors.New("publisher.data and host.data are the same directory: a publisher's coin and a host's are kept apart, each under its own key")
	}
	if c.Host.URL != "" {
		if u, err := url.Parse(c.Engine.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("host.url is set: engine.url must be the node's engine, where an advertisement is published")
		}
	}
	seen := map[string]string{}
	ids := map[string]bool{}
	for i := range c.Sites {
		s := &c.Sites[i]
		if ids[s.ID] && s.ID != "" {
			return fmt.Errorf("site %s is named twice", s.ID)
		}
		ids[s.ID] = true
		if s.Bucket == "" {
			if err := c.checkRecordSite(s); err != nil {
				return err
			}
		} else if s.ID == "" || len(s.Hosts) == 0 {
			return fmt.Errorf("site %d: id, bucket and at least one host are required", i)
		}
		if s.Index == "" && s.Bucket != "" {
			s.Index = "index.html"
		}
		if strings.Contains(s.Index, "/") {
			return fmt.Errorf("site %s: index is a file name, not a path", s.ID)
		}
		for j, h := range s.Hosts {
			h = strings.ToLower(h)
			if other, ok := seen[h]; ok {
				return fmt.Errorf("host %s is named by sites %s and %s", h, other, s.ID)
			}
			seen[h] = s.ID
			s.Hosts[j] = h
		}
		for _, r := range s.Headers {
			for name := range r.Set {
				if !settable(name) {
					return fmt.Errorf("site %s: header %s may not be set by a rule", s.ID, name)
				}
			}
		}
	}
	return nil
}

// checkRecordSite checks a site that is read from its record.
func (c *Config) checkRecordSite(s *Site) error {
	if _, ok := siteID(s.ID); !ok {
		return fmt.Errorf("site %q: a site with no bucket is read from its record, and its id is the site id, 64 lower-case hex digits", s.ID)
	}
	if s.Hosts != nil && len(s.Hosts) == 0 {
		return fmt.Errorf("site %s: hosts is empty; omit it to use the record's names", s.ID)
	}
	if s.Index != "" || s.Error != "" || s.Public || len(s.Headers) != 0 {
		return fmt.Errorf("site %s: index, error, public and headers come from the site's record; set them only with a bucket", s.ID)
	}
	u, err := url.Parse(c.Engine.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("site %s is read from its record: engine.url must be the node's engine, an http URL", s.ID)
	}
	if c.Engine.RefreshMS == 0 {
		c.Engine.RefreshMS = 2000
	}
	if c.Engine.RefreshMS < 100 {
		return errors.New("engine: refresh_ms is at least 100")
	}
	if c.Engine.AskTTLSeconds == 0 {
		c.Engine.AskTTLSeconds = 600
	}
	if c.Engine.AskTTLSeconds < 10 || c.Engine.AskTTLSeconds > 7*24*3600 {
		return errors.New("engine: ask_ttl_seconds is from 10 to 604800 (a week)")
	}
	return nil
}

// siteID reads a site id in lower-case hex.
func siteID(s string) (id [32]byte, ok bool) {
	if len(s) != 64 || strings.ToLower(s) != s {
		return id, false
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return id, false
	}
	copy(id[:], b)
	return id, true
}

// settable reports whether a header rule may set name: never the headers
// that describe the bytes themselves.
func settable(name string) bool {
	switch strings.ToLower(name) {
	case "content-length", "content-range", "etag", "accept-ranges", "transfer-encoding", "connection", "date":
		return false
	}
	return name != ""
}
