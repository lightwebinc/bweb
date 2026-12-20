package web

import (
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/lightwebinc/bweb/siterec"
)

// MaxObserveBody is the most of an answer's body Observe keeps (the
// manifest's bytes).
const MaxObserveBody = 64 << 10

// Observed is what a reader should observe for one path of a site at a
// name, as this release's server answers it from the record and the store.
type Observed struct {
	Path   string `json:"path"`
	Status int    `json:"status"`
	ETag   string `json:"etag"`
	// Headers are exactly the headers the site record decides: its header
	// rules' names that the answer carries, and Content-Type, lower case.
	Headers  map[string]string `json:"headers"`
	Location string            `json:"location"`
	body     []byte
}

// Body is the answer's body, at most MaxObserveBody bytes.
func (o *Observed) Body() []byte { return o.body }

// Observe computes the answers a reader should observe for rec at name, for
// each path, with the server's own code: the record's site (its header and
// redirect rules) served from store, with no deny list and no front. It
// never fetches a server. A path's answer from a store that failed is an
// error.
func Observe(ctx context.Context, store Store, rec *siterec.Site, name string, paths []string) ([]Observed, error) {
	site, err := fromRecord(hex.EncodeToString(rec.Site[:]), rec)
	if err != nil {
		return nil, err
	}
	site.Hosts = []string{strings.ToLower(strings.TrimSuffix(name, "."))}
	site.Public = true
	deny, err := OpenDeny("")
	if err != nil {
		return nil, err
	}
	s := &Server{store: store, deny: deny, logf: func(string, ...any) {}}
	s.SetSites([]*Site{site})
	decided := map[string]bool{"content-type": true}
	for _, r := range rec.Headers {
		for _, h := range r.Set {
			decided[strings.ToLower(h.Name)] = true
		}
	}
	out := make([]Observed, 0, len(paths))
	for _, p := range paths {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://"+site.Hosts[0]+p, nil)
		w := httptest.NewRecorder()
		s.serve(w, req)
		if w.Code == http.StatusBadGateway || w.Code == http.StatusServiceUnavailable || w.Code == http.StatusGatewayTimeout {
			return nil, &storeFailed{p, w.Code}
		}
		o := Observed{Path: p, Status: w.Code, ETag: w.Header().Get("ETag"), Location: w.Header().Get("Location"), Headers: map[string]string{}}
		for k, v := range w.Header() {
			if lk := strings.ToLower(k); decided[lk] {
				o.Headers[lk] = strings.Join(v, ", ")
			}
		}
		o.body, _ = io.ReadAll(io.LimitReader(w.Body, MaxObserveBody))
		out = append(out, o)
	}
	return out, nil
}

type storeFailed struct {
	path string
	code int
}

func (e *storeFailed) Error() string {
	return "the store did not answer " + e.path + " (" + http.StatusText(e.code) + ")"
}
