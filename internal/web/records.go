package web

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/lightwebinc/bcommon/engineask"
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
	// askTTL is the lifetime of a topic ask, or 0 not to ask. keep starts
	// what keeps an ask alive until its context ends, once the ask it
	// replaces (after, nil for none) has stopped; it closes what it
	// returns when it has stopped itself.
	askTTL time.Duration
	keep   func(ctx context.Context, a *engineask.Asker, after <-chan struct{}) <-chan struct{}

	// served is the sites served now, for Served; publish replaces it.
	servedMu sync.Mutex
	served   []string
	buckets  map[string]string // the S3 name of each served site's bucket

	// AddBucket, when set, makes the node's store serve a bucket a site's
	// record names (its identifier, owner and id, as hex): sites on
	// demand, with no configuration change and no restart. Each bucket is
	// added once; one that fails is tried again at the next poll, and the
	// site is not served until it is added.
	AddBucket func(bucket, owner, id string) error
	added     map[string]bool
}

// askSettle is how long after a replacing ask the ask is sent once more:
// past the 10 s an ask of the replaced one, already on its way when it was
// stopped, could still take to reach the engine and put the old settings
// back.
const askSettle = 12 * time.Second

// KeepAsking keeps a's ask alive until ctx ends, once the ask it replaces
// (after, nil for none) has stopped: the new ask is sent, sent once more
// askSettle later, and then kept by a.Run. It closes what it returns when
// it has stopped.
func KeepAsking(ctx context.Context, a *engineask.Asker, after <-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if after != nil {
			<-after
			if a.Ask(ctx) == nil {
				t := time.NewTimer(askSettle)
				select {
				case <-ctx.Done():
					t.Stop()
					return
				case <-t.C:
				}
			}
		}
		a.Run(ctx)
	}()
	return done
}

// watched is one site read from its record.
type watched struct {
	id    [32]byte
	hex   string
	hosts []string // the names the configuration binds, or none for the record's
	site  *Site    // the settings served now, or nil
	state string   // the last outcome logged
	// bucket is the record's bucket as the engine's settings name it,
	// "<name>:<owner>:<id>", or "" before a record is read. It outlives a
	// closed site, so the bucket's topics are not dropped and asked for
	// again when a token is late.
	bucket  string
	asked   string             // the ask in force, as its settings
	stop    context.CancelFunc // ends that ask's refreshes
	stopped <-chan struct{}    // closed when they have ended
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
	if c.Engine.AskTopics {
		r.askTTL = time.Duration(c.Engine.AskTTLSeconds) * time.Second
		r.keep = KeepAsking
	}
	return r
}

// askFor keeps the engine carrying w's topics: the site's own from the
// start, so its record can arrive, and its bucket's two once a record
// names the bucket. One ask a site, id bweb-<site>; a change replaces it
// at once under the same id. An ask is never withdrawn: a restart asks
// again within its lifetime, and a site taken out of the file lapses.
func (r *Records) askFor(ctx context.Context, w *watched) {
	if r.askTTL == 0 {
		return
	}
	settings := TopicSettings(w.id, w.bucket)
	key := fmt.Sprint(settings)
	if key == w.asked {
		return
	}
	if w.stop != nil {
		w.stop()
	}
	actx, stop := context.WithCancel(ctx)
	w.asked, w.stop = key, stop
	w.stopped = r.keep(actx, &engineask.Asker{URL: r.engine, ID: "bweb-" + w.hex, TTL: r.askTTL, Settings: settings, Logf: r.logf}, w.stopped)
}

// TopicSettings are what a site's ask carries: the site's own topic, and,
// once its record names the bucket ("<name>:<owner>:<id>"), the bucket's
// two topics and the bucket itself.
func TopicSettings(site [32]byte, bucket string) map[string][]string {
	settings := map[string][]string{"OVERLAY_TOPICS": {siterec.Topic(site)}, "BWEB_SITES": {hex.EncodeToString(site[:])}}
	if bucket != "" {
		name, _, _ := strings.Cut(bucket, ":")
		settings["OVERLAY_TOPICS"] = append(settings["OVERLAY_TOPICS"], storerec.RecordsTopic(name), storerec.BlobTopic(name))
		settings["BSTORE_BUCKETS"] = []string{name}
		settings["BSTORE_SERVED"] = []string{bucket}
	}
	return settings
}

// SiteBucket is a site record's bucket as an ask names it,
// "<name>:<owner>:<id>".
func SiteBucket(rec *siterec.Site) string {
	return rec.Bucket + ":" + hex.EncodeToString(rec.Owner) + ":" + hex.EncodeToString(rec.BucketID[:])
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
		site   *Site
		seq    uint64
		bucket string
		err    error
	}
	// Asked together: an engine that hangs costs one timeout a cycle, not
	// one a site.
	results := make([]result, len(r.watched))
	var wg sync.WaitGroup
	for i, w := range r.watched {
		wg.Add(1)
		go func() {
			defer wg.Done()
			site, seq, bucket, err := r.read(ctx, w)
			results[i] = result{site, seq, bucket, err}
		}()
	}
	wg.Wait()
	for i, w := range r.watched {
		if results[i].bucket != "" {
			w.bucket = results[i].bucket
		}
		r.askFor(ctx, w)
		site, seq, err := results[i].site, results[i].seq, results[i].err
		noBucket := ""
		if site != nil && err == nil {
			noBucket = r.addBucket(w.hex, results[i].bucket)
		}
		state := "served"
		switch {
		case noBucket != "":
			w.site, state = nil, "not served: "+noBucket
			r.srv.Metrics.recordPoll("no_bucket")
		case err != nil:
			// The last settings stand.
			state = "the engine did not answer: " + err.Error()
			r.srv.Metrics.recordPoll("error")
		case site == nil:
			w.site, state = nil, "no token: not served"
			r.srv.Metrics.recordPoll("no_token")
		default:
			r.srv.Metrics.recordPoll("served")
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

// addBucket has the store serve a record's bucket ("<name>:<owner>:<id>",
// SiteBucket) when AddBucket is set, once; the reason it is not served
// yet, or "".
func (r *Records) addBucket(site, b string) string {
	if r.AddBucket == nil || b == "" || r.added[b] {
		return ""
	}
	parts := strings.SplitN(b, ":", 3)
	if len(parts) != 3 {
		return "the record's bucket is not name:owner:id"
	}
	if err := r.AddBucket(parts[0], parts[1], parts[2]); err != nil {
		return "its bucket " + parts[0] + " could not be served here: " + err.Error()
	}
	if r.added == nil {
		r.added = map[string]bool{}
	}
	r.added[b] = true
	r.logf("bweb: site %s: bucket %s now served by this node's store", site, parts[0])
	return ""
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
	var served []string
	buckets := map[string]string{}
	for _, w := range r.watched {
		if w.site != nil && w.site.Public {
			served = append(served, w.hex)
			buckets[w.hex] = w.site.Bucket
		}
	}
	r.servedMu.Lock()
	r.served, r.buckets = served, buckets
	r.servedMu.Unlock()
	r.srv.Metrics.served(len(served))
}

// Bucket is the S3 name of the bucket a record site served now is read
// from.
func (r *Records) Bucket(site string) (string, bool) {
	r.servedMu.Lock()
	defer r.servedMu.Unlock()
	b, ok := r.buckets[site]
	return b, ok && b != ""
}

// Served are the record sites served now: those with a token that says
// public. A site's id is in hex.
func (r *Records) Served() []string {
	r.servedMu.Lock()
	defer r.servedMu.Unlock()
	return append([]string(nil), r.served...)
}

// read asks the engine for a site's latest token and reads its settings.
// No token is (nil, 0, "", nil). bucket is the record's bucket as
// "<name>:<owner>:<id>".
func (r *Records) read(ctx context.Context, w *watched) (site *Site, seq uint64, bucket string, err error) {
	outs, err := r.ask(ctx, w.hex)
	if err != nil {
		return nil, 0, "", err
	}
	var best *siterec.Site
	for _, o := range outs {
		tx, err := transaction.NewTransactionFromBEEF(o.Beef)
		if err != nil {
			return nil, 0, "", fmt.Errorf("the engine's answer is not a BEEF: %w", err)
		}
		rec, vout, err := siterec.ReadSite(tx)
		if err != nil {
			return nil, 0, "", fmt.Errorf("the engine's answer is not a site token: %w", err)
		}
		if uint32(vout) != o.OutputIndex || rec.Site != w.id { //nolint:gosec // an output index
			return nil, 0, "", errors.New("the engine answered another site's token")
		}
		if best == nil || rec.Seq > best.Seq {
			best = rec
		}
	}
	if best == nil {
		return nil, 0, "", nil
	}
	site, err = fromRecord(w.hex, best)
	if err != nil {
		return nil, 0, "", err
	}
	return site, best.Seq, SiteBucket(best), nil
}

// fromRecord is the settings a site record carries. The bucket is read
// under its S3 name, as the node's gateway serves it (bstore's rule).
func fromRecord(id string, rec *siterec.Site) (*Site, error) {
	bucket, ok := storerec.S3Name(rec.Bucket)
	if !ok {
		return nil, fmt.Errorf("the record's bucket %s has no S3 name", rec.Bucket)
	}
	s := &Site{ID: id, Hosts: append([]string(nil), rec.Hosts...), Bucket: bucket, Owner: hex.EncodeToString(rec.Owner), Index: rec.Index, Error: rec.Error, Public: rec.Public}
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
