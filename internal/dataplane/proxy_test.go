package dataplane

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"odac/internal/mtls"
	proxyconfig "odac/internal/proxy/config"
)

func newTestProxy(t *testing.T, cs *controlServer, resolver ContainerIPs) (*Proxy, *fakeProc) {
	t.Helper()
	cfg := newStore(t)
	p := NewProxy(cfg, t.TempDir(), resolver)
	fp := &fakeProc{running: true, socket: cs.sock}
	p.proc = fp
	p.retryDelay = 20 * time.Millisecond
	p.readyPoll = 10 * time.Millisecond
	p.dockerWait = 200 * time.Millisecond
	p.dockerPoll = 10 * time.Millisecond
	return p, fp
}

func seedApps(p *Proxy) {
	p.cfg.Set("apps", []any{
		map[string]any{"name": "hostapp", "id": "a1", "ports": []any{map[string]any{"host": "3000"}}},
		map[string]any{"name": "ctrapp", "id": "a2", "ports": []any{map[string]any{"container": float64(8080)}}, "activeContainerId": "ctr-123"},
		map[string]any{"name": "portapp", "id": "a3", "port": float64(4000)},
		map[string]any{"name": "httpapp", "id": "a4", "http": "5000", "ip": "172.17.0.9"},
		map[string]any{"name": "noport", "id": "a5"},
	})
	p.cfg.Set("domains", map[string]any{
		"host.test":    map[string]any{"appId": "hostapp", "subdomain": []any{"www"}, "cert": map[string]any{"ssl": map[string]any{"key": "k", "cert": "c"}}},
		"ctr.test":     map[string]any{"appId": "a2"},
		"port.test":    map[string]any{"appId": "portapp", "cert": false},
		"http.test":    map[string]any{"appId": "httpapp"},
		"missing.test": map[string]any{"appId": "ghost"},
		"noport.test":  map[string]any{"appId": "noport"},
	})
}

func TestProxyPayloadAssembly(t *testing.T) {
	cs := newControlServer(t)
	resolver := &fakeResolver{ips: map[string]string{"ctr-123": "10.5.0.2"}}
	resolver.available.Store(true)
	p, _ := newTestProxy(t, cs, resolver)
	seedApps(p)

	p.SyncConfig()
	payload := cs.nextConfig(t)

	domains, _ := payload["domains"].(map[string]any)
	want := map[string]map[string]any{
		"host.test": {
			"domain": "host.test", "port": float64(3000), "containerIP": "127.0.0.1",
			"subdomain": []any{"www"},
			"cert":      map[string]any{"ssl": map[string]any{"key": "k", "cert": "c"}},
		},
		"ctr.test": {
			"domain": "ctr.test", "port": float64(8080), "containerIP": "10.5.0.2", "container": "10.5.0.2",
			"subdomain": []any{}, "cert": map[string]any{},
		},
		"port.test": { // cert:false → {} (JS record.cert || {})
			"domain": "port.test", "port": float64(4000), "containerIP": "127.0.0.1",
			"subdomain": []any{}, "cert": map[string]any{},
		},
		"noport.test": { // the app exists, so its domain is known
			"domain": "noport.test", "port": float64(0), "offline": true,
			"subdomain": []any{}, "cert": map[string]any{},
		},
		"http.test": { // resolver fails → cached app.ip fallback
			"domain": "http.test", "port": float64(5000), "containerIP": "172.17.0.9", "container": "172.17.0.9",
			"subdomain": []any{}, "cert": map[string]any{},
		},
	}
	if len(domains) != len(want) {
		t.Errorf("payload has %d domains (%v), want %d", len(domains), keys(domains), len(want))
	}
	for name, wantEntry := range want {
		got, _ := domains[name].(map[string]any)
		if !reflect.DeepEqual(got, map[string]any(wantEntry)) {
			t.Errorf("domains[%q] =\n%#v\nwant\n%#v", name, got, wantEntry)
		}
	}

	// Container IP cached back onto the app entry (Node: app.ip = containerIP).
	apps, _ := p.cfg.Get("apps").([]any)
	ctrapp, _ := apps[1].(map[string]any)
	if ctrapp["ip"] != "10.5.0.2" {
		t.Errorf("app.ip cache = %v, want 10.5.0.2", ctrapp["ip"])
	}

	fw, _ := payload["firewall"].(map[string]any)
	if fw["enabled"] != true {
		t.Errorf("firewall = %v, want default with enabled:true", payload["firewall"])
	}
	if _, ok := payload["memory"].(map[string]any); !ok {
		t.Errorf("memory = %v, want object", payload["memory"])
	}
	// Default config has ssl = {} (truthy in JS), sent as-is.
	if !reflect.DeepEqual(payload["ssl"], map[string]any{}) {
		t.Errorf("ssl = %v, want {}", payload["ssl"])
	}
	if !reflect.DeepEqual(payload["tunnels"], []any{}) {
		t.Errorf("tunnels = %v, want []", payload["tunnels"])
	}
}

func TestProxySSLNullWhenUnset(t *testing.T) {
	cs := newControlServer(t)
	p, _ := newTestProxy(t, cs, nil)
	p.cfg.Set("ssl", nil) // JS: config.ssl || null

	p.SyncConfig()
	payload := cs.nextConfig(t)
	if payload["ssl"] != nil {
		t.Errorf("ssl = %v, want null", payload["ssl"])
	}
}

func TestProxySetTunnels(t *testing.T) {
	cs := newControlServer(t)
	p, _ := newTestProxy(t, cs, nil)
	seedApps(p)

	n := p.SetTunnels([]Tunnel{
		{Domain: "t.test", Container: "hostapp", Token: "tok"},
		{Domain: "bad.test", Container: "hostapp"}, // no token → dropped
		{Domain: "ghost.test", Container: "nosuch", Token: "tk2"},
	})
	if n != 2 {
		t.Errorf("SetTunnels = %d, want 2 (validated entries)", n)
	}

	payload := cs.nextConfig(t) // SetTunnels syncs immediately
	wantTunnels := []any{
		map[string]any{"domain": "t.test", "host": "127.0.0.1", "port": float64(3000), "token": "tok"},
		// ghost.test resolves no app → skipped from the wire payload
	}
	if !reflect.DeepEqual(payload["tunnels"], wantTunnels) {
		t.Errorf("tunnels = %#v, want %#v", payload["tunnels"], wantTunnels)
	}

	persisted := p.cfg.Map("tunnels")
	if len(persisted) != 2 || persisted["t.test"] == nil || persisted["ghost.test"] == nil {
		t.Errorf("persisted tunnels = %v", persisted)
	}
}

func TestProxyPayloadCarriesClientAuth(t *testing.T) {
	cs := newControlServer(t)
	p, _ := newTestProxy(t, cs, nil)
	seedApps(p)
	p.cfg.Set("api", map[string]any{"auth": "root"})
	p.cfg.Set("domains", map[string]any{
		"sec.test":  map[string]any{"appId": "hostapp", "subdomain": []any{"auth"}, "mtls": map[string]any{"mode": "required", "ca": []any{"c1"}}},
		"also.test": map[string]any{"appId": "hostapp"},
		"open.test": map[string]any{"appId": "portapp"},
	})
	p.cfg.Set("mtls", map[string]any{
		"cas": map[string]any{"c1": map[string]any{"cert": "PEM", "managed": true, "name": "secret-name"}},
	})
	p.SetClientCerts(&fakeCertStore{certs: mtls.CertSnapshot{Scopes: json.RawMessage(`{"fp":["auth.sec.test"]}`), Revoked: []string{}}})

	payload := pushedConfig(t, p, cs)
	domains := payload["domains"].(map[string]any)

	sec := domains["sec.test"].(map[string]any)["mtls"].(map[string]any)
	if sec["mode"] != "required" || sec["key"] != mtls.AppKey("root", "hostapp") {
		t.Fatalf("sec.test mtls = %#v", sec)
	}
	// Same app, no mode of its own: it still gets an entry, or the parent walk
	// would stay open on it and reach the protected app.
	also, ok := domains["also.test"].(map[string]any)["mtls"].(map[string]any)
	if !ok || also["key"] == nil || also["mode"] != nil {
		t.Fatalf("also.test mtls = %#v", also)
	}
	if _, has := domains["open.test"].(map[string]any)["mtls"]; has {
		t.Fatal("an unrelated app must not pay for this")
	}

	if !strings.Contains(fmt.Sprint(payload["mtls"]), "auth.sec.test") {
		t.Fatalf("store payload = %v", payload["mtls"])
	}
	raw, _ := json.Marshal(payload["mtls"])
	for _, leaked := range []string{"LEAF", "secret-name", "spki", "auth\":\"root"} {
		if strings.Contains(string(raw), leaked) {
			t.Fatalf("store payload leaked %q: %s", leaked, raw)
		}
	}
}

// The proxy decodes this payload into its own types and ignores what it does not
// know, so a renamed member here would turn a policy off without any error.
func TestClientAuthPayloadDecodesOnTheProxySide(t *testing.T) {
	cs := newControlServer(t)
	p, _ := newTestProxy(t, cs, nil)
	seedApps(p)
	p.cfg.Set("api", map[string]any{"auth": "root"})
	p.cfg.Set("domains", map[string]any{
		"sec.test": map[string]any{"appId": "hostapp", "mtls": map[string]any{
			"mode": "required", "ca": []any{"c1"},
			"hosts": map[string]any{"a.sec.test": map[string]any{"mode": "optional", "ca": []any{"c2"}}},
		}},
	})
	p.cfg.Set("mtls", map[string]any{
		"cas": map[string]any{"c1": map[string]any{"cert": "PEM", "managed": true}},
	})
	p.SetClientCerts(&fakeCertStore{certs: mtls.CertSnapshot{Scopes: json.RawMessage(`{"fp":["a.sec.test"]}`), Revoked: []string{"gone"}}})
	p.SyncConfig()

	var got proxyconfig.Config
	if err := json.Unmarshal(<-cs.configs, &got); err != nil {
		t.Fatal(err)
	}

	site := got.Domains["sec.test"].MTLS
	if site == nil || site.Mode != "required" || site.CA[0] != "c1" || site.Key != mtls.AppKey("root", "hostapp") {
		t.Fatalf("site = %+v", site)
	}
	if override := site.Hosts["a.sec.test"]; override.Mode != "optional" || override.CA[0] != "c2" {
		t.Fatalf("override = %+v", override)
	}
	if got.MTLS == nil || !got.MTLS.CAs["c1"].Managed || got.MTLS.CAs["c1"].Cert != "PEM" {
		t.Fatalf("store = %+v", got.MTLS)
	}
	if got.MTLS.Certs["fp"][0] != "a.sec.test" || got.MTLS.Revoked[0] != "gone" {
		t.Fatalf("store = %+v", got.MTLS)
	}
}

// Every routed record carries its app's key, so the proxy can sign the
// connection headers of apps that never set a client certificate policy.
func TestProxyPayloadCarriesSigningKey(t *testing.T) {
	cs := newControlServer(t)
	p, _ := newTestProxy(t, cs, nil)
	seedApps(p)
	p.cfg.Set("api", map[string]any{"auth": "root"})
	p.SyncConfig()
	var got proxyconfig.Config
	if err := json.Unmarshal(<-cs.configs, &got); err != nil {
		t.Fatal(err)
	}
	if key := got.Domains["host.test"].Key; key != mtls.AppKey("root", "hostapp") {
		t.Fatalf("host.test key = %q", key)
	}
	if got.Domains["host.test"].Key == got.Domains["port.test"].Key {
		t.Fatal("two apps share a key")
	}

	p.SetTunnels([]Tunnel{{Domain: "t.test", Container: "hostapp", Token: "tok"}})
	if err := json.Unmarshal(<-cs.configs, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Tunnels) != 1 || got.Tunnels[0].Key != got.Domains["host.test"].Key {
		t.Fatalf("tunnels = %+v: a tunnel must sign with its app's key", got.Tunnels)
	}

	p.cfg.Set("api", map[string]any{})
	p.SyncConfig()
	payload := cs.nextConfig(t)
	for name, site := range payload["domains"].(map[string]any) {
		if key, ok := site.(map[string]any)["key"]; ok {
			t.Fatalf("%s carries key %v derived from no secret", name, key)
		}
	}
	for _, tn := range payload["tunnels"].([]any) {
		if key, ok := tn.(map[string]any)["key"]; ok {
			t.Fatalf("tunnel carries key %v derived from no secret", key)
		}
	}
}

func TestProxyPayloadOmitsClientAuthWhenUnused(t *testing.T) {
	cs := newControlServer(t)
	p, _ := newTestProxy(t, cs, nil)
	seedApps(p)
	p.SetClientCerts(&fakeCertStore{certs: mtls.CertSnapshot{Scopes: json.RawMessage("{}"), Revoked: []string{}}})
	if _, has := pushedConfig(t, p, cs)["mtls"]; has {
		t.Fatal("no certificates must mean no member, the proxy payload is diffed")
	}
}

type fakeCertStore struct {
	certs mtls.CertSnapshot
	err   error
}

func (f *fakeCertStore) CertSnapshot(time.Time) (mtls.CertSnapshot, error) {
	return f.certs, f.err
}

func pushedConfig(t *testing.T, p *Proxy, cs *controlServer) map[string]any {
	t.Helper()
	p.SyncConfig()
	var out map[string]any
	if err := json.Unmarshal(<-cs.configs, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCertificateChangeTakesItsOwnRoute(t *testing.T) {
	cs := newControlServer(t)
	p, _ := newTestProxy(t, cs, nil)
	seedApps(p)
	p.cfg.Set("mtls", map[string]any{"cas": map[string]any{"c1": map[string]any{"cert": "PEM", "managed": true}}})
	p.SetClientCerts(&fakeCertStore{certs: mtls.CertSnapshot{Scopes: json.RawMessage(`{"fp":["a.test"]}`), Revoked: []string{"gone"}}})

	p.SyncClientCerts()

	var got proxyconfig.MTLS
	if err := json.Unmarshal(<-cs.clientCerts, &got); err != nil {
		t.Fatal(err)
	}
	if got.Certs["fp"][0] != "a.test" || got.Revoked[0] != "gone" || got.CAs["c1"].Cert != "PEM" {
		t.Fatalf("store = %+v", got)
	}
	if len(cs.configs) != 0 {
		t.Fatal("a full push resets the TLS caches of every other site")
	}
}

// During an update the server can be newer than the proxy it talks to.
func TestCertificateChangeReachesAnOlderProxy(t *testing.T) {
	cs := newControlServer(t)
	cs.clientCertStatus.Store(http.StatusNotFound)
	p, _ := newTestProxy(t, cs, nil)
	seedApps(p)
	p.SetClientCerts(&fakeCertStore{certs: mtls.CertSnapshot{Scopes: json.RawMessage("{}"), Revoked: []string{"gone"}}})

	p.SyncClientCerts()

	var got proxyconfig.Config
	if err := json.Unmarshal(<-cs.configs, &got); err != nil {
		t.Fatal(err)
	}
	if got.MTLS == nil || got.MTLS.Revoked[0] != "gone" {
		t.Fatalf("store = %+v", got.MTLS)
	}
}

func TestFailedCertReadKeepsTheLastGoodCopy(t *testing.T) {
	cs := newControlServer(t)
	p, _ := newTestProxy(t, cs, nil)
	seedApps(p)
	store := &fakeCertStore{certs: mtls.CertSnapshot{Scopes: json.RawMessage(`{"fp":["a.test"]}`), Revoked: []string{"gone"}}}
	p.SetClientCerts(store)
	pushedConfig(t, p, cs)

	store.err = errors.New("disk")
	var got proxyconfig.Config
	p.SyncConfig()
	if err := json.Unmarshal(<-cs.configs, &got); err != nil {
		t.Fatal(err)
	}
	if got.MTLS == nil || got.MTLS.Revoked[0] != "gone" || got.MTLS.Certs["fp"][0] != "a.test" {
		t.Fatalf("a disk hiccup must not lock everyone out or revive a revocation: %+v", got.MTLS)
	}
}

func TestFailedCertReadWithNoCopyTrustsNothing(t *testing.T) {
	cs := newControlServer(t)
	p, _ := newTestProxy(t, cs, nil)
	seedApps(p)
	p.cfg.Set("mtls", map[string]any{"cas": map[string]any{"c1": map[string]any{"cert": "PEM", "managed": true}}})
	p.SetClientCerts(&fakeCertStore{err: errors.New("disk")})

	if _, has := pushedConfig(t, p, cs)["mtls"]; has {
		t.Fatal("CAs with an empty revocation list would revive revoked certificates")
	}

	p.SyncClientCerts()
	if len(cs.clientCerts) != 0 || len(cs.configs) != 0 {
		t.Fatal("a failed read must leave the proxy with the table it has")
	}
}

func TestTunnelIsNotPushedForAClientAuthApp(t *testing.T) {
	cs := newControlServer(t)
	p, _ := newTestProxy(t, cs, nil)
	seedApps(p)
	p.cfg.Set("domains", map[string]any{
		"sec.test": map[string]any{"appId": "hostapp", "mtls": map[string]any{"mode": "optional", "ca": []any{"c1"}}},
	})
	p.tunnels = map[string]Tunnel{
		"t.test": {Domain: "t.test", Container: "hostapp", Token: "tok"},
		"u.test": {Domain: "u.test", Container: "portapp", Token: "tok"},
	}
	ips, sockets := p.resolveContainerIPs()
	tunnels := p.buildPayload(ips, sockets)["tunnels"].([]any)
	if len(tunnels) != 1 || tunnels[0].(map[string]any)["domain"] != "u.test" {
		t.Fatalf("tunnels = %#v: a tunnel would dial straight past the policy", tunnels)
	}
	if got := p.TunnelDomains("hostapp"); len(got) != 1 || got[0] != "t.test" {
		t.Fatalf("TunnelDomains = %v", got)
	}
}

func TestProxyStartRestoresTunnels(t *testing.T) {
	cs := newControlServer(t)
	p, fp := newTestProxy(t, cs, nil)
	seedApps(p)
	p.cfg.Set("tunnels", map[string]any{
		"t.test":    map[string]any{"container": "hostapp", "token": "tok"},
		"junk.test": map[string]any{"container": "hostapp"}, // no token → ignored
	})

	p.Start()
	if ensures, _ := fp.counts(); ensures != 1 {
		t.Errorf("Ensure calls = %d, want 1", ensures)
	}

	p.SyncConfig()
	payload := cs.nextConfig(t)
	tunnels, _ := payload["tunnels"].([]any)
	if len(tunnels) != 1 {
		t.Fatalf("tunnels = %#v, want the single restored tunnel", payload["tunnels"])
	}
}

func TestProxyLifecycle(t *testing.T) {
	cs := newControlServer(t)
	p, fp := newTestProxy(t, cs, nil)
	fp.running = false

	p.Check() // inactive → no-op
	if ensures, _ := fp.counts(); ensures != 0 {
		t.Errorf("Check before Start ensured %d times", ensures)
	}

	p.Start()
	p.Check()
	if ensures, _ := fp.counts(); ensures != 2 {
		t.Errorf("ensures = %d, want 2 (Start + Check)", ensures)
	}

	p.Stop()
	if _, stops := fp.counts(); stops != 1 {
		t.Errorf("stops = %d, want 1", stops)
	}
	p.Check() // stopped → inactive again
	if ensures, _ := fp.counts(); ensures != 2 {
		t.Errorf("Check after Stop respawned (%d ensures)", ensures)
	}
}

func TestProxySyncSkipsWhenSocketMissing(t *testing.T) {
	cs := newControlServer(t)
	p, fp := newTestProxy(t, cs, nil)
	fp.socket = cs.sock + ".gone"

	p.SyncConfig() // must return silently, no retry loop (Node parity)
	cs.expectNoConfig(t, 100*time.Millisecond)
}

func TestProxySyncRetriesOnConnRefused(t *testing.T) {
	dir, err := os.MkdirTemp("", "odacdp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := dir + "/mod.sock"

	// A socket file with no listener behind it (the binary "crashed"):
	// dialing it fails with ECONNREFUSED, which is in Node's retry set.
	dead, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	dead.(*net.UnixListener).SetUnlinkOnClose(false)
	dead.Close()

	cfg := newStore(t)
	p := NewProxy(cfg, t.TempDir(), nil)
	p.proc = &fakeProc{running: true, socket: sock}
	p.retryDelay = 50 * time.Millisecond

	configs := make(chan []byte, 1)
	done := make(chan struct{})
	go func() {
		p.SyncConfig()
		close(done)
	}()

	// While the first attempt fails and sleeps, replace the file with a real
	// listener; the retry must succeed.
	time.Sleep(20 * time.Millisecond)
	os.Remove(sock)
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, r.ContentLength)
		r.Body.Read(body)
		select {
		case configs <- body:
		default:
		}
		w.Write([]byte("OK"))
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("SyncConfig never returned")
	}
	select {
	case <-configs:
	case <-time.After(time.Second):
		t.Fatal("retry never delivered the config")
	}
}

func TestProxyWaitForReady(t *testing.T) {
	cs := newControlServer(t)
	p, _ := newTestProxy(t, cs, nil)

	cs.ready.Store(http.StatusServiceUnavailable)
	if p.WaitForReady(80 * time.Millisecond) {
		t.Error("WaitForReady = true while /ready returns 503")
	}

	cs.ready.Store(http.StatusOK)
	if !p.WaitForReady(2 * time.Second) {
		t.Fatal("WaitForReady = false with /ready 200")
	}
	cs.nextConfig(t) // readiness push (Node: syncConfig right after 200)
}

func TestProxyDockerWaitBeforeFirstSync(t *testing.T) {
	cs := newControlServer(t)
	resolver := &fakeResolver{ips: map[string]string{"ctr-123": "10.5.0.2"}}
	p, _ := newTestProxy(t, cs, resolver)
	seedApps(p) // ctrapp has a container port with no host port

	start := time.Now()
	go func() {
		time.Sleep(60 * time.Millisecond)
		resolver.available.Store(true)
	}()
	p.SyncConfig()
	cs.nextConfig(t)
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
		t.Errorf("sync did not wait for Docker (elapsed %v)", elapsed)
	}
}

// TestProxyPortsSentinelResolution covers the dev-branch Ports semantics
// (5a23c38/db7cdb2): host:'proxy' marks an entry proxy-routed, Ports.primary
// prefers the first proxy-routed entry over a published one, and a published
// primary routes to its host port.
func TestProxyPortsSentinelResolution(t *testing.T) {
	cs := newControlServer(t)
	resolver := &fakeResolver{ips: map[string]string{"sentinel": "10.5.0.7", "mixed": "10.5.0.8"}}
	resolver.available.Store(true)
	p, _ := newTestProxy(t, cs, resolver)

	p.cfg.Set("apps", []any{
		map[string]any{"name": "sentinel", "id": "s1",
			"ports": []any{map[string]any{"host": "proxy", "container": float64(3001)}}},
		map[string]any{"name": "mixed", "id": "s2",
			"ports": []any{
				map[string]any{"host": "8080", "container": float64(80)},
				map[string]any{"host": "proxy", "container": float64(3000)},
			}},
		map[string]any{"name": "published", "id": "s3",
			"ports": []any{map[string]any{"host": "9090", "container": float64(80), "public": true}}},
		map[string]any{"name": "proxynoport", "id": "s4",
			"ports": []any{map[string]any{"host": "proxy"}}},
	})
	p.cfg.Set("domains", map[string]any{
		"sentinel.test":  map[string]any{"appId": "sentinel"},
		"mixed.test":     map[string]any{"appId": "mixed"},
		"published.test": map[string]any{"appId": "published"},
		"noport.test":    map[string]any{"appId": "proxynoport"},
	})

	p.SyncConfig()
	payload := cs.nextConfig(t)
	domains, _ := payload["domains"].(map[string]any)

	want := map[string]map[string]any{
		"sentinel.test": { // host:'proxy' → container network
			"domain": "sentinel.test", "port": float64(3001), "containerIP": "10.5.0.7", "container": "10.5.0.7",
			"subdomain": []any{}, "cert": map[string]any{},
		},
		"mixed.test": { // primary = first PROXY-routed entry, not ports[0]
			"domain": "mixed.test", "port": float64(3000), "containerIP": "10.5.0.8", "container": "10.5.0.8",
			"subdomain": []any{}, "cert": map[string]any{},
		},
		"noport.test": { // proxy entry without a container port
			"domain": "noport.test", "port": float64(0), "offline": true,
			"subdomain": []any{}, "cert": map[string]any{},
		},
		"published.test": { // published primary → host port, host network
			"domain": "published.test", "port": float64(9090), "containerIP": "127.0.0.1",
			"subdomain": []any{}, "cert": map[string]any{},
		},
	}
	if len(domains) != len(want) {
		t.Errorf("payload has %d domains (%v), want %d", len(domains), keys(domains), len(want))
	}
	for name, wantEntry := range want {
		got, _ := domains[name].(map[string]any)
		if !reflect.DeepEqual(got, map[string]any(wantEntry)) {
			t.Errorf("domains[%q] =\n%#v\nwant\n%#v", name, got, wantEntry)
		}
	}
}

// A host-networked app has no container IP: the proxy must route it on
// loopback (ODAC shares the host namespace) instead of inspecting Docker,
// even when an inspect would answer with a stale bridge address.
func TestProxyHostNetworkRoutesToLoopback(t *testing.T) {
	cs := newControlServer(t)
	resolver := &fakeResolver{ips: map[string]string{"hostapp": "10.5.0.9"}}
	resolver.available.Store(true)
	p, _ := newTestProxy(t, cs, resolver)

	p.cfg.Set("apps", []any{
		map[string]any{"name": "hostapp", "id": "h1", "networkMode": "host",
			"ip":    "10.5.0.9", // stale cache from its bridge days
			"ports": []any{map[string]any{"host": "proxy", "container": float64(7860)}}},
	})
	p.cfg.Set("domains", map[string]any{"hostapp.test": map[string]any{"appId": "hostapp"}})

	p.SyncConfig()
	payload := cs.nextConfig(t)
	domains, _ := payload["domains"].(map[string]any)
	want := map[string]any{
		"domain": "hostapp.test", "port": float64(7860),
		"containerIP": "127.0.0.1", "container": "127.0.0.1",
		"subdomain": []any{}, "cert": map[string]any{},
	}
	got, _ := domains["hostapp.test"].(map[string]any)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("domains[hostapp.test] =\n%#v\nwant\n%#v", got, want)
	}
}

// hasContainerApps must treat the 'proxy' sentinel like a missing host
// (Ports.isProxy), and a published container port as NOT container-network.
func TestHasContainerAppsSentinel(t *testing.T) {
	mk := func(entry map[string]any) []any {
		return []any{map[string]any{"name": "a", "ports": []any{entry}}}
	}
	if !hasContainerApps(mk(map[string]any{"host": "proxy", "container": float64(3000)})) {
		t.Error("host:'proxy' + container should count as a container app")
	}
	if !hasContainerApps(mk(map[string]any{"container": float64(3000)})) {
		t.Error("legacy missing host + container should count as a container app")
	}
	if hasContainerApps(mk(map[string]any{"host": "8080", "container": float64(3000)})) {
		t.Error("published entry should NOT count as a container app")
	}
	if hasContainerApps(mk(map[string]any{"host": "proxy"})) {
		t.Error("proxy entry without a container port should NOT count")
	}
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// acmeServer fakes the proxy's /acme/challenge endpoints (contract 0.3),
// recording bodies and answering a scripted status.
type acmeServer struct {
	sock   string
	mu     sync.Mutex
	posts  []map[string]any
	dels   []map[string]any
	status int
}

func newACMEServer(t *testing.T) *acmeServer {
	t.Helper()
	dir, err := os.MkdirTemp("", "odacacme")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })

	as := &acmeServer{sock: filepath.Join(dir, "proxy.sock"), status: http.StatusOK}
	mux := http.NewServeMux()
	mux.HandleFunc("/acme/challenge", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		as.mu.Lock()
		if r.Method == http.MethodDelete {
			as.dels = append(as.dels, body)
		} else {
			as.posts = append(as.posts, body)
		}
		status := as.status
		as.mu.Unlock()
		w.WriteHeader(status)
	})

	l, err := net.Listen("unix", as.sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return as
}

func TestProxySetACMEChallenge(t *testing.T) {
	as := newACMEServer(t)
	cfg := newStore(t)
	p := NewProxy(cfg, t.TempDir(), nil)
	p.proc = &fakeProc{running: true, socket: as.sock}

	if err := p.SetACMEChallenge("tok-1", "tok-1.thumb"); err != nil {
		t.Fatalf("SetACMEChallenge: %v", err)
	}
	as.mu.Lock()
	posts := append([]map[string]any(nil), as.posts...)
	as.mu.Unlock()
	if len(posts) != 1 || posts[0]["token"] != "tok-1" || posts[0]["keyAuthorization"] != "tok-1.thumb" {
		t.Fatalf("posts = %v", posts)
	}

	// Non-200 propagates (the SSL module falls back to DNS-01 on it).
	as.mu.Lock()
	as.status = http.StatusBadRequest
	as.mu.Unlock()
	err := p.SetACMEChallenge("tok-2", "x")
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("err = %v", err)
	}

	// Proxy not running → error without a request.
	p.proc = &fakeProc{running: false, socket: as.sock}
	if err := p.SetACMEChallenge("tok-3", "x"); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("err = %v", err)
	}
}

func TestProxyDeleteACMEChallenge(t *testing.T) {
	as := newACMEServer(t)
	cfg := newStore(t)
	p := NewProxy(cfg, t.TempDir(), nil)
	p.proc = &fakeProc{running: true, socket: as.sock}

	p.DeleteACMEChallenge("tok-1")
	as.mu.Lock()
	dels := append([]map[string]any(nil), as.dels...)
	as.mu.Unlock()
	if len(dels) != 1 || dels[0]["token"] != "tok-1" {
		t.Fatalf("dels = %v", dels)
	}

	// Best-effort: no proxy, no panic, no request.
	p.proc = &fakeProc{running: false}
	p.DeleteACMEChallenge("tok-2")
}

func TestContainerAppWithNoAddressIsOffline(t *testing.T) {
	cs := newControlServer(t)
	resolver := &fakeResolver{ips: map[string]string{}}
	resolver.available.Store(true)
	p, _ := newTestProxy(t, cs, resolver)
	p.cfg.Set("apps", []any{
		map[string]any{"name": "api", "id": "a1", "ports": []any{map[string]any{"container": float64(1453)}}},
	})
	p.cfg.Set("domains", map[string]any{"api.test": map[string]any{"appId": "api"}})

	p.SyncConfig()
	domains, _ := cs.nextConfig(t)["domains"].(map[string]any)
	want := map[string]any{
		"domain": "api.test", "offline": true, "port": float64(0),
		"subdomain": []any{}, "cert": map[string]any{},
	}
	if !reflect.DeepEqual(domains["api.test"], want) {
		t.Fatalf("api.test = %#v, want %#v", domains["api.test"], want)
	}
}
