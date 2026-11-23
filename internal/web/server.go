package web

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"path"
	"strings"
)

// Server answers readers.
type Server struct {
	sites map[string]*Site // by host
	store Store
	deny  *Deny
	logf  func(string, ...any)
}

// NewServer is a server for the sites of c, reading from store.
func NewServer(c *Config, store Store, deny *Deny) *Server {
	s := &Server{sites: map[string]*Site{}, store: store, deny: deny, logf: log.Printf}
	for i := range c.Sites {
		for _, h := range c.Sites[i].Hosts {
			s.sites[h] = &c.Sites[i]
		}
	}
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	site := s.sites[hostOf(r.Host)]
	if site == nil || !site.Public {
		http.Error(w, "no such site", http.StatusNotFound)
		return
	}
	s.deny.refresh()
	if s.deny.Has("site", site.ID) {
		unavailable(w)
		return
	}
	// The path is taken as sent, cleaned: no dot segments reach the store.
	p := r.URL.Path
	if p == "" || p[0] != '/' {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}
	dir := strings.HasSuffix(p, "/")
	p = path.Clean(p)
	key := strings.TrimPrefix(p, "/")
	if dir || key == "" {
		if key != "" {
			key += "/"
		}
		key += site.Index
	}
	head := r.Method == http.MethodHead
	a, err := s.store.Read(r.Context(), site.Bucket, key, head, r.Header)
	if err != nil {
		s.fail(w, err)
		return
	}
	if a.Status == http.StatusNotFound {
		a.Body.Close()
		// A path that names a directory without its slash is sent to it.
		if !dir && key != "" {
			if d, err := s.store.Read(r.Context(), site.Bucket, key+"/"+site.Index, true, nil); err == nil {
				d.Body.Close()
				if d.Status == http.StatusOK {
					target := p + "/"
					if r.URL.RawQuery != "" {
						target += "?" + r.URL.RawQuery
					}
					http.Redirect(w, r, target, http.StatusMovedPermanently)
					return
				}
			}
		}
		s.notFound(w, r.Context(), site, head)
		return
	}
	defer a.Body.Close()
	if s.denied(a) {
		unavailable(w)
		return
	}
	s.send(w, site, "/"+key, a, a.Status, head)
}

// denied reports whether the object an answer carries is on the deny list,
// by its closure root or by its content hash (the ETag).
func (s *Server) denied(a *Answer) bool {
	return s.deny.Has("root", a.Root) || s.deny.Has("sha256", strings.Trim(a.Header.Get("Etag"), `"`))
}

// notFound answers 404 with the site's error document, when it has one.
func (s *Server) notFound(w http.ResponseWriter, ctx context.Context, site *Site, head bool) {
	if site.Error != "" {
		if a, err := s.store.Read(ctx, site.Bucket, site.Error, head, nil); err == nil {
			defer a.Body.Close()
			if a.Status == http.StatusOK && !s.denied(a) {
				// The error document is not the thing asked for: it carries
				// no validator a cache could pin to the missing path.
				a.Header.Del("Etag")
				a.Header.Del("Last-Modified")
				a.Header.Del("Accept-Ranges")
				s.send(w, site, "/"+site.Error, a, http.StatusNotFound, head)
				return
			}
		}
	}
	http.Error(w, "not found", http.StatusNotFound)
}

// send writes an answer: the store's headers, then the site's rules for
// the path, then the body.
func (s *Server) send(w http.ResponseWriter, site *Site, p string, a *Answer, status int, head bool) {
	h := w.Header()
	for name, v := range a.Header {
		h[name] = v
	}
	set := map[string]bool{}
	for _, r := range site.Headers {
		if !strings.HasPrefix(p, r.Prefix) || !strings.HasSuffix(p, r.Suffix) {
			continue
		}
		for name, v := range r.Set {
			if c := http.CanonicalHeaderKey(name); !set[c] {
				set[c] = true
				h.Set(c, v)
			}
		}
	}
	w.WriteHeader(status)
	if head || status == http.StatusNotModified {
		return
	}
	if _, err := io.Copy(w, a.Body); err != nil {
		s.logf("bweb: %s%s: the answer was cut short: %v", site.ID, p, err)
	}
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	s.logf("bweb: %v", err)
	w.Header().Set("Retry-After", "5")
	http.Error(w, "the store did not answer", http.StatusServiceUnavailable)
}

func unavailable(w http.ResponseWriter) {
	http.Error(w, "unavailable", http.StatusUnavailableForLegalReasons)
}

// hostOf is a Host header without its port, lower case.
func hostOf(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}
