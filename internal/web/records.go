package web

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/lookup"
	"github.com/lightwebinc/bstore/storerec"

	"github.com/lightwebinc/bweb/siterec"
)

// Records keeps the server's sites current with their records: for each
// site the configuration names without a bucket, it asks the node's own
// overlay engine (ls_bweb) for the site's latest token and serves the
// settings that token carries.
//
// The engine admitted the token against the chain's headers, and it is the
// node's own, asked over loopback: Records checks that the token is the
// site's (its id, its owner's lock and signature) and does not check the
// proof again.
//
// A site with no token (not yet arrived, or closed) is not served. An
// engine that does not answer changes nothing: the last settings read
// stand, so an engine restart does not take a site down.
type Records struct {
	srv     *Server
	engine  string
	refresh time.Duration
	static  []*Site
	watched []*watched
	ask     func(ctx context.Context, site string) ([]lookup.Output, error)
	logf    func(string, ...any)
}

// watched is one site read from its record.
type watched struct {
	id    [32]byte
	hex   string
	hosts []string // the names the configuration binds, or none for the record's
	site  *Site    // the settings served now, or nil
	state string   // the last outcome logged
}

// NewRecords watches the record sites of c for srv. It returns nil when c
// names none.
func NewRecords(c *Config, srv *Server) *Records {
	r := &Records{srv: srv, engine: c.Engine.URL, refresh: time.Duration(c.Engine.RefreshMS) * time.Millisecond, logf: srv.logf}
	for i := range c.Sites {
		s := &c.Sites[i]
		if s.Bucket != "" {
			r.static = append(r.static, s)
			continue
		}
		id, _ := siteID(s.ID)
		r.watched = append(r.watched, &watched{id: id, hex: s.ID, hosts: s.Hosts})
	}
	if len(r.watched) == 0 {
		return nil
	}
	r.ask = r.lookup
	return r
}

// Sites are the ids of the sites read from their records, in hex.
func (r *Records) Sites() []string {
	out := make([]string, len(r.watched))
	for i, w := range r.watched {
		out[i] = w.hex
	}
	return out
}

// Run reads every site's record at once and again every refresh interval,
// until ctx is done.
func (r *Records) Run(ctx context.Context) {
	t := time.NewTicker(r.refresh)
	defer t.Stop()
	for {
		r.Poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Poll reads every site's record once and serves what it found.
func (r *Records) Poll(ctx context.Context) {
	type result struct {
		site *Site
		seq  uint64
		err  error
	}
	// Asked together: an engine that hangs costs one timeout a cycle, not
	// one a site.
	results := make([]result, len(r.watched))
	var wg sync.WaitGroup
	for i, w := range r.watched {
		wg.Add(1)
		go func() {
			defer wg.Done()
			site, seq, err := r.read(ctx, w)
			results[i] = result{site, seq, err}
		}()
	}
	wg.Wait()
	for i, w := range r.watched {
		site, seq, err := results[i].site, results[i].seq, results[i].err
		state := "served"
		switch {
		case err != nil:
			// The last settings stand.
			state = "the engine did not answer: " + err.Error()
		case site == nil:
			w.site, state = nil, "no token: not served"
		default:
			w.site = site
			state = fmt.Sprintf("served at seq %d from bucket %s, public %t", seq, site.Bucket, site.Public)
		}
		if state != w.state && ctx.Err() == nil {
			r.logf("bweb: site %s: %s", w.hex, state)
		}
		w.state = state
	}
	r.publish()
}

// publish hands the server the configured sites, then the record sites. A
// name the configuration binds wins over a name a record claims; a name
// two records claim and nobody binds is served by neither, because a name
// in a record is a claim, not ownership.
func (r *Records) publish() {
	bound := map[string]bool{}
	for _, s := range r.static {
		for _, h := range s.Hosts {
			bound[h] = true
		}
	}
	// A name the file binds is bound whether or not its site has a token:
	// it never passes to a record that claims it meanwhile.
	for _, w := range r.watched {
		for _, h := range w.hosts {
			bound[h] = true
		}
	}
	claims := map[string]int{}
	for _, w := range r.watched {
		if w.site == nil || len(w.hosts) > 0 {
			continue
		}
		for _, h := range w.site.Hosts {
			claims[h]++
		}
	}
	sites := append([]*Site(nil), r.static...)
	for _, w := range r.watched {
		if w.site == nil {
			continue
		}
		s := *w.site
		if len(w.hosts) > 0 {
			s.Hosts = w.hosts
		} else {
			var hosts []string
			for _, h := range s.Hosts {
				if !bound[h] && claims[h] == 1 {
					hosts = append(hosts, h)
				}
			}
			s.Hosts = hosts
		}
		sites = append(sites, &s)
	}
	r.srv.SetSites(sites)
}

// read asks the engine for a site's latest token and reads its settings.
// No token is (nil, 0, nil).
func (r *Records) read(ctx context.Context, w *watched) (*Site, uint64, error) {
	outs, err := r.ask(ctx, w.hex)
	if err != nil {
		return nil, 0, err
	}
	var best *siterec.Site
	for _, o := range outs {
		tx, err := transaction.NewTransactionFromBEEF(o.Beef)
		if err != nil {
			return nil, 0, fmt.Errorf("the engine's answer is not a BEEF: %w", err)
		}
		rec, vout, err := siterec.ReadSite(tx)
		if err != nil {
			return nil, 0, fmt.Errorf("the engine's answer is not a site token: %w", err)
		}
		if uint32(vout) != o.OutputIndex || rec.Site != w.id { //nolint:gosec // an output index
			return nil, 0, errors.New("the engine answered another site's token")
		}
		if best == nil || rec.Seq > best.Seq {
			best = rec
		}
	}
	if best == nil {
		return nil, 0, nil
	}
	site, err := fromRecord(w.hex, best)
	return site, best.Seq, err
}

// fromRecord is the settings a site record carries. The bucket is read
// under its S3 name, as the node's gateway serves it (bstore's rule).
func fromRecord(id string, rec *siterec.Site) (*Site, error) {
	bucket, ok := storerec.S3Name(rec.Bucket)
	if !ok {
		return nil, fmt.Errorf("the record's bucket %s has no S3 name", rec.Bucket)
	}
	s := &Site{ID: id, Hosts: append([]string(nil), rec.Hosts...), Bucket: bucket, Index: rec.Index, Error: rec.Error, Public: rec.Public}
	sort.Strings(s.Hosts)
	for _, rule := range rec.Headers {
		set := map[string]string{}
		for _, h := range rule.Set {
			if settable(h.Name) {
				set[h.Name] = h.Value
			}
		}
		s.Headers = append(s.Headers, HeaderRule{Prefix: rule.Prefix, Suffix: rule.Suffix, Set: set})
	}
	return s, nil
}

// lookup asks the engine's ls_bweb for a site's latest token.
func (r *Records) lookup(ctx context.Context, site string) ([]lookup.Output, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	answers, err := lookup.Query(ctx, nil, r.engine, lookup.Question{Service: siterec.LookupService, Query: map[string]string{"kind": "site", "site": site}})
	if err != nil {
		return nil, err
	}
	if len(answers) == 0 {
		return nil, errors.New("no answer")
	}
	return answers[0].Answer.Outputs, nil
}
