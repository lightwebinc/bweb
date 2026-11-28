package web

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics are the server's counters, in Prometheus form. Every method is
// safe on a nil Metrics, so a server built without one runs unchanged.
//
// What they are for, by the USE method: utilization (requests and reads in
// flight, read slots in use against their bound), saturation (the wait for
// a read slot, reads refused busy, the store's SlowDown), errors (answers
// by status, store reads by result).
type Metrics struct {
	reg *prometheus.Registry

	requests  *prometheus.CounterVec   // site, code
	duration  *prometheus.HistogramVec // site: the whole answer
	firstByte *prometheus.HistogramVec // site: to the status line
	bytes     *prometheus.CounterVec   // site
	inFlight  prometheus.Gauge

	storeReads    *prometheus.CounterVec // result
	storeSeconds  prometheus.Histogram   // to the store's answer headers
	slotWait      prometheus.Histogram   // the wait for a read slot
	slotsInUse    prometheus.GaugeFunc
	slotsBound    prometheus.Gauge
	storeInFlight func() float64

	recordPolls *prometheus.CounterVec // result
	refused     *prometheus.CounterVec // by: the deny entry kind that matched
	sitesServed prometheus.Gauge

	ads           *prometheus.CounterVec // event
	remits        *prometheus.CounterVec // result
	walletSats    prometheus.Gauge
	walletOutputs prometheus.Gauge
}

// latencyBuckets span 100 microseconds to 30 seconds: a small object from a
// warm gateway to a large one filled on a miss.
var latencyBuckets = []float64{0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

// NewMetrics are metrics for one server, with the Go runtime's and the
// process's own.
func NewMetrics(version string) *Metrics {
	m := &Metrics{reg: prometheus.NewRegistry()}
	f := func(c prometheus.Collector) { m.reg.MustRegister(c) }
	f(collectors.NewGoCollector())
	f(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	info := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "bweb_build_info", Help: "The running build."}, []string{"version"})
	info.WithLabelValues(version).Set(1)
	f(info)
	m.requests = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "bweb_requests_total", Help: "Answers, by site and status."}, []string{"site", "code"})
	m.duration = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "bweb_request_seconds", Help: "A request, from its arrival to the last byte written.", Buckets: latencyBuckets}, []string{"site"})
	m.firstByte = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "bweb_first_byte_seconds", Help: "A request, from its arrival to its status line.", Buckets: latencyBuckets}, []string{"site"})
	m.bytes = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "bweb_response_bytes_total", Help: "Body bytes written, by site."}, []string{"site"})
	m.inFlight = prometheus.NewGauge(prometheus.GaugeOpts{Name: "bweb_requests_in_flight", Help: "Requests being answered."})
	m.storeReads = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "bweb_store_reads_total", Help: "Reads of the store, by result: ok, not_found, busy (no slot within the wait), slow_down (the store shed it), canceled, error."}, []string{"result"})
	m.storeSeconds = prometheus.NewHistogram(prometheus.HistogramOpts{Name: "bweb_store_read_seconds", Help: "A read of the store, from its slot to the store's answer headers.", Buckets: latencyBuckets})
	m.slotWait = prometheus.NewHistogram(prometheus.HistogramOpts{Name: "bweb_store_slot_wait_seconds", Help: "The wait for a read slot.", Buckets: latencyBuckets})
	m.slotsBound = prometheus.NewGauge(prometheus.GaugeOpts{Name: "bweb_store_slots", Help: "The bound on reads in flight to the store (store.max_reads)."})
	m.slotsInUse = prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "bweb_store_slots_in_use", Help: "Reads in flight to the store: a slot is held until the answer's body is closed."}, func() float64 {
		if m.storeInFlight == nil {
			return 0
		}
		return m.storeInFlight()
	})
	m.refused = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "bweb_refused_total", Help: "Requests answered 451 from the deny list, by the kind of entry that matched: site, owner, host, object."}, []string{"by"})
	f(m.refused)
	m.recordPolls = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "bweb_record_polls_total", Help: "Reads of a site's record from the engine, by result: served, no_token, no_bucket (the node's store could not take the record's bucket), error."}, []string{"result"})
	m.sitesServed = prometheus.NewGauge(prometheus.GaugeOpts{Name: "bweb_record_sites_served", Help: "Record sites served now."})
	m.ads = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "bweb_advertisements_total", Help: "Advertisement events: minted, mined, published, dropped."}, []string{"event"})
	m.remits = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "bweb_remittances_total", Help: "Remittances at the settle route, by result: taken, held (sent before the node can check its block), refused, busy (what checks it did not answer), limited."}, []string{"result"})
	m.walletSats = prometheus.NewGauge(prometheus.GaugeOpts{Name: "bweb_wallet_satoshis", Help: "The host wallet's coin."})
	m.walletOutputs = prometheus.NewGauge(prometheus.GaugeOpts{Name: "bweb_wallet_outputs", Help: "The host wallet's outputs."})
	for _, c := range []prometheus.Collector{m.requests, m.duration, m.firstByte, m.bytes, m.inFlight, m.storeReads, m.storeSeconds,
		m.slotWait, m.slotsBound, m.slotsInUse, m.recordPolls, m.sitesServed, m.ads, m.remits, m.walletSats, m.walletOutputs} {
		f(c)
	}
	for _, r := range []string{"ok", "not_found", "busy", "slow_down", "canceled", "error"} {
		m.storeReads.WithLabelValues(r)
	}
	for _, e := range []string{"minted", "mined", "published", "dropped"} {
		m.ads.WithLabelValues(e)
	}
	for _, r := range []string{"taken", "held", "refused", "busy", "limited"} {
		m.remits.WithLabelValues(r)
	}
	return m
}

// Registerer is where another part of the process (bweb check) registers
// its own metrics, served with these.
func (m *Metrics) Registerer() prometheus.Registerer { return m.reg }

// Handler serves the metrics.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}

func (m *Metrics) request(site string, code int, bytes int64, first, whole time.Duration) {
	if m == nil {
		return
	}
	m.requests.WithLabelValues(site, strconv.Itoa(code)).Inc()
	m.duration.WithLabelValues(site).Observe(whole.Seconds())
	m.firstByte.WithLabelValues(site).Observe(first.Seconds())
	m.bytes.WithLabelValues(site).Add(float64(bytes))
}

func (m *Metrics) flight(d float64) {
	if m != nil {
		m.inFlight.Add(d)
	}
}

func (m *Metrics) storeRead(result string, wait, read time.Duration) {
	if m == nil {
		return
	}
	m.storeReads.WithLabelValues(result).Inc()
	m.slotWait.Observe(wait.Seconds())
	if result != "busy" && result != "canceled" {
		m.storeSeconds.Observe(read.Seconds())
	}
}

func (m *Metrics) refusal(by string) {
	if m != nil {
		m.refused.WithLabelValues(by).Inc()
	}
}

func (m *Metrics) recordPoll(result string) {
	if m != nil {
		m.recordPolls.WithLabelValues(result).Inc()
	}
}

func (m *Metrics) served(n int) {
	if m != nil {
		m.sitesServed.Set(float64(n))
	}
}

// Ad counts an advertisement event: minted, mined, published or dropped.
func (m *Metrics) Ad(event string) {
	if m != nil {
		m.ads.WithLabelValues(event).Inc()
	}
}

// Remit counts a remittance at the settle route, by result.
func (m *Metrics) Remit(result string) {
	if m != nil {
		m.remits.WithLabelValues(result).Inc()
	}
}

// Wallet records the host wallet's coin.
func (m *Metrics) Wallet(outputs int, satoshis uint64) {
	if m != nil {
		m.walletOutputs.Set(float64(outputs))
		m.walletSats.Set(float64(satoshis))
	}
}

// counted records what an answer wrote.
type counted struct {
	http.ResponseWriter
	code  int
	bytes int64
	first time.Time
}

func (c *counted) WriteHeader(code int) {
	if c.code == 0 {
		c.code, c.first = code, time.Now()
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *counted) Write(b []byte) (int, error) {
	if c.code == 0 {
		c.code, c.first = http.StatusOK, time.Now()
	}
	n, err := c.ResponseWriter.Write(b)
	c.bytes += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach the connection's deadlines.
func (c *counted) Unwrap() http.ResponseWriter { return c.ResponseWriter }
