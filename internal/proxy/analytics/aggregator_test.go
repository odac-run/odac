package analytics

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeSites map[string]string

func (f fakeSites) Site(host string) string { return f[host] }

type fakeAgents struct{}

func (fakeAgents) Parse(ua string) Agent {
	switch {
	case ua == "panic":
		panic("parser bug")
	case strings.Contains(ua, "bot"):
		return Agent{Bot: true, BotGroup: "ai", BotName: "TestBot"}
	}
	return Agent{Device: "desktop", OS: "Linux", Browser: "Firefox", BrowserVersion: "140"}
}

type fakeGeo struct{}

func (fakeGeo) Locate(a netip.Addr) Geo {
	if a == netip.MustParseAddr("198.51.100.9") {
		return Geo{Country: "TR", Region: "Istanbul", City: "Istanbul"}
	}
	return Geo{}
}

type fakeHasher struct{}

func (fakeHasher) Visitor(site string, a netip.Addr, ua string, _ time.Time) uint64 {
	return uint64(len(site) + len(a.String()) + len(ua))
}

type fakeVisits struct{}

func (fakeVisits) Visit(visitor uint64, _ time.Time) uint64 { return visitor * 10 }

type pausedPolicy map[string]bool

func (p pausedPolicy) Pageviews(site string) bool { return !p[site] }

// collect copies what a Sink sees, since events are reused.
type collect struct {
	mu     sync.Mutex
	events []Event
	pvs    []Pageview
	got    chan struct{}
}

func (c *collect) Observe(ev *Event) {
	c.mu.Lock()
	cp := *ev
	rec := *ev.Record
	cp.Record = &rec
	if ev.Pageview != nil {
		c.pvs = append(c.pvs, *ev.Pageview)
		cp.Pageview = &c.pvs[len(c.pvs)-1]
	}
	c.events = append(c.events, cp)
	c.mu.Unlock()
	c.got <- struct{}{}
}

func (c *collect) wait(t *testing.T, n int) []Event {
	t.Helper()
	for range n {
		select {
		case <-c.got:
		case <-time.After(5 * time.Second):
			t.Fatal("event never arrived")
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Event(nil), c.events...)
}

func newTestAggregator(t *testing.T, policy Policy) (*Capture, *Aggregator, *collect) {
	t.Helper()
	c := NewCapture(64)
	sink := &collect{got: make(chan struct{}, 64)}
	a := NewAggregator(c, Deps{
		Sites:  fakeSites{"shop.test": "shop.test", "blog.shop.test": "shop.test"},
		Policy: policy,
		Agents: fakeAgents{},
		Geo:    fakeGeo{},
		Hasher: fakeHasher{},
		Visits: fakeVisits{},
		Sink:   sink,
		Logf:   func(string, ...any) {},
	})
	a.Start()
	t.Cleanup(a.Stop)
	return c, a, sink
}

func serveHTML(h http.Handler, url string, mod func(*http.Request)) {
	r := httptest.NewRequest(http.MethodGet, url, nil)
	r.RemoteAddr = "198.51.100.9:4000"
	if mod != nil {
		mod(r)
	}
	h.ServeHTTP(httptest.NewRecorder(), r)
}

func TestAggregatorBuildsSanitizedPageviews(t *testing.T) {
	c, a, sink := newTestAggregator(t, nil)
	h := c.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html>"))
	}))
	serveHTML(h, "http://www.Blog.Shop.test:443/a%0Ab?utm_campaign=launch&email=x%40y.z&ref=hn", func(r *http.Request) {
		r.Header.Set("User-Agent", "Mozilla/5.0 Firefox/140")
		r.Header.Set("Referer", "https://news.ycombinator.com/item?id=1")
		r.Header.Set("Accept-Language", "tr-TR,en;q=0.5")
	})

	ev := sink.wait(t, 1)[0]
	if ev.Site != "shop.test" || ev.Pageview == nil {
		t.Fatalf("event %+v", ev)
	}
	pv := *ev.Pageview
	if pv.T == 0 {
		t.Fatal("no timestamp")
	}
	pv.T, pv.DurationMS = 0, 0
	visitor := uint64(len("shop.test") + len("198.51.100.9") + len("Mozilla/5.0 Firefox/140"))
	want := Pageview{
		Site: "shop.test", Path: "/ab", Referrer: "news.ycombinator.com", UTMSource: "hn", UTMCampaign: "launch",
		Country: "TR", Region: "Istanbul", City: "Istanbul", Lang: "tr", Device: "desktop", OS: "Linux",
		Browser: "Firefox", BrowserVersion: "140", Visitor: visitor, Visit: visitor * 10, Status: http.StatusOK,
	}
	if pv != want {
		t.Fatalf("pageview\n got %+v\nwant %+v", pv, want)
	}

	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"visitor":"`) || !strings.Contains(string(raw), `"utm_source":"hn"`) {
		t.Fatalf("wire shape %s", raw)
	}
	if s := a.Stats(); s.Records != 1 || s.Pageviews != 1 || s.Bots != 0 || s.Unrouted != 0 {
		t.Fatalf("stats %+v", s)
	}
}

func TestAggregatorClassifiesWithoutPageviews(t *testing.T) {
	c, a, sink := newTestAggregator(t, pausedPolicy{"paused.test": true})
	app := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
	})
	html := c.Wrap(app)
	serveHTML(html, "http://shop.test/", func(r *http.Request) { r.Header.Set("User-Agent", "GPTbot/1.0") })
	serveHTML(html, "http://scanner.test/", nil)
	serveHTML(c.WrapTunnel("paused.test", app), "http://paused.test/", nil)

	events := sink.wait(t, 3)
	for _, ev := range events {
		if ev.Pageview != nil {
			t.Fatalf("pageview for %s %+v", ev.Record.Host, ev.Pageview)
		}
	}
	if !events[0].Agent.Bot || events[1].Site != "" || events[2].Site != "paused.test" {
		t.Fatalf("events %+v", events)
	}
	if s := a.Stats(); s.Records != 3 || s.Pageviews != 0 || s.Bots != 1 || s.Unrouted != 1 {
		t.Fatalf("stats %+v", s)
	}
}

func TestAggregatorSurvivesACollaboratorPanic(t *testing.T) {
	c, a, sink := newTestAggregator(t, nil)
	h := c.Wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	serveHTML(h, "http://shop.test/", func(r *http.Request) { r.Header.Set("User-Agent", "panic") })
	serveHTML(h, "http://shop.test/", nil)
	sink.wait(t, 1)
	if s := a.Stats(); s.Panics != 1 || s.Records != 2 {
		t.Fatalf("stats %+v", s)
	}
}

func TestAggregatorDefaultsAndLifecycle(t *testing.T) {
	c := NewCapture(1)
	a := NewAggregator(c, Deps{})
	a.Stop() // before Start: a no-op
	a.Start()
	a.Start()
	c.Wrap(http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	deadline := time.Now().Add(5 * time.Second)
	for a.Stats().Records == 0 {
		if time.Now().After(deadline) {
			t.Fatal("record never processed")
		}
		time.Sleep(time.Millisecond)
	}
	a.Stop()
	a.Stop()
	a.Start() // restartable
	a.Stop()
	if s := a.Stats(); s.Unrouted != 1 || s.Pageviews != 0 {
		t.Fatalf("stats %+v", s)
	}
}

func TestAggregatorSkipsLookupOfImpossibleHosts(t *testing.T) {
	c := NewCapture(1)
	looked := make(chan string, 1)
	a := NewAggregator(c, Deps{Sites: siteFunc(func(h string) string { looked <- h; return "" })})
	rec := Record{Host: strings.Repeat("a.", 2000) + "test"}
	a.process(&rec)
	select {
	case h := <-looked:
		t.Fatalf("looked up a %d byte host", len(h))
	default:
	}
}

type siteFunc func(string) string

func (f siteFunc) Site(h string) string { return f(h) }

// FuzzAggregatorProcess runs hostile requests through the whole aggregator: nothing may
// panic, and a pageview carries only sanitized values.
func FuzzAggregatorProcess(f *testing.F) {
	f.Add("shop.test", "/a", "utm_source=x", "https://r.test/", "en", "UA", "198.51.100.9:1", "text/html")
	f.Add("www.SHOP.test:1", "/\xff\x00", "ref=%zz&source=%00", "x://[", "\xff", "", "[::1", "TEXT/HTML;")
	f.Fuzz(func(t *testing.T, host, path, query, referer, lang, ua, addr, ct string) {
		var got *Pageview
		a := NewAggregator(NewCapture(1), Deps{
			Sites: fakeSites{"shop.test": "shop.test"},
			Sink:  sinkFunc(func(ev *Event) { got = ev.Pageview }),
		})
		rec := Record{
			Method: http.MethodGet, Status: http.StatusOK, Host: host, Path: path, RawQuery: query,
			Referer: referer, AcceptLanguage: lang, UserAgent: ua, RemoteAddr: addr, ContentType: ct,
		}
		a.process(&rec)
		if got == nil {
			return
		}
		checkClean(t, "path", got.Path, MaxPathBytes)
		for _, v := range []string{got.UTMSource, got.UTMMedium, got.UTMCampaign, got.UTMTerm, got.UTMContent} {
			checkClean(t, "utm", v, MaxUTMBytes)
		}
		checkClean(t, "referrer", got.Referrer, maxHostBytes)
		checkClean(t, "lang", got.Lang, 3)
	})
}

type sinkFunc func(*Event)

func (f sinkFunc) Observe(ev *Event) { f(ev) }

type countingGeo struct {
	fakeGeo
	calls int
}

func (g *countingGeo) Locate(a netip.Addr) Geo { g.calls++; return g.fakeGeo.Locate(a) }

// TestAggregatorBotCountryOnly checks D23: a bot request to a served site carries its
// GeoIP country and nothing finer; a human request outside a pageview, and a bot to an
// unrouted host, cost no lookup and carry no country.
func TestAggregatorBotCountryOnly(t *testing.T) {
	geo := &countingGeo{}
	var got []Event
	a := NewAggregator(NewCapture(1), Deps{
		Sites: fakeSites{"shop.test": "shop.test"}, Agents: fakeAgents{}, Geo: geo,
		Sink: sinkFunc(func(ev *Event) { got = append(got, *ev) }),
	})
	process := func(host, ua, ct string) {
		rec := Record{Method: http.MethodGet, Status: 200, Host: host, Path: "/", RemoteAddr: "198.51.100.9:4000", UserAgent: ua, ContentType: ct}
		a.process(&rec)
	}
	process("shop.test", "testbot/1.0", "text/html")
	process("shop.test", "Firefox", "text/javascript")
	process("scanner.test", "testbot/1.0", "text/html")
	if len(got) != 3 || got[0].Country != "TR" || got[1].Country != "" || got[2].Country != "" {
		t.Fatalf("countries %q %q %q", got[0].Country, got[1].Country, got[2].Country)
	}
	if geo.calls != 1 {
		t.Fatalf("%d lookups, want 1 (the routed bot)", geo.calls)
	}
	process("shop.test", "Firefox", "text/html") // a pageview: its location stays in the Pageview
	if ev := got[3]; ev.Pageview == nil || ev.Country != "" || geo.calls != 2 {
		t.Fatalf("pageview event %+v, %d lookups", ev, geo.calls)
	}
}
