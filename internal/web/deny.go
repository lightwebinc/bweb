package web

import (
	"bufio"
	"os"
	"strings"
	"sync"
	"time"
)

// Deny is what a server refuses to serve: a site by its identifier, an
// object by its closure root, an object by its content hash. One entry a
// line, "site:<id>", "root:<hex>" or "sha256:<hex>"; blank lines and lines
// starting with # are skipped. The file is read again when it changes.
type Deny struct {
	path string
	mu   sync.RWMutex
	set  map[string]bool
	at   time.Time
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
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	set := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.ToLower(strings.TrimSpace(sc.Text()))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		set[line] = true
	}
	if err := sc.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	d.set, d.at = set, info.ModTime()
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
	return d.set[kind+":"+strings.ToLower(value)]
}
