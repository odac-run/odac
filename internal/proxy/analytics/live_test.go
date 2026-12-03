package analytics

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"odac/internal/proxy/config"
)

var (
	humanAddr = netip.MustParseAddr("198.51.100.9")
	botAddr   = netip.MustParseAddr("203.0.113.7")
)

type liveGeo map[netip.Addr]Geo

func (g liveGeo) Locate(a netip.Addr) Geo { return g[a] }

type panicGeo struct{}

func (panicGeo) Locate(netip.Addr) Geo { panic("corrupt database") }

func liveEvent(site, path string, status int, contentType string, at time.Time) *Event {
	ev := event(site, path, status, at, 2*time.Millisecond)
	ev.Record.ContentType = contentType
	ev.Addr = humanAddr
	return ev
}

func TestLiveCandidates(t *testing.T) {
	cases := []struct {
		path, ct string
		status   int
		want     bool
		wantSt   int
		wantKind string
	}{
		{"/app.js", "text/javascript", 200, false, 0, ""},
		{"/app.css", "text/css", 200, false, 0, ""},
		{"/logo.png", "image/png", 200, false, 0, ""},
		{"/f.woff2", "font/woff2", 200, false, 0, ""},
		{"/v.mp4", "video/mp4", 206, false, 0, ""},
		{"/logo.png", "", 304, false, 0, ""},
		{"/old.js", "", 301, false, 0, ""},
		{"/missing.png", "text/html", 404, true, 404, "html"},
		{"/missing.js", "", 404, true, 404, "js"},
		{"/broken.css", "text/css", 502, true, 502, "css"},
		{"/", "text/html; charset=utf-8", 200, true, 200, "html"},
		{"/api/x", "application/json", 200, true, 200, "json"},
		{"/feed", "application/rss+xml", 200, true, 200, "other"},
		{"/moved", "", 301, true, 301, "other"},
		{"/ws", "", 101, true, 101, "other"},
		{"/aborted", "", 0, true, StatusNoResponse, "other"},
		{"/weird", "text/html", 600, false, 0, ""},
		{"/weird", "text/html", 99, false, 0, ""},
	}
	for _, tc := range cases {
		c := NewCollector(NewSettings(), CollectorOptions{Now: newClock(t0).Now})
		c.Observe(liveEvent("a.test", tc.path, tc.status, tc.ct, t0))
		b := c.Drain()
		if !tc.want {
			if len(b.Live) != 0 {
				t.Errorf("%s %d %q sampled: %+v", tc.path, tc.status, tc.ct, b.Live)
			}
			continue
		}
		if len(b.Live) != 1 {
			t.Errorf("%s %d %q not sampled", tc.path, tc.status, tc.ct)
			continue
		}
		l := b.Live[0]
		end := t0.Add(2 * time.Millisecond).UnixMilli()
		if l.Status != tc.wantSt || l.Kind != tc.wantKind || l.T != end || l.Site != "a.test" || l.Path != tc.path || l.Bot {
			t.Errorf("%s %d: sample %+v", tc.path, tc.status, l)
		}
	}
}

func TestLiveUnservedAndOffSitesNotSampled(t *testing.T) {
	sites := settingsFor(map[string]config.Website{"off.test": {Analytics: &config.WebsiteAnalytics{On: boolp(false)}}})
	c := NewCollector(sites, CollectorOptions{Now: newClock(t0).Now})
	c.Observe(liveEvent("", "/", 200, "text/html", t0))
	c.Observe(liveEvent("off.test", "/", 200, "text/html", t0))
	if b := c.Drain(); len(b.Live) != 0 {
		t.Fatalf("sampled %+v", b.Live)
	}
}

func TestLivePathSanitizedLikeAPageview(t *testing.T) {
	c := NewCollector(NewSettings(), CollectorOptions{Now: newClock(t0).Now})
	raw := "/reset/550e8400-e29b-41d4-a716-446655440000/‮" + strings.Repeat("a", 2*MaxPathBytes)
	ev := liveEvent("a.test", raw, 200, "text/html", t0)
	ev.Record.RawQuery = "token=s3cr3t"
	c.Observe(ev)
	b := c.Drain()
	if len(b.Live) != 1 || b.Live[0].Path != SanitizePath(raw) || len(b.Live[0].Path) > MaxPathBytes ||
		!strings.HasPrefix(b.Live[0].Path, "/reset/:id/") {
		t.Fatalf("live %+v", b.Live)
	}
}

func TestLiveRingKeepsNewestPerSite(t *testing.T) {
	c := NewCollector(NewSettings(), CollectorOptions{Now: newClock(t0).Now})
	for i := range 3*LiveMax + 7 {
		c.Observe(liveEvent("a.test", fmt.Sprintf("/p/%d", i), 200, "text/html", t0.Add(time.Duration(i)*time.Millisecond)))
	}
	c.Observe(liveEvent("b.test", "/b", 500, "text/html", t0))
	b := c.Drain()
	if len(b.Live) != LiveMax+1 || b.Dropped != (Dropped{}) {
		t.Fatalf("%d samples, dropped %+v", len(b.Live), b.Dropped)
	}
	for k, l := range b.Live[:LiveMax] {
		if want := fmt.Sprintf("/p/%d", 2*LiveMax+7+k); l.Site != "a.test" || l.Path != want {
			t.Fatalf("sample %d is %s %s, want %s (oldest first, newest kept)", k, l.Site, l.Path, want)
		}
	}
	if l := b.Live[LiveMax]; l.Site != "b.test" || l.Path != "/b" {
		t.Fatalf("other site %+v", l)
	}
	if b := c.Drain(); len(b.Live) != 0 {
		t.Fatalf("samples drained twice: %d", len(b.Live))
	}
}

func TestLiveOverallCap(t *testing.T) {
	c := NewCollector(NewSettings(), CollectorOptions{Now: newClock(t0).Now})
	sites := LiveMaxTotal/LiveMax + 20
	for round := range 2 {
		for s := range sites {
			for i := range LiveMax {
				c.Observe(liveEvent(fmt.Sprintf("s%03d.test", s), fmt.Sprintf("/%d/%d", round, i), 200, "text/html", t0))
			}
		}
		// A full site keeps overwriting its own oldest sample after the pool ran out.
		c.Observe(liveEvent("s000.test", "/newest", 200, "text/html", t0))

		b := c.Drain()
		if len(b.Live) != LiveMaxTotal || b.Dropped != (Dropped{}) {
			t.Fatalf("round %d: %d samples, dropped %+v", round, len(b.Live), b.Dropped)
		}
		per := map[string]int{}
		for _, l := range b.Live {
			per[l.Site]++
		}
		if len(per) != LiveMaxTotal/LiveMax {
			t.Fatalf("round %d: %d sites sampled", round, len(per))
		}
		for site, n := range per {
			if n != LiveMax {
				t.Fatalf("round %d: %s has %d samples", round, site, n)
			}
		}
		if last := b.Live[LiveMax-1]; last.Site != "s000.test" || last.Path != "/newest" {
			t.Fatalf("round %d: newest sample of a full site %+v", round, last)
		}
		if len(c.live.slots) != LiveMaxTotal {
			t.Fatalf("pool holds %d slots", len(c.live.slots))
		}
		if len(c.live.rings) > LiveMaxTotal {
			t.Fatalf("%d rings kept", len(c.live.rings))
		}
	}
	// Rings of sites idle for a whole drain go.
	c.Drain()
	if len(c.live.rings) != 0 {
		t.Fatalf("%d idle rings kept", len(c.live.rings))
	}
}

func TestLiveGeo(t *testing.T) {
	geo := liveGeo{
		humanAddr: {Country: "TR", Region: "Istanbul", City: "Istanbul"},
		botAddr:   {Country: "US", Region: "Virginia", City: "Ashburn"},
	}
	c := NewCollector(NewSettings(), CollectorOptions{Now: newClock(t0).Now, Geo: geo})
	c.Observe(liveEvent("a.test", "/human", 200, "text/html", t0))
	bot := botEvent("GPTBot", "/bot", 200, "US")
	bot.Addr = botAddr
	c.Observe(bot)
	unnamed := liveEvent("a.test", "/crawler", 403, "text/html", t0)
	unnamed.Addr = botAddr
	unnamed.Agent = Agent{Bot: true}
	c.Observe(unnamed)

	b := c.Drain()
	want := []Live{
		{T: t0.Add(2 * time.Millisecond).UnixMilli(), Site: "a.test", Path: "/human", Status: 200, Kind: "html", Country: "TR", Region: "Istanbul", City: "Istanbul"},
		{T: t0.Add(time.Millisecond).UnixMilli(), Site: "a.test", Path: "/bot", Status: 200, Kind: "html", Bot: true, Country: "US"},
		{T: t0.Add(2 * time.Millisecond).UnixMilli(), Site: "a.test", Path: "/crawler", Status: 403, Kind: "html", Bot: true, Country: "US"},
	}
	if !reflect.DeepEqual(b.Live, want) {
		t.Fatalf("live %+v\nwant %+v", b.Live, want)
	}
}

func TestLiveGeoPanicCostsTheLocationOnly(t *testing.T) {
	c := NewCollector(NewSettings(), CollectorOptions{Now: newClock(t0).Now, Geo: panicGeo{}})
	c.Observe(liveEvent("a.test", "/", 200, "text/html", t0))
	b := c.Drain()
	if len(b.Live) != 1 || b.Live[0].Country != "" || b.Live[0].Path != "/" {
		t.Fatalf("live %+v", b.Live)
	}
}

// TestLiveNoAddressAnywhere pins that the visitor address never reaches the drain answer
// in any form and is wiped from the pool once drained.
func TestLiveNoAddressAnywhere(t *testing.T) {
	c := NewCollector(NewSettings(), CollectorOptions{Now: newClock(t0).Now, Geo: liveGeo{humanAddr: {Country: "TR", Region: "Istanbul", City: "Istanbul"}}})
	c.Observe(liveEvent("a.test", "/", 200, "text/html", t0))
	v6 := liveEvent("a.test", "/v6", 500, "text/html", t0)
	v6.Addr = netip.MustParseAddr("2001:db8::1234")
	c.Observe(v6)
	var out bytes.Buffer
	if err := c.WriteDrain(&out); err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"198.51.100.9", "2001:db8", "addr"} {
		if bytes.Contains(out.Bytes(), []byte(leak)) {
			t.Fatalf("drain leaks %q: %s", leak, out.Bytes())
		}
	}
	var shape struct {
		Live []map[string]any `json:"live"`
	}
	if err := json.Unmarshal(out.Bytes(), &shape); err != nil || len(shape.Live) != 2 {
		t.Fatalf("live %s: %v", out.Bytes(), err)
	}
	var keys []string
	for k := range shape.Live[0] {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != "bot,city,country,kind,path,region,site,status,t" {
		t.Fatalf("live keys %v", keys)
	}
	for i, s := range c.live.slots {
		if s.addr.IsValid() {
			t.Fatalf("slot %d still holds an address after the drain", i)
		}
	}
}

// TestLiveRecordingAllocatesNothing pins the hot path budget: a request that is not
// sampled, and a sample that overwrites a slot, allocate nothing on the aggregator.
func TestLiveRecordingAllocatesNothing(t *testing.T) {
	c := NewCollector(NewSettings(), CollectorOptions{Now: newClock(t0).Now})
	asset := liveEvent("a.test", "/app.js", 200, "text/javascript", t0)
	page := liveEvent("a.test", "/page", 200, "text/html", t0)
	for range LiveMax + 1 {
		c.Observe(asset)
		c.Observe(page)
	}
	if n := testing.AllocsPerRun(1000, func() { c.Observe(asset) }); n != 0 {
		t.Fatalf("unsampled request: %v allocs", n)
	}
	if n := testing.AllocsPerRun(1000, func() { c.Observe(page) }); n != 0 {
		t.Fatalf("sample overwrite: %v allocs", n)
	}
	// After a drain the pool and the ring are reused: refilling allocates nothing.
	c.Drain()
	if n := testing.AllocsPerRun(1000, func() { c.Observe(page) }); n != 0 {
		t.Fatalf("sample after a drain: %v allocs", n)
	}
}
