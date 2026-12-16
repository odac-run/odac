package analytics

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"odac/internal/proxy/config"
)

// t0 is the start of a 300 s and a 60 s bucket.
var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

type fakeClock struct{ now atomic.Int64 }

func (c *fakeClock) Now() time.Time   { return time.Unix(0, c.now.Load()) }
func (c *fakeClock) set(t time.Time)  { c.now.Store(t.UnixNano()) }
func newClock(t time.Time) *fakeClock { c := &fakeClock{}; c.set(t); return c }
func boolp(b bool) *bool              { return &b }
func settingsFor(m map[string]config.Website) *Settings {
	s := NewSettings()
	s.Update(m, nil)
	return s
}

func event(site, path string, status int, at time.Time, d time.Duration) *Event {
	return &Event{
		Site: site,
		Record: &Record{
			Start: at, Duration: d, TTFB: d, Status: status, Path: path, Method: "GET", Host: site,
			ContentType: "text/html; charset=utf-8", Bytes: 100,
		},
	}
}

func TestCollectorHealthTopN(t *testing.T) {
	clock := newClock(t0)
	sites := settingsFor(map[string]config.Website{"a.test": {Analytics: &config.WebsiteAnalytics{Top: 2, Bucket: 60}}})
	c := NewCollector(sites, CollectorOptions{Now: clock.Now})

	counts := map[string]int{"/a": 5, "/b": 3, "/c": 1, "/d": 1}
	for p, n := range counts {
		for range n {
			c.Observe(event("a.test", p, 200, t0, 5*time.Millisecond))
		}
	}
	c.Observe(event("a.test", "/a", 500, t0, 3*time.Second))
	asset := event("a.test", "/app.js", 200, t0.Add(10*time.Second), 40*time.Millisecond)
	asset.Record.ContentType = "text/javascript"
	asset.Record.Bytes = 1000
	c.Observe(asset)
	c.Observe(event("a.test", "/aborted", 0, t0, time.Millisecond))

	// Still open: the bucket ends at t0+60 s and has a grace period.
	clock.set(t0.Add(60 * time.Second))
	if b := c.Drain(); len(b.Health) != 0 {
		t.Fatalf("open bucket drained: %+v", b.Health)
	}
	clock.set(t0.Add(66 * time.Second))
	b := c.Drain()

	got := map[string]HealthRow{}
	for _, r := range b.Health {
		if r.T != t0.UnixMilli() || r.Bucket != 60 || r.Site != "a.test" {
			t.Fatalf("row %+v", r)
		}
		got[fmt.Sprintf("%s %d %s", r.Path, r.Status, r.Kind)] = r
	}
	want := map[string]uint64{"/a 200 html": 5, "/a 500 html": 1, "/b 200 html": 3, "* 200 html": 2, "* 200 js": 1, "* 499 html": 1}
	if len(got) != len(want) {
		t.Fatalf("rows %v, want %v", got, want)
	}
	for k, n := range want {
		if got[k].Count != n {
			t.Errorf("%s: count %d, want %d", k, got[k].Count, n)
		}
	}
	a := got["/a 200 html"]
	if a.Bytes != 500 || a.DurationMS != 25 || a.Latency != [10]uint64{5} {
		t.Errorf("/a row %+v", a)
	}
	if slow := got["/a 500 html"]; slow.Latency[8] != 1 || slow.DurationMS != 3000 {
		t.Errorf("3 s request in latency %v", slow.Latency)
	}
	if js := got["* 200 js"]; js.Latency[2] != 1 || js.Bytes != 1000 {
		t.Errorf("js row %+v", js)
	}
	if b := c.Drain(); len(b.Health) != 0 {
		t.Fatal("drain did not clear")
	}
}

func TestCollectorLatencyBounds(t *testing.T) {
	var h healthStats
	for i, d := range []time.Duration{0, 10 * time.Millisecond, 11 * time.Millisecond, 5 * time.Second, time.Hour} {
		h.add(0, d)
		_ = i
	}
	if h.latency != [10]uint64{2, 1, 0, 0, 0, 0, 0, 0, 1, 1} {
		t.Fatalf("latency %v", h.latency)
	}
}

func TestCollectorNotFoundAndBots(t *testing.T) {
	clock := newClock(t0)
	sites := settingsFor(map[string]config.Website{"a.test": {Analytics: &config.WebsiteAnalytics{Top: 2}}})
	c := NewCollector(sites, CollectorOptions{Now: clock.Now})
	miss := func(path, ref string, n int) {
		for range n {
			ev := event("a.test", path, 404, t0, time.Millisecond)
			ev.Record.Referer = ref
			ev.Record.ContentType = ""
			c.Observe(ev)
		}
	}
	miss("/old", "https://news.example.org/post?id=1", 3)
	miss("/old", "https://a.test/blog", 2)
	miss("/gone", "", 1)
	crawler := event("a.test", "/wp-login.php", 404, t0, time.Millisecond)
	crawler.Agent = Agent{Bot: true, BotGroup: "seo", BotName: "AhrefsBot"}
	crawler.Record.ContentType = ""
	for range 5 {
		c.Observe(crawler) // a bot's 404s are in bots and health, never in notfound
	}
	bot := event("a.test", "/", 200, t0, time.Millisecond)
	bot.Agent = Agent{Bot: true, BotGroup: "ai", BotName: "GPTBot"}
	c.Observe(bot)
	c.Observe(bot)

	clock.set(t0.Add(time.Hour))
	b := c.Drain()
	want := []NotFoundRow{
		{T: t0.UnixMilli(), Bucket: 300, Site: "a.test", Path: "/old", Referrer: "news.example.org", Count: 3},
		{T: t0.UnixMilli(), Bucket: 300, Site: "a.test", Path: "/old", Referrer: SelfReferrer, Count: 2},
	}
	if !reflect.DeepEqual(b.NotFound, want) {
		t.Fatalf("notfound %+v, want %+v", b.NotFound, want)
	}
	if len(b.Bots) != 2 {
		t.Fatalf("bots %+v", b.Bots)
	}
	for _, r := range b.Bots {
		ok := r == (BotRow{T: t0.UnixMilli(), Bucket: 300, Site: "a.test", Group: "ai", Name: "GPTBot", Path: "/", Status: 200, Count: 2}) ||
			r == (BotRow{T: t0.UnixMilli(), Bucket: 300, Site: "a.test", Group: "seo", Name: "AhrefsBot", Path: "/wp-login.php", Status: 404, Count: 5})
		if !ok {
			t.Fatalf("bot row %+v", r)
		}
	}
	var crawled uint64
	for _, r := range b.Health {
		if r.Status == 404 {
			crawled += r.Count
		}
	}
	if crawled != 11 {
		t.Fatalf("404 health count %d, want 11 (6 human, 5 bot)", crawled)
	}
	for _, r := range b.Health {
		if r.Status == 404 && r.Kind != "other" {
			t.Fatalf("bodiless 404 kind %q", r.Kind)
		}
	}
}

func TestCollectorSiteSettings(t *testing.T) {
	clock := newClock(t0)
	sites := settingsFor(map[string]config.Website{
		"off.test":    {Analytics: &config.WebsiteAnalytics{On: boolp(false)}},
		"paused.test": {Analytics: &config.WebsiteAnalytics{Pageviews: boolp(false)}},
	})
	if sites.Pageviews("off.test") || sites.Pageviews("paused.test") || !sites.Pageviews("other.test") {
		t.Fatal("policy")
	}
	c := NewCollector(sites, CollectorOptions{Now: clock.Now})
	c.Observe(event("off.test", "/", 200, t0, 0))
	c.Observe(event("paused.test", "/", 200, t0, 0))
	c.Observe(event("", "/", 200, t0, 0))
	clock.set(t0.Add(time.Hour))
	b := c.Drain()
	if len(b.Health) != 1 || b.Health[0].Site != "paused.test" {
		t.Fatalf("health %+v", b.Health)
	}
}

func TestSettingsDefaults(t *testing.T) {
	var cfg config.Config
	err := json.Unmarshal([]byte(`{"analytics":{"geo":"/geo/city.mmdb"},"domains":{
		"a.test":{"domain":"a.test"},
		"b.test":{"analytics":{"on":true,"pageviews":false,"bucket":60,"top":50}},
		"c.test":{"analytics":{"bucket":17,"top":100000}},
		"*.d.test":{"analytics":{"on":false}}}}`), &cfg)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Analytics == nil || cfg.Analytics.Geo != "/geo/city.mmdb" {
		t.Fatalf("geo %+v", cfg.Analytics)
	}
	s := settingsFor(cfg.Domains)
	cases := map[string]SiteSettings{
		"a.test":    DefaultSiteSettings,
		"b.test":    {On: true, Pageviews: false, Bucket: 60, Top: 50},
		"c.test":    {On: true, Pageviews: true, Bucket: 300, Top: MaxTop},
		"*.d.test":  {On: false, Pageviews: true, Bucket: 300, Top: 10},
		"none.test": DefaultSiteSettings,
	}
	for site, want := range cases {
		if got := s.Site(site); got != want {
			t.Errorf("%s: %+v, want %+v", site, got, want)
		}
	}
	if DefaultSiteSettings != (SiteSettings{On: true, Pageviews: true, Bucket: 300, Top: 10}) {
		t.Fatal("defaults drifted from §9.4")
	}
}

func TestSettingsTunnels(t *testing.T) {
	var cfg config.Config
	err := json.Unmarshal([]byte(`{"domains":{"both.test":{"analytics":{"bucket":60,"top":20}}},"tunnels":[
		{"domain":"t.test","analytics":{"on":true,"pageviews":false,"bucket":60,"top":50}},
		{"domain":"plain.test"},
		{"domain":"both.test","analytics":{"on":false}}]}`), &cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := NewSettings()
	s.Update(cfg.Domains, cfg.Tunnels)
	cases := map[string]SiteSettings{
		"t.test":     {On: true, Pageviews: false, Bucket: 60, Top: 50},
		"plain.test": DefaultSiteSettings,
		// A domain record of the same name wins over the tunnel's block.
		"both.test": {On: true, Pageviews: true, Bucket: 60, Top: 20},
	}
	for site, want := range cases {
		if got := s.Site(site); got != want {
			t.Errorf("%s: %+v, want %+v", site, got, want)
		}
	}

	// A tunnel's records carry its domain as their site, so its bucket applies.
	c := NewCollector(s, CollectorOptions{Now: newClock(t0.Add(2 * time.Minute)).Now})
	ev := event("t.test", "/", 200, t0.Add(30*time.Second), time.Millisecond)
	ev.Record.Tunnel = true
	c.Observe(ev)
	b := c.Drain()
	if len(b.Health) != 1 || b.Health[0].Bucket != 60 || b.Health[0].T != t0.UnixMilli() {
		t.Fatalf("tunnel health rows %+v", b.Health)
	}
}

func TestCollectorBounds(t *testing.T) {
	clock := newClock(t0)
	var queued atomic.Uint64
	queued.Store(7)
	c := NewCollector(NewSettings(), CollectorOptions{
		Now: clock.Now, MaxPageviews: 2, MaxRows: 3, QueueDropped: queued.Load,
	})
	for i := range 5 {
		ev := event("a.test", fmt.Sprintf("/p%d", i), 200+i, t0, 0)
		ev.Pageview = &Pageview{Site: "a.test", Path: "/p"}
		c.Observe(ev)
	}
	queued.Store(10)
	clock.set(t0.Add(time.Hour))
	b := c.Drain()
	if len(b.Pageviews) != 2 || b.Dropped.Pageviews != 3 {
		t.Fatalf("pageviews %d dropped %d", len(b.Pageviews), b.Dropped.Pageviews)
	}
	if len(b.Health) != 3 || b.Dropped.Health != 2+3 {
		t.Fatalf("health %d dropped %d (2 rows over the cap, 3 queue drops)", len(b.Health), b.Dropped.Health)
	}
	b = c.Drain()
	if b.Dropped != (Dropped{}) {
		t.Fatalf("drop counters not reset: %+v", b.Dropped)
	}
}

func TestCollectorPathCap(t *testing.T) {
	clock := newClock(t0)
	c := NewCollector(NewSettings(), CollectorOptions{Now: clock.Now})
	for i := range maxPathsPerBucket + 100 {
		c.Observe(event("a.test", fmt.Sprintf("/scan/%d", i), 404, t0, 0))
	}
	if c.openPaths != maxPathsPerBucket {
		t.Fatalf("%d paths held", c.openPaths)
	}
	clock.set(t0.Add(time.Hour))
	b := c.Drain()
	var total uint64
	for _, r := range b.Health {
		total += r.Count
	}
	if total != maxPathsPerBucket+100 || len(b.Health) != DefaultTop+1 {
		t.Fatalf("%d rows counting %d requests", len(b.Health), total)
	}
	if len(b.NotFound) != DefaultTop {
		t.Fatalf("%d notfound rows", len(b.NotFound))
	}
	if c.openPaths != 0 || len(c.open) != 0 {
		t.Fatal("closed bucket kept")
	}
}

// TestCollectorSweepsWithoutDrain checks that buckets close while recording, so an
// undrained proxy holds closed rows (bounded) rather than ever more open buckets.
func TestCollectorSweepsWithoutDrain(t *testing.T) {
	c := NewCollector(NewSettings(), CollectorOptions{})
	for i := range 100 {
		c.Observe(event("a.test", "/", 200, t0.Add(time.Duration(i)*10*time.Minute), 0))
	}
	if len(c.open) > 2 {
		t.Fatalf("%d buckets open", len(c.open))
	}
}

func TestCollectorOwnsStrings(t *testing.T) {
	c := NewCollector(NewSettings(), CollectorOptions{})
	path := strings.Repeat("/x", 4)
	ev := event("a.test", path, 200, t0, 0)
	ev.Pageview = &Pageview{Site: "a.test", Path: path, Referrer: path[:2]}
	c.Observe(ev)
	pv := c.out.Pageviews[0]
	if unsafe.StringData(pv.Path) == unsafe.StringData(path) || unsafe.StringData(pv.Referrer) == unsafe.StringData(path) {
		t.Fatal("buffered pageview points into the request")
	}
	for p := range c.open[bucketKey{"a.test", t0.UnixMilli(), 300}].paths {
		if unsafe.StringData(p) == unsafe.StringData(path) {
			t.Fatal("health path points into the request")
		}
	}
}

func TestDrainJSONShape(t *testing.T) {
	clock := newClock(t0)
	c := NewCollector(NewSettings(), CollectorOptions{Now: clock.Now})
	var empty bytes.Buffer
	if err := c.WriteDrain(&empty); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(empty.String()); got != `{"v":1,"pageviews":[],"health":[],"notfound":[],"bots":[],"live":[],"dropped":{"pageviews":0,"health":0}}` {
		t.Fatalf("empty drain %s", got)
	}

	ev := event("a.test", "/x", 200, t0, 0)
	ev.Pageview = &Pageview{T: 1, Site: "a.test", Path: "/x", Device: "desktop", Visitor: 18446744073709551615, Visit: 1, Status: 200}
	c.Observe(ev)
	clock.set(t0.Add(time.Hour))
	var out bytes.Buffer
	c.WriteDrain(&out)
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	pv := m["pageviews"].([]any)[0].(map[string]any)
	if pv["visitor"] != "18446744073709551615" || pv["visit"] != "1" {
		t.Fatalf("ids not decimal strings: %v %v", pv["visitor"], pv["visit"])
	}
	keys := func(m map[string]any) []string {
		var k []string
		for key := range m {
			k = append(k, key)
		}
		sort.Strings(k)
		return k
	}
	wantPV := []string{"browser", "browser_version", "city", "country", "device", "duration_ms", "lang", "os", "os_version",
		"path", "referrer", "region", "site", "status", "t", "utm_campaign", "utm_content", "utm_medium", "utm_source",
		"utm_term", "visit", "visitor"}
	if !reflect.DeepEqual(keys(pv), wantPV) {
		t.Fatalf("pageview keys %v", keys(pv))
	}
	h := m["health"].([]any)[0].(map[string]any)
	if !reflect.DeepEqual(keys(h), []string{"bucket", "bytes", "count", "duration_ms", "kind", "latency", "path", "site", "status", "t"}) {
		t.Fatalf("health keys %v", keys(h))
	}
	if len(h["latency"].([]any)) != 10 {
		t.Fatal("latency is not 10 buckets")
	}

	c.Observe(botEvent("GPTBot", "/x", 200, "US"))
	out.Reset()
	c.WriteDrain(&out)
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	bot := m["bots"].([]any)[0].(map[string]any)
	if !reflect.DeepEqual(bot, map[string]any{
		"t": float64(t0.UnixMilli()), "bucket": 300.0, "site": "a.test", "group": "ai", "name": "GPTBot",
		"path": "/x", "status": 200.0, "country": "US", "count": 1.0,
	}) {
		t.Fatalf("bot row %v", bot)
	}
}

// TestCollectorConcurrentDrain records from one goroutine (the aggregator) while another
// drains (the control API), for -race, and checks no count is lost or doubled.
func TestCollectorConcurrentDrain(t *testing.T) {
	clock := newClock(t0)
	c := NewCollector(NewSettings(), CollectorOptions{Now: clock.Now})
	const n = 20000
	var wg sync.WaitGroup
	done := make(chan struct{})
	var health, pageviews uint64
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			b := c.Drain()
			for _, r := range b.Health {
				health += r.Count
			}
			pageviews += uint64(len(b.Pageviews))
		}
	}()
	for i := range n {
		at := t0.Add(time.Duration(i) * 50 * time.Millisecond)
		clock.set(at)
		ev := event("a.test", fmt.Sprintf("/%d", i%30), 200, at, 0)
		ev.Pageview = &Pageview{Site: "a.test", Path: "/"}
		c.Observe(ev)
	}
	close(done)
	wg.Wait()
	clock.set(t0.Add(48 * time.Hour))
	b := c.Drain()
	for _, r := range b.Health {
		health += r.Count
	}
	pageviews += uint64(len(b.Pageviews))
	if health != n || pageviews != n {
		t.Fatalf("health %d pageviews %d, want %d each", health, pageviews, n)
	}
}

func TestKindOf(t *testing.T) {
	cases := []struct{ ct, path, want string }{
		{"text/html; charset=utf-8", "/", "html"},
		{"application/xhtml+xml", "/", "html"},
		{"text/css", "/", "css"},
		{"application/javascript", "/", "js"},
		{"text/javascript;charset=utf-8", "/", "js"},
		{"application/json", "/", "json"},
		{"application/ld+json", "/", "json"},
		{"image/webp", "/", "img"},
		{"font/woff2", "/", "font"},
		{"application/font-woff", "/", "font"},
		{"video/mp4", "/", "media"},
		{"application/vnd.apple.mpegurl", "/", "media"},
		{"application/octet-stream", "/a.js", "other"},
		{"", "/a.JS", "js"},
		{"", "/logo.svg", "img"},
		{"", "/page.html", "html"},
		{"", "/about", "other"},
		{"", "/", "other"},
	}
	for _, tc := range cases {
		if got := kindOf(tc.ct, tc.path); got != tc.want {
			t.Errorf("kindOf(%q, %q) = %q, want %q", tc.ct, tc.path, got, tc.want)
		}
	}
}

func botEvent(name, path string, status int, country string) *Event {
	ev := event("a.test", path, status, t0, time.Millisecond)
	ev.Agent = Agent{Bot: true, BotGroup: "ai", BotName: name}
	ev.Country = country
	return ev
}

func botRows(t *testing.T, rows []BotRow) map[string]uint64 {
	t.Helper()
	got := map[string]uint64{}
	for _, r := range rows {
		if r.T != t0.UnixMilli() || r.Bucket != 300 || r.Site != "a.test" || r.Group != "ai" {
			t.Fatalf("row %+v", r)
		}
		k := fmt.Sprintf("%s %s %d %s", r.Name, r.Path, r.Status, r.Country)
		if _, dup := got[k]; dup {
			t.Fatalf("row %s twice", k)
		}
		got[k] = r.Count
	}
	return got
}

// TestCollectorBotDimensions checks the D23 key: (group, name, path, status, country),
// a path sanitized as health's, 0 counted as 499 and an impossible code counted nowhere.
func TestCollectorBotDimensions(t *testing.T) {
	clock := newClock(t0)
	c := NewCollector(NewSettings(), CollectorOptions{Now: clock.Now})
	for _, ev := range []*Event{
		botEvent("GPTBot", "/a", 200, "US"),
		botEvent("GPTBot", "/a", 200, "US"),
		botEvent("GPTBot", "/a", 200, "DE"),
		botEvent("GPTBot", "/a", 304, "US"),
		botEvent("GPTBot", "/b", 200, "US"),
		botEvent("GPTBot", "/reset/550e8400-e29b-41d4-a716-446655440000", 200, ""),
		botEvent("GPTBot", "/gone", 0, "US"),
		botEvent("GPTBot", "/odd", 799, "US"),
		botEvent("ClaudeBot", "/a", 200, "US"),
		botEvent("", "/a", 200, "US"), // a bot without a name is not counted as one
	} {
		c.Observe(ev)
	}
	clock.set(t0.Add(time.Hour))
	b := c.Drain()
	want := map[string]uint64{
		"GPTBot /a 200 US": 2, "GPTBot /a 200 DE": 1, "GPTBot /a 304 US": 1, "GPTBot /b 200 US": 1,
		"GPTBot /reset/:id 200 ": 1, "GPTBot /gone 499 US": 1, "ClaudeBot /a 200 US": 1,
	}
	if got := botRows(t, b.Bots); !reflect.DeepEqual(got, want) {
		t.Fatalf("bot rows %v, want %v", got, want)
	}
	for _, r := range b.Health {
		if r.Status == 799 {
			t.Fatalf("health counted an impossible code: %+v", r)
		}
	}
}

// TestCollectorBotTopPaths checks the per-bot cap: each bot keeps its own top `top`
// paths (ties by path), the rest fold into "*" with status and country kept, and every
// bot's rows add up to its requests.
func TestCollectorBotTopPaths(t *testing.T) {
	clock := newClock(t0)
	sites := settingsFor(map[string]config.Website{"a.test": {Analytics: &config.WebsiteAnalytics{Top: 2}}})
	c := NewCollector(sites, CollectorOptions{Now: clock.Now})
	observe := func(name, path string, status int, country string, n int) {
		for range n {
			c.Observe(botEvent(name, path, status, country))
		}
	}
	observe("GPTBot", "/a", 200, "US", 5)
	observe("GPTBot", "/c", 200, "US", 3) // ties with /b, loses by path
	observe("GPTBot", "/b", 200, "US", 2)
	observe("GPTBot", "/b", 404, "DE", 1)
	observe("GPTBot", "/d", 200, "US", 1)
	observe("GPTBot", "/e", 200, "DE", 2)
	observe("GPTBot", "/f", 200, "DE", 1)
	// Another bot ranks its own paths: /x is its top path although GPTBot never asked.
	observe("ClaudeBot", "/x", 200, "US", 4)
	observe("ClaudeBot", "/a", 200, "US", 1)
	observe("ClaudeBot", "/y", 500, "", 1)

	clock.set(t0.Add(time.Hour))
	b := c.Drain()
	want := map[string]uint64{
		"GPTBot /a 200 US": 5, "GPTBot /b 200 US": 2, "GPTBot /b 404 DE": 1,
		"GPTBot * 200 US": 4, "GPTBot * 200 DE": 3,
		"ClaudeBot /x 200 US": 4, "ClaudeBot /a 200 US": 1, "ClaudeBot * 500 ": 1,
	}
	if got := botRows(t, b.Bots); !reflect.DeepEqual(got, want) {
		t.Fatalf("bot rows %v, want %v", got, want)
	}
	// Deterministic order: bots by (group, name), rows by path rank, status, country.
	var order []string
	for _, r := range b.Bots {
		order = append(order, fmt.Sprintf("%s %s %d %s", r.Name, r.Path, r.Status, r.Country))
	}
	wantOrder := []string{
		"ClaudeBot /x 200 US", "ClaudeBot /a 200 US", "ClaudeBot * 500 ",
		"GPTBot /a 200 US", "GPTBot /b 200 US", "GPTBot /b 404 DE", "GPTBot * 200 DE", "GPTBot * 200 US",
	}
	if !reflect.DeepEqual(order, wantOrder) {
		t.Fatalf("row order %q, want %q", order, wantOrder)
	}
}

// TestCollectorBotBounds checks that an open bucket's bot counters stay bounded: past
// maxPathsPerBucket paths of one bot, or maxOpenBotCells cells in all, a request goes
// straight to "*" and the bot's total stays exact.
func TestCollectorBotBounds(t *testing.T) {
	clock := newClock(t0)
	c := NewCollector(NewSettings(), CollectorOptions{Now: clock.Now})
	const n = maxPathsPerBucket + 100
	for i := range n {
		c.Observe(botEvent("GPTBot", fmt.Sprintf("/scan/%d", i), 404, "US"))
	}
	bs := c.open[bucketKey{"a.test", t0.UnixMilli(), 300}].bots[botKey{"ai", "GPTBot"}]
	if len(bs.paths) != maxPathsPerBucket || len(bs.cells) != maxPathsPerBucket+1 || c.openCells != len(bs.cells) {
		t.Fatalf("%d paths, %d cells, %d open cells", len(bs.paths), len(bs.cells), c.openCells)
	}

	// The shared cap: no new cell for a known path or a new one, only "*".
	c.openCells += maxOpenBotCells
	c.Observe(botEvent("ClaudeBot", "/new", 200, "US"))
	c.Observe(botEvent("GPTBot", "/scan/0", 200, "DE"))
	c.Observe(botEvent("GPTBot", "/scan/0", 200, "DE"))
	c.openCells -= maxOpenBotCells

	clock.set(t0.Add(time.Hour))
	b := c.Drain()
	totals := map[string]uint64{}
	rows := map[string]int{}
	for _, r := range b.Bots {
		totals[r.Name] += r.Count
		rows[r.Name]++
	}
	if totals["GPTBot"] != n+2 || totals["ClaudeBot"] != 1 {
		t.Fatalf("totals %v", totals)
	}
	if rows["GPTBot"] != DefaultTop+2 || rows["ClaudeBot"] != 1 || b.Bots[0].Path != RestPath {
		t.Fatalf("rows %v, first %+v", rows, b.Bots[0])
	}
	if c.openCells != 0 || len(c.open) != 0 {
		t.Fatalf("closed bucket kept: %d cells", c.openCells)
	}
}

// TestCollectorBotRowsCount checks that bot rows share MaxRows with health and 404 rows,
// and that the ones a full buffer drops are counted and always the same ones: the first
// bot rows go out in rank order.
func TestCollectorBotRowsCount(t *testing.T) {
	clock := newClock(t0)
	for range 5 {
		c := NewCollector(NewSettings(), CollectorOptions{Now: clock.Now, MaxRows: 4})
		c.Observe(botEvent("GPTBot", "/a", 200, "US"))
		c.Observe(botEvent("GPTBot", "/c", 200, "US"))
		c.Observe(botEvent("GPTBot", "/b", 200, "US"))
		c.Observe(botEvent("GPTBot", "/b", 200, "US"))
		clock.set(t0.Add(time.Hour))
		b := c.Drain()
		// 3 health rows, then room for one bot row: the bot's top path.
		if len(b.Health) != 3 || b.Dropped.Health != 2 {
			t.Fatalf("health %d dropped %d", len(b.Health), b.Dropped.Health)
		}
		if len(b.Bots) != 1 || b.Bots[0].Path != "/b" || b.Bots[0].Count != 2 {
			t.Fatalf("bots %+v", b.Bots)
		}
		clock.set(t0)
	}
}

// TestCollectorBotOwnsStrings checks that a bot cell keeps copies of its path and
// country, never strings pointing into a request or a GeoIP record.
func TestCollectorBotOwnsStrings(t *testing.T) {
	c := NewCollector(NewSettings(), CollectorOptions{})
	path := strings.Repeat("/x", 4)
	country := strings.Repeat("U", 2)
	c.Observe(botEvent("GPTBot", path, 200, country))
	bs := c.open[bucketKey{"a.test", t0.UnixMilli(), 300}].bots[botKey{"ai", "GPTBot"}]
	for cell := range bs.cells {
		if unsafe.StringData(cell.path) == unsafe.StringData(path) || unsafe.StringData(cell.country) == unsafe.StringData(country) {
			t.Fatal("bot cell points into the request")
		}
	}
}
