// Package web is the bweb server: a read-only HTTP face over sites kept in
// bstore buckets. It answers GET and HEAD for anyone, takes each site's
// behavior from that site's settings, and reads through a Store.
package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Config is the server's configuration file.
type Config struct {
	// Listen is the address the server answers on. A web server the
	// operator already runs sits in front of it and supplies TLS.
	Listen string `json:"listen"`
	// Store names where objects are read from.
	Store StoreConfig `json:"store"`
	// DenyFile is a list of what this server refuses to serve, one entry a
	// line (see Deny). Optional.
	DenyFile string `json:"deny_file,omitempty"`
	// Sites are the sites served. Until a site's settings are read from its
	// own record, this file stands in for them.
	Sites []Site `json:"sites"`
}

// StoreConfig names an S3 endpoint: the node's bstore gateway.
type StoreConfig struct {
	Endpoint   string `json:"endpoint"` // http://127.0.0.1:9000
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
	ID     string   `json:"id"`     // the site identifier
	Hosts  []string `json:"hosts"`  // the names it answers to, lower case, no port
	Bucket string   `json:"bucket"` // the bucket's S3 name
	Index  string   `json:"index"`  // the index document suffix, "index.html"
	Error  string   `json:"error"`  // the error document key, "404.html"; optional
	Public bool     `json:"public"` // only a public site is served
	// Headers are response headers set by path, first match of each name
	// wins, in order.
	Headers []HeaderRule `json:"headers,omitempty"`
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
	if c.Listen == "" {
		return errors.New("listen is required")
	}
	if c.Store.Endpoint == "" || c.Store.AccessKey == "" || c.Store.Secret == "" {
		return errors.New("store: endpoint, access_key and a secret are required")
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
	seen := map[string]string{}
	for i := range c.Sites {
		s := &c.Sites[i]
		if s.ID == "" || s.Bucket == "" || len(s.Hosts) == 0 {
			return fmt.Errorf("site %d: id, bucket and at least one host are required", i)
		}
		if s.Index == "" {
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

// settable reports whether a header rule may set name: never the headers
// that describe the bytes themselves.
func settable(name string) bool {
	switch strings.ToLower(name) {
	case "content-length", "content-range", "etag", "accept-ranges", "transfer-encoding", "connection", "date":
		return false
	}
	return name != ""
}
