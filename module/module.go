// Package module is bweb's overlay module, against bcommon's engine-neutral
// contract: tm_bweb_<site> for each site BWEB_SITES names, and ls_bweb for
// all of them. A Go overlay host mounts it as it mounts bstore's.
//
// | Variable                  | Meaning                                                         |
// | BWEB_SITES                | site ids, lower-case hex, comma separated: the topics mounted   |
// | BWEB_HEADERS_URL          | a native header source proofs are checked against; else         |
// |                           | OVERLAY_CHAIN_TRACKER_URL when it is an http or https URL        |
// | BWEB_MAX_BEEF             | the BEEF bound, at least 262144 (the default)                    |
// | BWEB_ASSET_URL            | optional: a node's asset API, the chain source a replay reads a |
// |                           | site's chain tree from (replay.go)                               |
// | BWEB_CHAIN                | optional, in its place: woc:main or woc:test, with BWEB_WOC_KEY  |
package module

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"

	"github.com/lightwebinc/bcommon/headers"
	bmodule "github.com/lightwebinc/bcommon/module"
	"github.com/lightwebinc/bcommon/nodeapi"
	"github.com/lightwebinc/bcommon/replay"

	"github.com/lightwebinc/bweb/siterec"
)

// Name is the module's name, as a host's module list names it.
const Name = "bweb"

// MaxSites bounds BWEB_SITES: each site is a topic.
const MaxSites = 4096

// Build is the version the host logs; a binary sets it.
var Build = "unversioned"

// ErrNoSubmission is a host that hands the manager a parsed BEEF without
// the submission's bytes (bcommon module.WithSubmission).
var ErrNoSubmission = errors.New("bweb: the host did not hand the manager the submission's bytes (bcommon module.WithSubmission)")

// Config is the module's configuration.
type Config struct {
	Sites      [][32]byte
	HeadersURL string
	MaxBEEF    int
	// AssetURL, or Chain ("main" or "test", WhatsOnChain) with WocKey, is
	// the chain source a replay reads a site's chain tree from; none when
	// both are empty.
	AssetURL, Chain, WocKey string
}

// chainView is the configured chain source of a replay (the parent of a
// site's first token, its chain tree, which no host keeps): the node's
// asset API (BWEB_ASSET_URL), else WhatsOnChain (BWEB_CHAIN), else none.
func chainView(c *Config) (replay.TreeSource, error) {
	switch {
	case c.AssetURL != "":
		return &nodeapi.Asset{Base: c.AssetURL, Client: &http.Client{Timeout: 30 * time.Second}}, nil
	case c.Chain != "":
		woc, err := nodeapi.NewWoC(c.Chain, c.WocKey)
		if err != nil {
			return nil, fmt.Errorf("BWEB_CHAIN: %w", err)
		}
		return woc, nil
	}
	return nil, nil
}

// ParseConfig reads the configuration from getenv.
func ParseConfig(getenv func(string) string) (*Config, error) {
	c := &Config{MaxBEEF: siterec.DefaultMaxBEEF}
	seen := map[[32]byte]bool{}
	for _, f := range strings.Split(getenv("BWEB_SITES"), ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		site, ok := siterec.ParseSiteID(f)
		if !ok {
			return nil, fmt.Errorf("BWEB_SITES: %q is not a site id, 64 lower-case hex digits", f)
		}
		if !seen[site] {
			seen[site] = true
			c.Sites = append(c.Sites, site)
		}
	}
	if len(c.Sites) > MaxSites {
		return nil, fmt.Errorf("BWEB_SITES: %d sites, at most %d", len(c.Sites), MaxSites)
	}
	sort.Slice(c.Sites, func(i, j int) bool { return string(c.Sites[i][:]) < string(c.Sites[j][:]) })
	src, err := headers.ModuleSource(getenv, "BWEB_HEADERS_URL")
	if err != nil {
		return nil, err
	}
	c.HeadersURL = src
	if v := strings.TrimSpace(getenv("BWEB_MAX_BEEF")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < siterec.DefaultMaxBEEF {
			return nil, fmt.Errorf("BWEB_MAX_BEEF: %q is not a whole number of at least %d", v, siterec.DefaultMaxBEEF)
		}
		c.MaxBEEF = n
	}
	if v := strings.TrimSpace(getenv("BWEB_ASSET_URL")); v != "" {
		if !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") || strings.ContainsAny(v, " \t") {
			return nil, fmt.Errorf("BWEB_ASSET_URL: %q is not an http(s) URL", v)
		}
		c.AssetURL = v
	}
	if v := strings.TrimSpace(getenv("BWEB_CHAIN")); v != "" {
		if v != "woc:main" && v != "woc:test" {
			return nil, fmt.Errorf("BWEB_CHAIN: %q is woc:main or woc:test", v)
		}
		if c.AssetURL != "" {
			return nil, errors.New("BWEB_CHAIN and BWEB_ASSET_URL are both set; keep one")
		}
		c.Chain = strings.TrimPrefix(v, "woc:")
		c.WocKey = strings.TrimSpace(getenv("BWEB_WOC_KEY"))
	}
	return c, nil
}

// CheckNoSync refuses OVERLAY_SYNC_PEERS naming a bweb topic: a site token
// is admitted only with its parent, which synchronizing unspent outputs
// does not carry, so a node takes a site's records as they are published
// (by interest), never by sync.
func CheckNoSync(raw string) error {
	for _, entry := range strings.Split(raw, ";") {
		t := strings.TrimSpace(strings.SplitN(entry, "=", 2)[0])
		if strings.HasPrefix(t, siterec.TopicPrefix) {
			return fmt.Errorf("OVERLAY_SYNC_PEERS names %s: a bweb topic is never synchronized as unspent outputs", t)
		}
	}
	return nil
}

// Mounted is the module for one configuration.
type Mounted struct {
	Module bmodule.Module
	LS     *Service
	config *Config
}

// Mount builds the module for c. hdrs replaces the configured header
// source and now the clock, for tests.
func Mount(host bmodule.Host, c *Config, hdrs chaintracker.ChainTracker, now func() time.Time) (*Mounted, error) {
	m := host.Metrics()
	for _, k := range siterec.Kinds {
		m.Preset("bweb_admitted_total", map[string]string{"kind": string(k)})
	}
	for _, r := range siterec.Reasons() {
		m.Preset("bweb_refused_total", map[string]string{"reason": r})
	}
	for _, k := range Kinds {
		m.Preset("bweb_lookups_total", map[string]string{"kind": k})
	}
	headersLine := c.HeadersURL
	if hdrs == nil {
		hdrs = headers.New(c.HeadersURL)
	} else {
		headersLine = "supplied"
	}
	ls := NewService(host, now)
	ls.Tip = hdrs.CurrentHeight
	ls.headers, ls.maxBEEF = hdrs, c.MaxBEEF
	src, err := chainView(c)
	if err != nil {
		return nil, err
	}
	if src != nil {
		ls.Trees = src
	}
	for _, site := range c.Sites {
		t := siterec.Topic(site)
		if other, dup := ls.topics[t]; dup {
			// A topic carries 224 bits of the id: two sites sharing one are
			// a collision someone worked for, and neither can be told apart.
			return nil, fmt.Errorf("bweb: sites %x and %x share the topic %s; neither is mounted", other, site, t)
		}
		ls.topics[t] = site
	}
	m.Gauge("bweb_sites", func() float64 { return float64(ls.Sites()) })
	for _, claim := range []siterec.Claim{siterec.ClaimSite, siterec.ClaimTerms, siterec.ClaimHosting, siterec.ClaimAd, siterec.ClaimOutcome} {
		claim := claim
		m.Gauge("bweb_rows_"+strings.ReplaceAll(string(claim), "-", "_"), func() float64 { return float64(ls.Counts()[claim]) })
	}
	topics := map[string]bmodule.TopicManager{}
	for _, site := range c.Sites {
		t := siterec.Topic(site)
		tm, err := NewTopicManager(site, host, hdrs, c.MaxBEEF)
		if err != nil {
			return nil, err
		}
		topics[t] = tm
	}
	host.Log("bweb module mounted", map[string]any{"sites": len(c.Sites), "lookup": siterec.LookupService, "headers": headersLine,
		"max_beef": c.MaxBEEF, "replay_chain_source": ls.Trees != nil, "build": Build})
	return &Mounted{Module: bmodule.Module{Topics: topics, Lookups: map[string]bmodule.LookupService{siterec.LookupService: ls}}, LS: ls, config: c}, nil
}

// Start runs the module's background work until ctx ends: none yet.
func (m *Mounted) Start(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

// New is the factory a host calls: the configuration from getenv, checked
// against OVERLAY_SYNC_PEERS.
func New(host bmodule.Host, getenv func(string) string) (*Mounted, error) {
	if getenv == nil {
		return nil, errors.New("bweb: no environment")
	}
	if err := CheckNoSync(getenv("OVERLAY_SYNC_PEERS")); err != nil {
		return nil, err
	}
	c, err := ParseConfig(getenv)
	if err != nil {
		return nil, err
	}
	return Mount(host, c, nil, nil)
}
