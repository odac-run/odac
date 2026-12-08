package analytics

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"odac/internal/config"
	"odac/internal/logx"
)

func TestMain(m *testing.M) {
	logx.Stdout = io.Discard
	logx.Stderr = io.Discard
	os.Exit(m.Run())
}

// fakeProxy hands out queued drain bodies and counts config pushes.
type fakeProxy struct {
	mu     sync.Mutex
	bodies [][]byte
	err    error
	drains int
	syncs  atomic.Int32
}

func (f *fakeProxy) queue(r *Raw) {
	f.mu.Lock()
	f.bodies = append(f.bodies, r.encode())
	f.mu.Unlock()
}

func (f *fakeProxy) DrainAnalytics() ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drains++
	if f.err != nil {
		return nil, f.err
	}
	if len(f.bodies) == 0 {
		return (&Raw{}).encode(), nil
	}
	b := f.bodies[0]
	f.bodies = f.bodies[1:]
	return b, nil
}

func (f *fakeProxy) SyncConfig() { f.syncs.Add(1) }

type fixture struct {
	t      *testing.T
	base   string
	store  *config.Store
	proxy  *fakeProxy
	clock  *clock
	linked atomic.Bool
	svc    *Service
}

func newFixture(t *testing.T, mutate ...func(*Options)) *fixture {
	t.Helper()
	fx := &fixture{t: t, base: t.TempDir(), proxy: &fakeProxy{}, clock: newTestClock()}
	store, err := config.Open(fx.base)
	if err != nil {
		t.Fatal(err)
	}
	fx.store = store
	fx.linked.Store(true)
	fx.svc = fx.open(mutate...)
	return fx
}

func (fx *fixture) open(mutate ...func(*Options)) *Service {
	opts := Options{BaseDir: fx.base, Linked: fx.linked.Load, Now: fx.clock.Now, Verify: fakeVerify}
	for _, m := range mutate {
		m(&opts)
	}
	return New(fx.store, fx.proxy, opts)
}

func (fx *fixture) configure(payload string) {
	fx.t.Helper()
	if r := fx.svc.Configure(decode(fx.t, payload)); !r.Status {
		fx.t.Fatalf("configure refused: %v", r.Message)
	}
}

// sent collects what SendBatches hands the hub link.
func (fx *fixture) send() map[string]*Raw {
	fx.t.Helper()
	out := map[string]*Raw{}
	fx.svc.SendBatches(func(id, body string) bool {
		gzBody, err := base64.StdEncoding.DecodeString(body)
		if err != nil {
			fx.t.Fatal(err)
		}
		out[id] = gunzipRaw(fx.t, gzBody)
		return true
	})
	return out
}

func TestSiteIsOffUntilConfigured(t *testing.T) {
	fx := newFixture(t)
	if s := fx.svc.Site("a.test"); s["on"] != false || s["pageviews"] != false {
		t.Fatalf("unconfigured site %v", s)
	}
	fx.proxy.queue(rawOf("a.test", 0, 3, 1))
	fx.svc.DrainOnce()
	if fx.proxy.drains != 1 {
		t.Fatal("the proxy buffer was not drained")
	}
	if got := fx.send(); len(got) != 0 {
		t.Fatalf("unconfigured data reached the hub: %v", got)
	}
}

func TestConfigureMapsSitesAndPersists(t *testing.T) {
	fx := newFixture(t)
	fx.configure(`{"v":1,"default":{"on":true,"pageviews":true,"bucket":60,"top":50},
		"sites":{"off.test":{"on":false,"pageviews":false,"bucket":60,"top":50},
		         "*.wild.test":{"on":true,"pageviews":false,"bucket":60,"top":50}},"geo":null}`)
	if fx.proxy.syncs.Load() != 1 {
		t.Fatal("configure did not push the proxy")
	}
	check := func(svc *Service) {
		t.Helper()
		for domain, want := range map[string]map[string]any{
			"a.test":      {"on": true, "pageviews": true, "bucket": 60, "top": 50},
			"off.test":    {"on": false, "pageviews": false, "bucket": 60, "top": 50},
			"*.wild.test": {"on": true, "pageviews": false, "bucket": 60, "top": 50},
		} {
			got := svc.Site(domain)
			for k, v := range want {
				if got[k] != v {
					t.Errorf("%s: %s = %v, want %v", domain, k, got[k], v)
				}
			}
		}
	}
	check(fx.svc)

	// The same config again (every connect) does not push the proxy again.
	fx.configure(`{"v":1,"default":{"on":true,"pageviews":true,"bucket":60,"top":50},
		"sites":{"off.test":{"on":false,"pageviews":false,"bucket":60,"top":50},
		         "*.wild.test":{"on":true,"pageviews":false,"bucket":60,"top":50}}}`)
	if fx.proxy.syncs.Load() != 1 {
		t.Fatal("an unchanged config pushed the proxy")
	}

	// Unknown version: refused, the previous config stays.
	if r := fx.svc.Configure(decode(t, `{"v":2,"default":{"on":false}}`)); r.Status {
		t.Fatal("accepted v2")
	}
	check(fx.svc)

	// A restart reads it back from the config module.
	if err := fx.store.SaveDirty(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(fx.base, "config", "analytics.json")); err != nil {
		t.Fatalf("analytics module not written: %v", err)
	}
	reopened, err := config.Open(fx.base)
	if err != nil {
		t.Fatal(err)
	}
	check(New(reopened, fx.proxy, Options{BaseDir: fx.base, Verify: fakeVerify}))
}

func TestDisabledServerCollectsNothing(t *testing.T) {
	fx := newFixture(t, func(o *Options) { o.Disabled = true })
	fx.configure(`{"v":1}`)
	if s := fx.svc.Site("a.test"); s["on"] != false {
		t.Fatalf("site %v with ODAC_ANALYTICS=off", s)
	}
	fx.proxy.queue(rawOf("a.test", 0, 3, 1))
	fx.svc.DrainOnce()
	if got := fx.send(); len(got) != 0 {
		t.Fatal("a disabled server sent data")
	}
}

func TestUnlinkedServerDiscards(t *testing.T) {
	fx := newFixture(t)
	fx.configure(`{"v":1}`)
	fx.linked.Store(false)
	fx.proxy.queue(rawOf("a.test", 0, 3, 1))
	fx.svc.DrainOnce()
	fx.linked.Store(true)
	if got := fx.send(); len(got) != 0 {
		t.Fatal("rows drained while unlinked were kept")
	}
}

func TestDrainFiltersByTheHubSetting(t *testing.T) {
	fx := newFixture(t)
	fx.configure(`{"v":1,"sites":{"paused.test":{"pageviews":false},"off.test":{"on":false}}}`)
	r := rawOf("on.test", 0, 2, 1)
	r.merge(rawOf("paused.test", 10, 2, 1)) // a tunnel-only site the proxy has no record for
	r.merge(rawOf("off.test", 20, 2, 1))
	fx.proxy.queue(r)
	fx.svc.DrainOnce()
	got := fx.send()
	if len(got) != 1 {
		t.Fatalf("sent %d batches", len(got))
	}
	for _, b := range got {
		if len(b.Pageviews) != 2 || len(b.Health) != 2 {
			t.Fatalf("batch %d pageviews %d rows, want only on.test pageviews and both kept sites' rows", len(b.Pageviews), len(b.Health))
		}
	}
}

func TestSendAckAndResend(t *testing.T) {
	fx := newFixture(t)
	fx.configure(`{"v":1}`)
	fx.proxy.queue(rawOf("a.test", 0, 5, 2))
	fx.svc.DrainOnce()

	// A link that drops the message keeps the batch due.
	fx.svc.SendBatches(func(string, string) bool { return false })
	first := fx.send()
	if len(first) != 1 {
		t.Fatalf("sent %d", len(first))
	}
	var id string
	for k := range first {
		id = k
	}
	if again := fx.send(); len(again) != 0 {
		t.Fatal("resent before five minutes")
	}
	fx.clock.add(ResendAfter)
	if again := fx.send(); again[id] == nil {
		t.Fatal("unacked batch not resent after five minutes")
	}

	if r := fx.svc.Ack(map[string]any{"v": float64(1), "ids": []any{id, "bad id!", 7}}); !r.Status {
		t.Fatalf("ack refused: %v", r.Message)
	}
	fx.clock.add(ResendAfter)
	if again := fx.send(); len(again) != 0 {
		t.Fatal("acked batch sent again")
	}
	if r := fx.svc.Ack(map[string]any{"ids": []any{id}}); r.Status {
		t.Fatal("ack without a version accepted")
	}
}

func TestDrainLoopRunsAndStops(t *testing.T) {
	fx := newFixture(t, func(o *Options) { o.DrainEvery = 10 * time.Millisecond })
	fx.configure(`{"v":1}`)
	fx.proxy.queue(rawOf("a.test", 0, 4, 0))
	fx.svc.Start()
	fx.svc.Start() // idempotent
	deadline := time.Now().Add(5 * time.Second)
	var got map[string]*Raw
	for time.Now().Before(deadline) {
		if got = fx.send(); len(got) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	fx.svc.Stop()
	fx.svc.Stop()
	if len(got) != 1 {
		t.Fatal("the drain loop spooled nothing")
	}

	// A failing proxy is survived and logged once.
	fx.proxy.mu.Lock()
	fx.proxy.err = errors.New("connection refused")
	fx.proxy.mu.Unlock()
	fx.svc.DrainOnce()
	fx.svc.DrainOnce()
}

func TestGeoLoopInstallsRetriesAndSkipsUnchanged(t *testing.T) {
	gs := newGeoServer(t)
	fx := newFixture(t, func(o *Options) {
		o.Geo = NewGeoInstaller(filepath.Join(o.BaseDir, "geo"), gs.Client(), fakeVerify)
		o.RetryMin = 20 * time.Millisecond
	})
	db := gz(t, []byte(mmdbFake+"2026-12"))
	payload := `{"v":1,"geo":{"url":"` + gs.URL + `/dbip.mmdb.gz","sha256":"` + sum(db) + `","version":"2026-12"}}`

	fx.svc.Start()
	defer fx.svc.Stop()
	fx.configure(payload) // the file is not published yet: 404, retried
	waitFor(t, func() bool { return gs.hits.Load() >= 2 })
	if fx.svc.GeoPath() != "" {
		t.Fatal("geo path set without a file")
	}
	gs.set("/dbip.mmdb.gz", db)
	waitFor(t, func() bool { return fx.svc.GeoPath() != "" })
	if fx.svc.GeoPath() != filepath.Join(fx.base, "geo", GeoFileName) {
		t.Fatalf("geo path %q", fx.svc.GeoPath())
	}
	waitFor(t, func() bool { return fx.proxy.syncs.Load() >= 2 }) // configure, then install

	hits := gs.hits.Load()
	fx.configure(payload) // same release
	fx.configure(`{"v":1,"geo":null}`)
	time.Sleep(100 * time.Millisecond)
	if gs.hits.Load() != hits {
		t.Fatal("an unchanged release was downloaded again")
	}

	// After a restart the installed release is known and not fetched again.
	fx.svc.Stop()
	again := fx.open(func(o *Options) {
		o.Geo = NewGeoInstaller(filepath.Join(o.BaseDir, "geo"), gs.Client(), fakeVerify)
	})
	again.Start()
	defer again.Stop()
	time.Sleep(100 * time.Millisecond)
	if gs.hits.Load() != hits || again.GeoPath() == "" {
		t.Fatalf("restart refetched (%d hits) or lost the path %q", gs.hits.Load()-hits, again.GeoPath())
	}
}

// TestGeoOffWithAnalyticsOff: ODAC_ANALYTICS=off still downloaded the
// hub's GeoIP release, had the proxy map it and reset its caches.
func TestGeoOffWithAnalyticsOff(t *testing.T) {
	gs := newGeoServer(t)
	fx := newFixture(t, func(o *Options) {
		o.Geo = NewGeoInstaller(filepath.Join(o.BaseDir, "geo"), gs.Client(), fakeVerify)
		o.RetryMin = 20 * time.Millisecond
		o.Disabled = true
	})
	db := gz(t, []byte(mmdbFake+"2026-12"))
	gs.set("/dbip.mmdb.gz", db)
	fx.svc.Start()
	defer fx.svc.Stop()
	fx.configure(`{"v":1,"geo":{"url":"` + gs.URL + `/dbip.mmdb.gz","sha256":"` + sum(db) + `","version":"2026-12"}}`)
	time.Sleep(100 * time.Millisecond)
	if gs.hits.Load() != 0 || fx.svc.GeoPath() != "" || fx.proxy.syncs.Load() != 0 {
		t.Fatalf("hits %d, path %q, syncs %d", gs.hits.Load(), fx.svc.GeoPath(), fx.proxy.syncs.Load())
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestDrainCarriesLiveIntoTheBatch pins that the proxy's live samples (D24) reach the
// hub byte for byte, filtered by site like every other row.
func TestDrainCarriesLiveIntoTheBatch(t *testing.T) {
	fx := newFixture(t)
	fx.configure(`{"v":1,"sites":{"off.test":{"on":false}}}`)
	fx.proxy.queue(&Raw{Live: []json.RawMessage{live("on.test", 1), live("off.test", 2), live("on.test", 3)}})
	fx.svc.DrainOnce()
	got := fx.send()
	if len(got) != 1 {
		t.Fatalf("sent %d batches", len(got))
	}
	for _, b := range got {
		if len(b.Live) != 2 || string(b.Live[0]) != string(live("on.test", 1)) || string(b.Live[1]) != string(live("on.test", 3)) {
			t.Fatalf("live %s", b.Live)
		}
	}
}
