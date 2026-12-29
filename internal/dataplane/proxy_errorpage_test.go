package dataplane

import (
	"testing"

	"odac/internal/proxy/errorpage"
)

func TestPayloadNamesOnlyTheErrorPagesDomainsHave(t *testing.T) {
	cs := newControlServer(t)
	p, _ := newTestProxy(t, cs, nil)
	p.cfg.Set("apps", []any{map[string]any{"name": "web", "port": float64(4000)}, map[string]any{"name": "down", "active": false, "port": float64(4001)}})
	p.cfg.Set("domains", map[string]any{
		"own.test":   map[string]any{"appId": "web", "errorPage": true},
		"down.test":  map[string]any{"appId": "down", "errorPage": true},
		"plain.test": map[string]any{"appId": "web"},
		"odd.test":   map[string]any{"appId": "web", "errorPage": "/etc/passwd"},
	})
	p.SyncConfig()
	sites := cs.nextConfig(t)["domains"].(map[string]any)
	for name, want := range map[string]any{
		"own.test":   errorpage.Path(p.cfg.BaseDir(), "own.test"),
		"down.test":  errorpage.Path(p.cfg.BaseDir(), "down.test"),
		"plain.test": nil,
		"odd.test":   nil,
	} {
		if got := sites[name].(map[string]any)["errorPage"]; got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}
