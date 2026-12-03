package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"odac/internal/proxy/analytics"
	"odac/internal/proxy/config"
	"odac/internal/proxy/proxy"
)

type geoPath struct{ path string }

func (g *geoPath) SetPath(p string) { g.path = p }

func TestAnalyticsDrainAndConfig(t *testing.T) {
	s := NewServer(proxy.NewProxy(), proxy.NewFirewall(config.Firewall{}), &Readiness{})

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/analytics/drain", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("drain without analytics: %d", rec.Code)
	}

	settings := analytics.NewSettings()
	geo := &geoPath{}
	s.SetAnalytics(&analytics.Control{Settings: settings, Collector: analytics.NewCollector(settings, analytics.CollectorOptions{}), Geo: geo})

	push := `{"analytics":{"geo":"/var/lib/odac/geo/city.mmdb"},"domains":{"a.test":{"domain":"a.test","port":1,
		"cert":{},"analytics":{"on":true,"pageviews":false,"bucket":60,"top":50}}},"firewall":{"enabled":false},"ssl":null,
		"tunnels":[{"domain":"t.test","host":"127.0.0.1","port":1,"token":"x","analytics":{"on":false,"pageviews":false,"bucket":60,"top":10}}]}`
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/config", strings.NewReader(push)))
	if rec.Code != http.StatusOK {
		t.Fatalf("config push: %d", rec.Code)
	}
	if geo.path != "/var/lib/odac/geo/city.mmdb" {
		t.Fatalf("geo path %q", geo.path)
	}
	if got := settings.Site("a.test"); got != (analytics.SiteSettings{On: true, Pageviews: false, Bucket: 60, Top: 50}) {
		t.Fatalf("site settings %+v", got)
	}
	if got := settings.Site("t.test"); got != (analytics.SiteSettings{On: false, Pageviews: false, Bucket: 60, Top: 10}) {
		t.Fatalf("tunnel settings %+v", got)
	}

	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/analytics/drain", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST drain: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/analytics/drain", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("drain: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	var b analytics.Batch
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil || b.V != 1 || b.Pageviews == nil {
		t.Fatalf("drain body %s (%v)", rec.Body.String(), err)
	}

	// A push without the analytics block turns GeoIP off.
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/config", strings.NewReader(`{"domains":{},"firewall":{},"ssl":null,"tunnels":[]}`)))
	if geo.path != "" {
		t.Fatalf("geo path kept: %q", geo.path)
	}
}
