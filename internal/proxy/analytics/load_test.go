package analytics_test

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"odac/internal/proxy/analytics"
	"odac/internal/proxy/analytics/useragent"
)

type nopWriter struct{ h http.Header }

func (w *nopWriter) Header() http.Header         { return w.h }
func (w *nopWriter) WriteHeader(int)             {}
func (w *nopWriter) Write(b []byte) (int, error) { return len(b), nil }

// loadRequest is a browser pageview with a User-Agent unique to n, the aggregator's worst
// case: every record misses the UA cache.
func loadRequest(n int) *http.Request {
	u, _ := url.Parse("http://shop.test/p/" + strconv.Itoa(n%5000) + "?utm_source=load")
	return &http.Request{
		Method: http.MethodGet, URL: u, Host: "shop.test",
		RemoteAddr: fmt.Sprintf("198.51.%d.%d:4000", n/256%256, n%256),
		Header: http.Header{
			"User-Agent":      {uniqueUA(n)},
			"Referer":         {"https://news.ycombinator.com/"},
			"Accept-Language": {"en-US,en;q=0.5"},
			"Accept":          {"text/html,application/xhtml+xml"},
			"Sec-Fetch-Dest":  {"document"},
		},
	}
}

func uniqueUA(n int) string {
	return "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140." + strconv.Itoa(n)
}

var htmlBody = []byte("<html></html>")

func htmlHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write(htmlBody)
	})
}

// stallingSink blocks the aggregator until released, standing in for a collaborator that
// hangs.
type stallingSink struct {
	release chan struct{}
	once    sync.Once
	seen    atomic.Uint64
	next    analytics.Sink
}

func (s *stallingSink) Observe(ev *analytics.Event) {
	<-s.release
	s.seen.Add(1)
	s.next.Observe(ev)
}

func (s *stallingSink) unblock() { s.once.Do(func() { close(s.release) }) }

// TestCaptureNeverWaitsForAStalledAggregator sends concurrent requests while the
// aggregator is stuck: every request still completes, the queue holds what it can, and
// everything else is counted as dropped and reported in the next drain.
func TestCaptureNeverWaitsForAStalledAggregator(t *testing.T) {
	const queue, workers, perWorker = 64, 16, 500
	settings := analytics.NewSettings()
	capture := analytics.NewCapture(queue)
	collector := analytics.NewCollector(settings, analytics.CollectorOptions{
		QueueDropped: capture.Dropped, Now: func() time.Time { return time.Now().Add(time.Hour) },
	})
	sink := &stallingSink{release: make(chan struct{}), next: collector}
	agg := analytics.NewAggregator(capture, analytics.Deps{Sites: sites{"shop.test": "shop.test"}, Sink: sink})
	agg.Start()
	defer agg.Stop()
	defer sink.unblock()

	h := capture.Wrap(htmlHandler())
	var wg sync.WaitGroup
	var slowest atomic.Int64
	start := time.Now()
	for w := range workers {
		wg.Go(func() {
			rw := &nopWriter{h: http.Header{"Content-Type": {"text/html"}}}
			for i := range perWorker {
				r := loadRequest(w*perWorker + i)
				t0 := time.Now()
				h.ServeHTTP(rw, r)
				if d := int64(time.Since(t0)); d > slowest.Load() {
					slowest.Store(d)
				}
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("requests blocked behind a stalled aggregator")
	}
	t.Logf("%d requests in %v with the aggregator stalled, slowest %v",
		workers*perWorker, time.Since(start).Round(time.Millisecond), time.Duration(slowest.Load()))

	// The aggregator took at most one record before it stalled; the queue holds at most
	// queue more; every other record was dropped and counted.
	total := uint64(workers * perWorker)
	dropped := capture.Dropped()
	if dropped < total-queue-1 || dropped > total {
		t.Fatalf("dropped %d of %d with a queue of %d", dropped, total, queue)
	}

	sink.unblock()
	deadline := time.Now().Add(5 * time.Second)
	for sink.seen.Load()+dropped < total {
		if time.Now().After(deadline) {
			t.Fatalf("processed %d + dropped %d of %d", sink.seen.Load(), dropped, total)
		}
		time.Sleep(5 * time.Millisecond)
	}
	b := collector.Drain()
	if b.Dropped.Health != dropped {
		t.Fatalf("drain reports %d dropped records, the capture dropped %d", b.Dropped.Health, dropped)
	}
	if uint64(len(b.Pageviews)) != sink.seen.Load() {
		t.Fatalf("%d pageviews for %d processed records", len(b.Pageviews), sink.seen.Load())
	}
}

// TestCaptureLoad drives the whole proxy-side pipeline (capture, aggregator with the real
// UA parser, salt, visits and collector, a drain every second) with concurrent requests,
// each with a User-Agent never seen before, and reports throughput, the capture's cost on
// the request goroutine and what was dropped. It takes a while, so it runs only with
// ODAC_ANALYTICS_LOAD=1. ODAC_ANALYTICS_LOAD_SECONDS sets the duration (default 5) and
// ODAC_ANALYTICS_LOAD_RPS paces the offered load (default 0: as fast as the CPUs allow,
// which starves the aggregator goroutine of CPU and shows the drop path).
func TestCaptureLoad(t *testing.T) {
	if os.Getenv("ODAC_ANALYTICS_LOAD") != "1" {
		t.Skip("set ODAC_ANALYTICS_LOAD=1 to run the capture load test")
	}
	seconds := 5
	if v, err := strconv.Atoi(os.Getenv("ODAC_ANALYTICS_LOAD_SECONDS")); err == nil && v > 0 {
		seconds = v
	}
	capture, agg, ctl := pipeline(t, func() time.Time { return time.Now().Add(time.Hour) })
	agg.Start()
	defer agg.Stop()
	h := capture.Wrap(htmlHandler())

	stop := make(chan struct{})
	var drained, drainedPV, droppedPV atomic.Uint64
	var drainWG sync.WaitGroup
	drainWG.Go(func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				b := ctl.Collector.Drain()
				drained.Add(uint64(len(b.Health) + len(b.NotFound) + len(b.Bots)))
				drainedPV.Add(uint64(len(b.Pageviews)))
				droppedPV.Add(b.Dropped.Pageviews)
			}
		}
	})

	rps, _ := strconv.Atoi(os.Getenv("ODAC_ANALYTICS_LOAD_RPS"))
	workers := runtime.GOMAXPROCS(0) * 4
	// A paced worker sends perTick requests every millisecond.
	perTick := 0
	if rps > 0 {
		perTick = max(rps/workers/1000, 1)
	}
	var sent atomic.Uint64
	samples := make([][]time.Duration, workers)
	var wg sync.WaitGroup
	start := time.Now()
	deadline := start.Add(time.Duration(seconds) * time.Second)
	for w := range workers {
		wg.Go(func() {
			rw := &nopWriter{h: http.Header{"Content-Type": {"text/html"}}}
			var n int
			next := time.Now()
			for time.Now().Before(deadline) {
				if perTick > 0 && n%perTick == 0 {
					next = next.Add(time.Millisecond)
					time.Sleep(time.Until(next))
				}
				r := loadRequest(w<<24 | n)
				t0 := time.Now()
				h.ServeHTTP(rw, r)
				if n%64 == 0 {
					samples[w] = append(samples[w], time.Since(t0))
				}
				n++
			}
			sent.Add(uint64(n))
		})
	}
	wg.Wait()
	elapsed := time.Since(start)
	settle := time.Now().Add(10 * time.Second)
	for {
		st := agg.Stats()
		if st.Records+st.Dropped >= sent.Load() || time.Now().After(settle) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	aggDone := time.Since(start)
	close(stop)
	drainWG.Wait()

	b := ctl.Collector.Drain()
	drained.Add(uint64(len(b.Health) + len(b.NotFound) + len(b.Bots)))
	drainedPV.Add(uint64(len(b.Pageviews)))
	droppedPV.Add(b.Dropped.Pageviews)

	all := slices.Concat(samples...)
	slices.Sort(all)
	pct := func(p float64) time.Duration { return all[int(float64(len(all)-1)*p)] }
	st := agg.Stats()
	t.Logf("workers %d, %d requests in %v: %.0f req/s offered", workers, sent.Load(), elapsed.Round(time.Millisecond),
		float64(sent.Load())/elapsed.Seconds())
	t.Logf("capture + handler per request: p50 %v, p99 %v, p99.9 %v, max %v", pct(0.5), pct(0.99), pct(0.999), all[len(all)-1])
	t.Logf("aggregator: %d records processed (%.0f/s), %d dropped at the queue (%.1f%%), %d panics",
		st.Records, float64(st.Records)/aggDone.Seconds(), st.Dropped,
		100*float64(st.Dropped)/float64(sent.Load()), st.Panics)
	t.Logf("drained every second: %d pageviews, %d counter rows; %d pageviews over the collector's cap of %d per drain",
		drainedPV.Load(), drained.Load(), droppedPV.Load(), analytics.DefaultMaxPageviews)
	if st.Panics != 0 {
		t.Fatalf("%d panics", st.Panics)
	}
	if st.Records+st.Dropped != sent.Load() {
		t.Fatalf("processed %d + dropped %d != sent %d", st.Records, st.Dropped, sent.Load())
	}
}

// BenchmarkCaptureParallel measures the capture on many request goroutines at once with
// the real aggregator behind it: the queue send is the only shared operation.
func BenchmarkCaptureParallel(b *testing.B) {
	capture, agg, _ := pipeline(b, func() time.Time { return time.Now().Add(time.Hour) })
	agg.Start()
	defer agg.Stop()
	h := capture.Wrap(htmlHandler())
	r := loadRequest(1)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		rw := &nopWriter{h: http.Header{"Content-Type": {"text/html"}}}
		for pb.Next() {
			h.ServeHTTP(rw, r)
		}
	})
	b.StopTimer()
	b.ReportMetric(float64(capture.Dropped())/float64(b.N)*100, "%dropped")
}

// BenchmarkAggregatorUniqueUAs measures the aggregator's own throughput with every real
// collaborator (UA parser, salt, visits, collector) when every record has a User-Agent
// never seen before: the queue is filled first, then timed while the aggregator empties it.
func BenchmarkAggregatorUniqueUAs(b *testing.B) {
	settings := analytics.NewSettings()
	capture := analytics.NewCapture(b.N)
	collector := analytics.NewCollector(settings, analytics.CollectorOptions{
		MaxPageviews: b.N + 1, Now: func() time.Time { return time.Now().Add(time.Hour) },
	})
	agg := analytics.NewAggregator(capture, analytics.Deps{
		Sites:  sites{"shop.test": "shop.test"},
		Policy: settings,
		Agents: useragent.New(0),
		Hasher: analytics.NewSalt("", nil),
		Visits: analytics.NewVisits(0),
		Sink:   collector,
	})
	h := capture.Wrap(htmlHandler())
	rw := &nopWriter{h: http.Header{"Content-Type": {"text/html"}}}
	for i := range b.N {
		h.ServeHTTP(rw, loadRequest(i))
	}
	b.ReportAllocs()
	b.ResetTimer()
	agg.Start()
	for agg.Stats().Records < uint64(b.N) {
		time.Sleep(time.Millisecond)
	}
	b.StopTimer()
	agg.Stop()
}

// BenchmarkParseUniqueUAs measures the UA parser when every User-Agent is new, the cost
// that bounds the aggregator under a crawl of random User-Agents.
func BenchmarkParseUniqueUAs(b *testing.B) {
	p := useragent.New(0)
	uas := make([]string, 1<<16)
	for i := range uas {
		uas[i] = uniqueUA(i)
	}
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		p.Parse(uas[i&(len(uas)-1)])
		i++
	}
}
