package analytics

import (
	"net/http"
	"net/url"
	"testing"
)

type discardWriter struct{ h http.Header }

func (d *discardWriter) Header() http.Header         { return d.h }
func (d *discardWriter) WriteHeader(int)             {}
func (d *discardWriter) Write(b []byte) (int, error) { return len(b), nil }

func benchRequest() *http.Request {
	u, _ := url.Parse("http://shop.test/blog/post?utm_source=news")
	return &http.Request{
		Method: http.MethodGet, URL: u, Host: "shop.test", RemoteAddr: "198.51.100.9:4000",
		Header: http.Header{
			"User-Agent":      {"Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0"},
			"Referer":         {"https://news.ycombinator.com/"},
			"Accept-Language": {"en-US,en;q=0.5"},
			"Accept":          {"text/html,application/xhtml+xml"},
			"Sec-Fetch-Dest":  {"document"},
		},
	}
}

// BenchmarkCapture measures what the capture adds to every request: the one allocation
// of its writer (which holds the record) and a non-blocking queue send, with the real
// aggregator draining behind it. The benchmark outruns the aggregator, so some sends
// find the queue full; that path is the cheaper one.
func BenchmarkCapture(b *testing.B) {
	c := NewCapture(DefaultQueueSize)
	a := NewAggregator(c, Deps{Sites: fakeSites{"shop.test": "shop.test"}})
	a.Start()
	defer a.Stop()
	body := []byte("<html></html>")
	h := c.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write(body)
	}))
	r := benchRequest()
	w := &discardWriter{h: http.Header{"Content-Type": {"text/html"}}}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		h.ServeHTTP(w, r)
	}
}

// BenchmarkAggregatorPageview measures the aggregator's own work on a pageview with the
// A1 stand-ins (no UA parsing, GeoIP or hashing yet).
func BenchmarkAggregatorPageview(b *testing.B) {
	a := NewAggregator(NewCapture(1), Deps{Sites: fakeSites{"shop.test": "shop.test"}})
	r := benchRequest()
	rec := Record{
		Method: r.Method, Host: r.Host, Path: r.URL.Path, RawQuery: r.URL.RawQuery, RemoteAddr: r.RemoteAddr,
		UserAgent: r.Header.Get("User-Agent"), Referer: r.Header.Get("Referer"),
		AcceptLanguage: r.Header.Get("Accept-Language"), Status: http.StatusOK, ContentType: "text/html",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		a.process(&rec)
	}
}
