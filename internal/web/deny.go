package web

import (
	"bufio"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lightwebinc/bweb/internal/abuse"
)

// Deny is what a server refuses to serve: a site by its identifier, every
// site of an owner key, a host name, an object by its closure root or by
// its content hash. One entry a line, "site:<id>", "owner:<key>",
// "host:<name>", "root:<hex>" or "sha256:<hex>", or any of them hashed,
// "h:<SHA-256 of the entry>", so a list of the worst content can be shared
// without being a directory of it. Blank lines and anything after a # are
// skipped. The file is read again when it changes.
type Deny struct {
	path   string
	mu     sync.RWMutex
	set    map[string]bool
	hashed bool // the list has h: entries: each check also hashes
	at     time.Time
}

// OpenDeny reads a deny list; an empty path is a list that denies nothing.
func OpenDeny(path string) (*Deny, error) {
	d := &Deny{path: path, set: map[string]bool{}}
	if path == "" {
		return d, nil
	}
	return d, d.load()
}

func (d *Deny) load() error {
	f, err := os.Open(d.path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	set := map[string]bool{}
	hashed := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "#")
		line = strings.ToLower(strings.TrimSpace(line))
		if line == "" {
			continue
		}
		set[line] = true
		hashed = hashed || strings.HasPrefix(line, "h:")
	}
	if err := sc.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	d.set, d.hashed, d.at = set, hashed, info.ModTime()
	d.mu.Unlock()
	return nil
}

// refresh loads the file again when its time changed. A file that cannot
// be read leaves the last list in force: a deny list never fails open.
func (d *Deny) refresh() {
	if d.path == "" {
		return
	}
	info, err := os.Stat(d.path)
	if err != nil {
		return
	}
	d.mu.RLock()
	same := info.ModTime().Equal(d.at)
	d.mu.RUnlock()
	if !same {
		_ = d.load()
	}
}

// Has reports whether kind:value is denied.
func (d *Deny) Has(kind, value string) bool {
	if value == "" {
		return false
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.set[kind+":"+strings.ToLower(value)] {
		return true
	}
	return d.hashed && d.set[abuse.Hashed(kind, value)]
}

// Refuses reports what of a site a request reaches is on the list, before
// the store is asked: the site, its owner, or the name it was asked by.
// It answers the kind that matched, or "".
func (d *Deny) Refuses(site *Site, host string) string {
	switch {
	case d.Has("site", site.ID):
		return "site"
	case d.Has("owner", site.Owner):
		return "owner"
	case d.Has("host", host):
		return "host"
	}
	return ""
}
