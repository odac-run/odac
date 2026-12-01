package dataplane

import (
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"testing"

	proxyconfig "odac/internal/proxy/config"
)

// fakeAnalytics turns one domain off and records the final drains, with
// whether the proxy process was still running at that moment.
type fakeAnalytics struct {
	mu      sync.Mutex
	proc    *fakeProc
	geo     string
	drained []bool
}

func (f *fakeAnalytics) Site(domain string) map[string]any {
	on := domain != "port.test" && domain != "*.wild.test"
	return map[string]any{"on": on, "pageviews": on, "bucket": 60, "top": 25}
}

func (f *fakeAnalytics) GeoPath() string { return f.geo }

func (f *fakeAnalytics) FinalDrain() {
	f.mu.Lock()
	f.drained = append(f.drained, f.proc.Running())
	f.mu.Unlock()
}

func TestProxyPayloadCarriesAnalytics(t *testing.T) {
	cs := newControlServer(t)
	p, fp := newTestProxy(t, cs, nil)
	seedApps(p)
	domains := p.cfg.Map("domains")
	domains["*.wild.test"] = map[string]any{"appId": "hostapp"}
	p.SetAnalytics(&fakeAnalytics{proc: fp, geo: "/var/lib/odac/geo/city.mmdb"})
	p.SyncConfig()

	var got proxyconfig.Config
	if err := json.Unmarshal(<-cs.configs, &got); err != nil {
		t.Fatal(err)
	}
	if got.Analytics == nil || got.Analytics.Geo != "/var/lib/odac/geo/city.mmdb" {
		t.Fatalf("top-level analytics = %+v", got.Analytics)
	}
	for name, w := range got.Domains {
		a := w.Analytics
		if a == nil || a.On == nil || a.Pageviews == nil {
			t.Fatalf("%s: analytics block %+v", name, a)
		}
		wantOn := name != "port.test" && name != "*.wild.test"
		if *a.On != wantOn || *a.Pageviews != wantOn || a.Bucket != 60 || a.Top != 25 {
			t.Errorf("%s: analytics %+v, want on=%v", name, a, wantOn)
		}
	}
	if _, ok := got.Domains["*.wild.test"]; !ok {
		t.Fatal("wildcard record missing")
	}
}

func TestProxyPayloadTunnelsCarryAnalytics(t *testing.T) {
	cs := newControlServer(t)
	p, fp := newTestProxy(t, cs, nil)
	seedApps(p)
	p.SetAnalytics(&fakeAnalytics{proc: fp})
	p.SetTunnels([]Tunnel{
		{Domain: "t.test", Container: "hostapp", Token: "tok"},
		{Domain: "port.test", Container: "hostapp", Token: "tok2"},
	})

	var got proxyconfig.Config
	if err := json.Unmarshal(<-cs.configs, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Tunnels) != 2 {
		t.Fatalf("tunnels = %+v", got.Tunnels)
	}
	for _, tn := range got.Tunnels {
		a := tn.Analytics
		if a == nil || a.On == nil || a.Pageviews == nil {
			t.Fatalf("%s: analytics block %+v", tn.Domain, a)
		}
		wantOn := tn.Domain != "port.test"
		if *a.On != wantOn || *a.Pageviews != wantOn || a.Bucket != 60 || a.Top != 25 {
			t.Errorf("%s: analytics %+v, want on=%v", tn.Domain, a, wantOn)
		}
	}
}

func TestProxyPayloadWithoutAnalyticsHasNoBlock(t *testing.T) {
	cs := newControlServer(t)
	p, _ := newTestProxy(t, cs, nil)
	seedApps(p)
	p.SetTunnels([]Tunnel{{Domain: "t.test", Container: "hostapp", Token: "tok"}})
	payload := cs.nextConfig(t)
	if _, ok := payload["analytics"]; ok {
		t.Fatal("top-level analytics without the service")
	}
	for name, rec := range payload["domains"].(map[string]any) {
		if _, ok := rec.(map[string]any)["analytics"]; ok {
			t.Fatalf("%s carries analytics without the service", name)
		}
	}
	for _, tn := range payload["tunnels"].([]any) {
		if _, ok := tn.(map[string]any)["analytics"]; ok {
			t.Fatal("a tunnel carries analytics without the service")
		}
	}
}

func TestDrainAnalytics(t *testing.T) {
	cs := newControlServer(t)
	p, fp := newTestProxy(t, cs, nil)

	if _, err := p.DrainAnalytics(); !errors.Is(err, ErrAnalyticsUnsupported) {
		t.Fatalf("older proxy: err = %v", err)
	}
	body := []byte(`{"v":1,"pageviews":[],"health":[],"notfound":[],"bots":[],"dropped":{"pageviews":0,"health":0}}` + "\n")
	cs.drain.Store(&body)
	got, err := p.DrainAnalytics()
	if err != nil || !reflect.DeepEqual(got, body) {
		t.Fatalf("drain = %q, %v", got, err)
	}

	fp.mu.Lock()
	fp.running = false
	fp.mu.Unlock()
	if _, err := p.DrainAnalytics(); err == nil {
		t.Fatal("drained a stopped proxy")
	}
}

func TestProxyStopDrainsAnalyticsFirst(t *testing.T) {
	cs := newControlServer(t)
	p, fp := newTestProxy(t, cs, nil)
	fa := &fakeAnalytics{proc: fp}
	p.SetAnalytics(fa)

	p.Start()
	p.Stop()
	p.Stop() // already stopped: nothing left to drain

	fa.mu.Lock()
	defer fa.mu.Unlock()
	if !reflect.DeepEqual(fa.drained, []bool{true}) {
		t.Fatalf("final drains (running at the time) = %v, want [true]", fa.drained)
	}
	if _, stops := fp.counts(); stops != 2 {
		t.Fatalf("stops = %d", stops)
	}
}
