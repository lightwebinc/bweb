package check

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Metrics are the checker's counters. Every method is safe on a nil
// Metrics.
//
// By the USE method: utilization (challenges in flight against their
// bound), saturation (the wait for a challenge slot), errors (answers by
// status, 503s, challenges by result).
type Metrics struct {
	requests  *prometheus.CounterVec // endpoint, code
	checks    *prometheus.CounterVec // result
	seconds   prometheus.Histogram
	hits      prometheus.Counter
	unjudge   prometheus.Counter
	inUse     prometheus.Gauge
	bound     prometheus.Gauge
	wait      prometheus.Histogram
	topicsNow prometheus.Gauge
}

// NewMetrics registers the checker's metrics with reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	buckets := []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300}
	m := &Metrics{
		requests:  prometheus.NewCounterVec(prometheus.CounterOpts{Name: "bweb_check_requests_total", Help: "Checker answers, by endpoint (check, advertised, observe) and status."}, []string{"endpoint", "code"}),
		checks:    prometheus.NewCounterVec(prometheus.CounterOpts{Name: "bweb_check_challenges_total", Help: "Challenges run, by result: passed, failed, refused (an address no range allows, not dialed), unjudged (the checker's own store or time failed it)."}, []string{"result"}),
		seconds:   prometheus.NewHistogram(prometheus.HistogramOpts{Name: "bweb_check_challenge_seconds", Help: "One challenge, from its slot to its verdict.", Buckets: buckets}),
		hits:      prometheus.NewCounter(prometheus.CounterOpts{Name: "bweb_check_cache_hits_total", Help: "Verdicts answered from the cache."}),
		unjudge:   prometheus.NewCounter(prometheus.CounterOpts{Name: "bweb_check_unjudged_total", Help: "Requests answered 503: the engine, the headers or the store did not let the checker judge."}),
		inUse:     prometheus.NewGauge(prometheus.GaugeOpts{Name: "bweb_check_challenges_in_flight", Help: "Challenges running now."}),
		bound:     prometheus.NewGauge(prometheus.GaugeOpts{Name: "bweb_check_challenge_slots", Help: "The bound on challenges at once (check.max_checks)."}),
		wait:      prometheus.NewHistogram(prometheus.HistogramOpts{Name: "bweb_check_slot_wait_seconds", Help: "The wait for a challenge slot, when every slot was taken.", Buckets: buckets}),
		topicsNow: prometheus.NewGauge(prometheus.GaugeOpts{Name: "bweb_check_topics_asked", Help: "Distinct topics the checker's asks carry now (the checked sites' and their buckets')."}),
	}
	reg.MustRegister(m.requests, m.checks, m.seconds, m.hits, m.unjudge, m.inUse, m.bound, m.wait, m.topicsNow)
	for _, r := range []string{"passed", "failed", "refused", "unjudged"} {
		m.checks.WithLabelValues(r)
	}
	return m
}

func (m *Metrics) request(endpoint string, code int) {
	if m != nil {
		m.requests.WithLabelValues(endpoint, strconv.Itoa(code)).Inc()
	}
}

func (m *Metrics) check(result string, took time.Duration) {
	if m == nil {
		return
	}
	m.checks.WithLabelValues(result).Inc()
	if result != "refused" {
		m.seconds.Observe(took.Seconds())
	}
}

func (m *Metrics) cacheHit() {
	if m != nil {
		m.hits.Inc()
	}
}

func (m *Metrics) unjudged() {
	if m != nil {
		m.unjudge.Inc()
	}
}

func (m *Metrics) inFlight(d float64) {
	if m != nil {
		m.inUse.Add(d)
	}
}

func (m *Metrics) slotsBound(n int) {
	if m != nil {
		m.bound.Set(float64(n))
	}
}

func (m *Metrics) slotWait(d time.Duration) {
	if m != nil {
		m.wait.Observe(d.Seconds())
	}
}

func (m *Metrics) topics(n int) {
	if m != nil {
		m.topicsNow.Set(float64(n))
	}
}
