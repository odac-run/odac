package dataplane

import "testing"

func bridgeApp(name, ip string, active any) map[string]any {
	app := map[string]any{
		"name": name, "id": name + "-id",
		"ports": []any{map[string]any{"host": "proxy", "container": float64(3000)}},
	}
	if ip != "" {
		app["ip"] = ip
	}
	if active != nil {
		app["active"] = active
	}
	return app
}

// TestBackendIsNeverAGuess pins when a record goes out offline. wantHost ""
// means offline.
func TestBackendIsNeverAGuess(t *testing.T) {
	published := func(active any) map[string]any {
		return map[string]any{"name": "web", "active": active,
			"ports": []any{map[string]any{"host": "8080", "container": float64(3000)}}}
	}
	hostNet := func(active any) map[string]any {
		app := bridgeApp("web", "", active)
		app["networkMode"] = "host"
		return app
	}
	green := func() map[string]any {
		app := bridgeApp("web", "10.5.0.2", true)
		app["activeContainerId"] = "web-green"
		return app
	}

	for name, c := range map[string]struct {
		app      map[string]any
		ips      map[string]string
		wantHost string
	}{
		"running":                              {bridgeApp("web", "10.5.0.2", true), map[string]string{"web": "10.5.0.3"}, "10.5.0.3"},
		"docker did not answer":                {bridgeApp("web", "10.5.0.2", true), nil, "10.5.0.2"},
		"record without the flag":              {bridgeApp("web", "10.5.0.2", nil), nil, "10.5.0.2"},
		"stopped, old address cached":          {bridgeApp("web", "10.5.0.2", false), nil, ""},
		"stopped, old address moved":           {bridgeApp("web", "10.5.0.2", false), map[string]string{"db": "10.5.0.2"}, ""},
		"crashed, old address moved":           {bridgeApp("web", "10.5.0.2", true), map[string]string{"db": "10.5.0.2"}, ""},
		"inactive but its container runs":      {bridgeApp("web", "", false), map[string]string{"web": "10.5.0.3"}, "10.5.0.3"},
		"no address known":                     {bridgeApp("web", "", true), nil, ""},
		"blue-green switch":                    {green(), map[string]string{"web-green": "10.5.0.4"}, "10.5.0.4"},
		"blue-green rename, docker finds none": {green(), nil, "10.5.0.2"},
		"published":                            {published(true), nil, "127.0.0.1"},
		"published, stopped":                   {published(false), nil, ""},
		"host network":                         {hostNet(true), nil, "127.0.0.1"},
		"host network, stopped":                {hostNet(false), nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			backend, why := (&Proxy{}).resolveBackend(c.app, c.ips)
			got := ""
			if backend != nil {
				got = backend.host
			}
			if got != c.wantHost {
				t.Fatalf("host %q (%s), want %q", got, why, c.wantHost)
			}
		})
	}
}

// TestStopAndStartReachTheProxy follows one app through a stop and a start, on
// its domain and on its tunnel.
func TestStopAndStartReachTheProxy(t *testing.T) {
	cs := newControlServer(t)
	resolver := &fakeResolver{ips: map[string]string{"web": "10.5.0.2"}}
	resolver.available.Store(true)
	p, _ := newTestProxy(t, cs, resolver)
	app := bridgeApp("web", "", true)
	p.cfg.Set("apps", []any{app})
	p.cfg.Set("domains", map[string]any{"web.test": map[string]any{
		"appId": "web", "cert": map[string]any{"ssl": map[string]any{"key": "k", "cert": "c"}},
	}})
	p.tunnels = map[string]Tunnel{"t.test": {Domain: "t.test", Container: "web", Token: "tok"}}

	check := func(step string, offline bool, host any, port float64) {
		t.Helper()
		p.SyncConfig()
		payload := cs.nextConfig(t)
		site := payload["domains"].(map[string]any)["web.test"].(map[string]any)
		tunnel := payload["tunnels"].([]any)[0].(map[string]any)
		for name, got := range map[string][3]any{
			"domain": {site["offline"] == true, site["containerIP"], site["port"]},
			"tunnel": {tunnel["offline"] == true, tunnel["host"], tunnel["port"]},
		} {
			if got != [3]any{offline, host, port} {
				t.Fatalf("%s: %s is %v, want %v", step, name, got, [3]any{offline, host, port})
			}
		}
		if site["cert"].(map[string]any)["ssl"] == nil || tunnel["token"] != "tok" {
			t.Fatalf("%s: lost the certificate or the token: %v %v", step, site, tunnel)
		}
	}

	check("running", false, "10.5.0.2", 3000)

	delete(resolver.ips, "web")
	p.cfg.Mutate(func() { app["active"] = false })
	check("stopped", true, nil, 0)

	resolver.ips["web"] = "10.5.0.7"
	p.cfg.Mutate(func() { app["active"] = true })
	check("started", false, "10.5.0.7", 3000)
}
