package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	w := httptest.NewRecorder()
	m.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	return w.Body.String()
}

func wantLine(t *testing.T, text, line string) {
	t.Helper()
	for _, l := range strings.Split(text, "\n") {
		if l == line {
			return
		}
	}
	t.Fatalf("no metric line %q in:\n%s", line, grepLines(text, strings.SplitN(line, "{", 2)[0]))
}

func grepLines(text, has string) string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if strings.Contains(l, has) && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// Every answer is counted by site and status, with its bytes and its
// times; the health path is not; a server with no metrics answers the same.
func TestServerMetrics(t *testing.T) {
	s, _, _ := testServer(t, "")
	plain := get(s, "GET", "one.example", "/").Body.String()
	m := NewMetrics("test")
	s.Metrics = m
	if got := get(s, "GET", "one.example", "/").Body.String(); got != plain {
		t.Fatalf("with metrics %q, without %q", got, plain)
	}
	get(s, "GET", "one.example", "/css/site.css")
	get(s, "GET", "one.example", "/nothing")
	get(s, "GET", "nobody.example", "/")
	get(s, "POST", "one.example", "/")
	get(s, "GET", "one.example", HealthPath)
	text := scrape(t, m)
	wantLine(t, text, `bweb_requests_total{code="200",site="site_one"} 2`)
	wantLine(t, text, `bweb_requests_total{code="404",site="site_one"} 1`)
	wantLine(t, text, `bweb_requests_total{code="404",site="none"} 1`)
	wantLine(t, text, `bweb_requests_total{code="405",site="none"} 1`)
	wantLine(t, text, `bweb_response_bytes_total{site="site_one"} 14`) // "home" + "body{}" + the 404 document "gone"
	wantLine(t, text, `bweb_request_seconds_count{site="site_one"} 3`)
	wantLine(t, text, `bweb_first_byte_seconds_count{site="site_one"} 3`)
	wantLine(t, text, `bweb_requests_in_flight 0`)
	// A reader that left before any answer is counted apart from a 200.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	gone := httptest.NewRequest("GET", "/", nil).WithContext(ctx)
	gone.Host = "one.example"
	s.store = canceledStore{}
	s.ServeHTTP(httptest.NewRecorder(), gone)
	wantLine(t, scrape(t, m), `bweb_requests_total{code="499",site="site_one"} 1`)
	wantLine(t, text, `bweb_build_info{version="test"} 1`)
	if !strings.Contains(text, "go_goroutines") || !strings.Contains(text, "process_cpu_seconds_total") {
		t.Fatal("no runtime or process metrics")
	}
}

// The store's reads are counted by result, its slots and the wait for one
// are measured, and a read refused for want of a slot is "busy".
func TestStoreMetrics(t *testing.T) {
	release := make(chan struct{})
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/slow"):
			<-release
			_, _ = io.WriteString(w, "slow")
		case strings.HasSuffix(r.URL.Path, "/missing"):
			http.Error(w, "<Error/>", http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/shed"):
			http.Error(w, "<Error><Message>limits.reads</Message></Error>", http.StatusServiceUnavailable)
		default:
			_, _ = io.WriteString(w, "ok")
		}
	}))
	defer gw.Close()
	st, err := NewS3Store(StoreConfig{Endpoint: gw.URL, Region: "us-east-1", AccessKey: "k", Secret: "s", MaxReads: 1, ReadWaitMS: 50})
	if err != nil {
		t.Fatal(err)
	}
	m := NewMetrics("test")
	st.Instrument(m)
	ctx := context.Background()
	read := func(key string) error {
		a, err := st.Read(ctx, "b", key, false, http.Header{})
		if err == nil {
			_, _ = io.Copy(io.Discard, a.Body)
			_ = a.Body.Close()
		}
		return err
	}
	if err := read("fine"); err != nil {
		t.Fatal(err)
	}
	_ = read("missing")
	if err := read("shed"); err == nil {
		t.Fatal("a shed read was not an error")
	}
	// One slot, held by a slow read: the next waits its 50 ms and is busy.
	done := make(chan error, 1)
	go func() { done <- read("slow") }()
	deadline := time.Now().Add(2 * time.Second)
	for len(st.slots) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	wantLine(t, scrape(t, m), `bweb_store_slots_in_use 1`)
	if err := read("fine"); err != ErrBusy {
		t.Fatalf("with the slot held: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	text := scrape(t, m)
	wantLine(t, text, `bweb_store_reads_total{result="ok"} 2`)
	wantLine(t, text, `bweb_store_reads_total{result="not_found"} 1`)
	wantLine(t, text, `bweb_store_reads_total{result="slow_down"} 1`)
	wantLine(t, text, `bweb_store_reads_total{result="busy"} 1`)
	wantLine(t, text, `bweb_store_slots 1`)
	wantLine(t, text, `bweb_store_slots_in_use 0`)
	wantLine(t, text, `bweb_store_slot_wait_seconds_count 5`)
	wantLine(t, text, `bweb_store_read_seconds_count 4`)
	// The busy read waited its whole 50 ms.
	var sum float64
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "bweb_store_slot_wait_seconds_sum ") {
			sum, _ = strconv.ParseFloat(strings.TrimPrefix(l, "bweb_store_slot_wait_seconds_sum "), 64)
		}
	}
	if sum < 0.05 {
		t.Fatalf("slot waits sum to %v s; the busy read alone waited 50 ms", sum)
	}
}

// canceledStore answers every read as a store does for a reader that left.
type canceledStore struct{}

func (canceledStore) Read(_ context.Context, _, _ string, _ bool, _ http.Header) (*Answer, error) {
	return nil, context.Canceled
}
