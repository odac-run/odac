package analytics_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"odac/internal/proxy/analytics"
	"odac/internal/proxy/analytics/geoip"
	"odac/internal/proxy/analytics/useragent"
	"odac/internal/proxy/config"
)

type sites map[string]string

func (s sites) Site(host string) string { return s[host] }

const firefox = "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0"

func pipeline(t testing.TB, now func() time.Time) (*analytics.Capture, *analytics.Aggregator, *analytics.Control) {
	settings := analytics.NewSettings()
	settings.Update(map[string]config.Website{"shop.test": {Analytics: &config.WebsiteAnalytics{Bucket: 60}}}, nil)
	capture := analytics.NewCapture(0)
	geo := geoip.New(nil)
	collector := analytics.NewCollector(settings, analytics.CollectorOptions{QueueDropped: capture.Dropped, Now: now, Geo: geo})
	agg := analytics.NewAggregator(capture, analytics.Deps{
		Sites:  sites{"shop.test": "shop.test"},
		Policy: settings,
		Agents: useragent.New(0),
		Geo:    geo,
		Hasher: analytics.NewSalt(filepath.Join(t.TempDir(), "analytics_salt"), nil),
		Visits: analytics.NewVisits(0),
		Sink:   collector,
	})
	return capture, agg, &analytics.Control{Settings: settings, Collector: collector, Geo: geo}
}

// TestPipeline runs real requests through capture, the aggregator with every A2
// collaborator, and a drain.
func TestPipeline(t *testing.T) {
	capture, agg, ctl := pipeline(t, func() time.Time { return time.Now().Add(time.Hour) })
	agg.Start()
	defer agg.Stop()
	h := capture.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing":
			http.NotFound(w, r)
		default:
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html></html>"))
		}
	}))
	do := func(path, ua, ref string) {
		r := httptest.NewRequest(http.MethodGet, "http://shop.test"+path, nil)
		r.RemoteAddr = "198.51.100.9:4000"
		r.Header.Set("User-Agent", ua)
		r.Header.Set("Referer", ref)
		r.Header.Set("Accept-Language", "tr-TR,tr;q=0.9")
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	do("/blog/x?utm_source=hn&token=secret", firefox, "https://news.ycombinator.com/item?id=1")
	do("/blog/y", firefox, "https://shop.test/blog/x")
	do("/", "Mozilla/5.0 (compatible; GPTBot/1.2; +https://openai.com/gptbot)", "")
	do("/missing", firefox, "https://old.example.org/links")

	deadline := time.Now().Add(5 * time.Second)
	for agg.Stats().Records < 4 {
		if time.Now().After(deadline) {
			t.Fatal("records not processed")
		}
		time.Sleep(5 * time.Millisecond)
	}

	rec := httptest.NewRecorder()
	if err := ctl.WriteDrain(rec); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	for _, leak := range []string{"198.51.100.9", "Mozilla", "secret", "item?id", "/links", "Gecko"} {
		if strings.Contains(body, leak) {
			t.Fatalf("drain carries %q: %s", leak, body)
		}
	}
	var b analytics.Batch
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if len(b.Pageviews) != 2 {
		t.Fatalf("%d pageviews: %+v", len(b.Pageviews), b.Pageviews)
	}
	pv := b.Pageviews[0]
	if pv.Path != "/blog/x" || pv.UTMSource != "hn" || pv.Referrer != "news.ycombinator.com" || pv.Lang != "tr" ||
		pv.Device != "desktop" || pv.OS != "Linux" || pv.Browser != "Firefox" || pv.BrowserVersion != "140" ||
		pv.Visitor == 0 || pv.Visit == 0 {
		t.Fatalf("pageview %+v", pv)
	}
	if second := b.Pageviews[1]; second.Visitor != pv.Visitor || second.Visit != pv.Visit || second.Referrer != "" {
		t.Fatalf("second pageview not in the same visit: %+v", second)
	}
	if len(b.Bots) != 1 || b.Bots[0].Name != "GPTBot" || b.Bots[0].Group != "ai" || b.Bots[0].Bucket != 60 ||
		b.Bots[0].Path != "/" || b.Bots[0].Status != 200 || b.Bots[0].Country != "" {
		t.Fatalf("bots %+v", b.Bots)
	}
	if len(b.NotFound) != 1 || b.NotFound[0].Path != "/missing" || b.NotFound[0].Referrer != "old.example.org" {
		t.Fatalf("notfound %+v", b.NotFound)
	}
	var count uint64
	for _, r := range b.Health {
		count += r.Count
	}
	if count != 4 {
		t.Fatalf("health counts %d requests", count)
	}
}

func benchRecord(ua string) *analytics.Record {
	return &analytics.Record{
		Start: time.Now(), Duration: 3 * time.Millisecond, Method: http.MethodGet, Host: "shop.test",
		Path: "/blog/post", RawQuery: "utm_source=news", RemoteAddr: "198.51.100.9:4000", UserAgent: ua,
		Referer: "https://news.ycombinator.com/", AcceptLanguage: "en-US,en;q=0.5", Status: http.StatusOK,
		ContentType: "text/html", Bytes: 5000,
	}
}

// BenchmarkPipelinePageview is the aggregator goroutine's cost for one pageview with
// every collaborator: UA parse (cached), GeoIP (no file), visitor hash, visit, collector.
// The collector's buffer is drained now and then, as odac-server does.
func BenchmarkPipelinePageview(b *testing.B) {
	_, agg, ctl := pipeline(b, time.Now)
	rec := benchRecord(firefox)
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		analytics.Process(agg, rec)
		if i++; i%50000 == 0 {
			ctl.Collector.Drain()
		}
	}
}

// BenchmarkPipelineAsset is the same for a request that only feeds the health counters.
func BenchmarkPipelineAsset(b *testing.B) {
	_, agg, _ := pipeline(b, time.Now)
	rec := benchRecord(firefox)
	rec.Path = "/static/app.js"
	rec.ContentType = "text/javascript"
	b.ReportAllocs()
	for b.Loop() {
		analytics.Process(agg, rec)
	}
}

// BenchmarkPipelineBot is the same for a crawler request: UA parse (cached), the bot's
// GeoIP country (no file) and its bot counter.
func BenchmarkPipelineBot(b *testing.B) {
	_, agg, _ := pipeline(b, time.Now)
	rec := benchRecord("Mozilla/5.0 (compatible; GPTBot/1.2; +https://openai.com/gptbot)")
	b.ReportAllocs()
	for b.Loop() {
		analytics.Process(agg, rec)
	}
}

// BenchmarkPipelineLive is the same for a request that is not a pageview but is sampled
// for the live map (D24): a JSON answer. A sample overwrites a ring slot, so it
// allocates nothing; drains (as odac-server runs them) empty the ring now and then.
func BenchmarkPipelineLive(b *testing.B) {
	_, agg, ctl := pipeline(b, time.Now)
	rec := benchRecord(firefox)
	rec.Path = "/api/cart"
	rec.ContentType = "application/json"
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		analytics.Process(agg, rec)
		if i++; i%50000 == 0 {
			ctl.Collector.Drain()
		}
	}
}
