package web

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"github.com/lightwebinc/bweb/siterec"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/lightwebinc/bcommon/engineask"
	"github.com/lightwebinc/bcommon/lookup"

	"github.com/lightwebinc/bweb/internal/sitetest"
)

type kept struct {
	a   *engineask.Asker
	ctx context.Context
}

// A site's ask starts with its own topic, grows by its bucket's two once
// the record names the bucket, is replaced under the same id (the old one
// stopped), is not repeated while nothing changes, and keeps the bucket
// while the site has no token.
func TestTopicAsks(t *testing.T) {
	r := sitetest.NewRig(t)
	id := siteHex(r)
	_, rec, e, _ := recordServer(t, Site{ID: id})
	var asks []kept
	rec.askTTL = 600 * time.Second
	rec.keep = func(ctx context.Context, a *engineask.Asker, after <-chan struct{}) <-chan struct{} {
		if (after == nil) != (len(asks) == 0) {
			t.Errorf("ask %d: follows a stopped ask: %t", len(asks), after != nil)
		}
		asks = append(asks, kept{a, ctx})
		return make(chan struct{})
	}
	ctx := context.Background()

	rec.Poll(ctx)
	if len(asks) != 1 {
		t.Fatalf("%d asks before a record", len(asks))
	}
	first := asks[0]
	if first.a.ID != "bweb-"+id || first.a.TTL != 600*time.Second || first.a.URL != "http://127.0.0.1:8280" {
		t.Fatalf("%+v", first.a)
	}
	if want := (map[string][]string{"OVERLAY_TOPICS": {"tm_bweb_" + id[:siterec.TopicIDHex]}, "BWEB_SITES": {id}}); !reflect.DeepEqual(first.a.Settings, want) {
		t.Fatalf("first ask %v", first.a.Settings)
	}

	s0 := r.SiteRecord(0, [32]byte{})
	tok0, beef0 := r.Token(s0, r.Tree, 0)
	e.outs[id] = []lookup.Output{{Beef: beef0, OutputIndex: 0}}
	rec.Poll(ctx)
	if len(asks) != 2 || first.ctx.Err() == nil {
		t.Fatalf("%d asks; the first still runs: %t", len(asks), first.ctx.Err() == nil)
	}
	served := "docs_kqjfmxqhtp:" + hex.EncodeToString(r.Owner.ID) + ":" + hex.EncodeToString(s0.BucketID[:])
	want := map[string][]string{
		"OVERLAY_TOPICS": {"tm_bweb_" + id[:siterec.TopicIDHex], "tm_bstore_docs_kqjfmxqhtp", "tm_bstoreblob_docs_kqjfmxqhtp"},
		"BWEB_SITES":     {id},
		"BSTORE_BUCKETS": {"docs_kqjfmxqhtp"},
		"BSTORE_SERVED":  {served},
	}
	if asks[1].a.ID != first.a.ID || !reflect.DeepEqual(asks[1].a.Settings, want) {
		t.Fatalf("second ask %s %v", asks[1].a.ID, asks[1].a.Settings)
	}

	// Nothing changed, a token that changes no bucket, an engine that does
	// not answer, a closed site: the ask stands.
	rec.Poll(ctx)
	s1 := r.SiteRecord(1, [32]byte(*tok0.TxID()))
	s1.Index = "start.html"
	_, beef1 := r.Token(s1, tok0, 0)
	e.outs[id] = []lookup.Output{{Beef: beef1, OutputIndex: 0}}
	rec.Poll(ctx)
	e.err = io.ErrUnexpectedEOF
	rec.Poll(ctx)
	e.err, e.outs[id] = nil, nil
	rec.Poll(ctx)
	if len(asks) != 2 || asks[1].ctx.Err() != nil {
		t.Fatalf("%d asks; the second stopped: %t", len(asks), asks[1].ctx.Err() != nil)
	}
}

// Without ask_topics nothing is asked.
func TestNoTopicAsks(t *testing.T) {
	r := sitetest.NewRig(t)
	_, rec, _, _ := recordServer(t, Site{ID: siteHex(r)})
	if rec.askTTL != 0 || rec.keep != nil {
		t.Fatal("asks without ask_topics")
	}
	rec.Poll(context.Background()) // must not panic
}

// The ask as the engine receives it.
func TestTopicAskOnTheWire(t *testing.T) {
	var mu sync.Mutex
	var got map[string]any
	done := make(chan struct{}, 1)
	eng := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Method != http.MethodPost || q.URL.Path != "/admin/topics" {
			http.Error(w, "no", http.StatusNotFound)
			return
		}
		mu.Lock()
		_ = json.NewDecoder(q.Body).Decode(&got)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"entry":{},"reload":{}}`)
		select {
		case done <- struct{}{}:
		default:
		}
	}))
	defer eng.Close()
	id := "5f1c3a9e0b7d42688f2e6a1c9d04b3e75a8c1f60e2d94b7a3c5e8f10926d4b7c"
	cfg := &Config{Listen: ":0", Store: StoreConfig{Endpoint: "http://x", AccessKey: "k", Secret: "s"},
		Engine: EngineConfig{URL: eng.URL, AskTopics: true}, Sites: []Site{{ID: id}}}
	if err := cfg.check(); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(cfg, &memStore{}, &Deny{})
	srv.logf = t.Logf
	rec := NewRecords(cfg, srv)
	rec.ask = (&engine{}).ask
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec.Poll(ctx)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the engine was not asked")
	}
	mu.Lock()
	defer mu.Unlock()
	if got["id"] != "bweb-"+id || got["ttl_seconds"] != float64(600) {
		t.Fatalf("%v", got)
	}
	settings, _ := got["settings"].(map[string]any)
	if !reflect.DeepEqual(settings["OVERLAY_TOPICS"], []any{"tm_bweb_" + id[:siterec.TopicIDHex]}) || !reflect.DeepEqual(settings["BWEB_SITES"], []any{id}) || len(settings) != 2 {
		t.Fatalf("%v", settings)
	}
}

// A replacing ask waits for the ask it replaces to stop, then asks twice:
// at once, and again after askSettle, so a late ask of the replaced one
// cannot leave the old settings in force.
func TestReplacingAskSettles(t *testing.T) {
	var mu sync.Mutex
	var times []time.Time
	eng := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		times = append(times, time.Now())
		mu.Unlock()
		_, _ = io.WriteString(w, `{}`)
	}))
	defer eng.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := make(chan struct{})
	a := &engineask.Asker{URL: eng.URL, ID: "bweb-x", TTL: time.Hour, Settings: map[string][]string{"OVERLAY_TOPICS": {"tm_bweb_x"}}}
	done := KeepAsking(ctx, a, old)
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	n := len(times)
	mu.Unlock()
	if n != 0 {
		t.Fatal("asked before the replaced ask stopped")
	}
	close(old)
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	n = len(times)
	mu.Unlock()
	if n != 1 {
		t.Fatalf("%d asks at once, want 1 (the second waits askSettle)", n)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("did not stop")
	}
}
