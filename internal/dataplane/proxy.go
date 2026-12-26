package dataplane

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"odac/internal/config"
	"odac/internal/logx"
	"odac/internal/mtls"
	"odac/internal/netmode"
	"odac/internal/ports"
	"odac/internal/proxy/errorpage"
	"odac/internal/report"
	"odac/internal/rundir"
	"odac/internal/supervise"
)

// ContainerIPs resolves container IPs for container-network apps. The real
// implementation lands with the Container port (task 3.4); a nil resolver
// falls back to each app's cached ip, exactly like Node when Docker is
// unreachable.
type ContainerIPs interface {
	// Available reports whether Docker is reachable (Container.available).
	Available() bool
	// GetBackend resolves a container name or ID to its network IP and, when
	// socketRoot is set, to the backend socket directory the container
	// mounts directly under it ("" when it mounts none).
	GetBackend(nameOrID, socketRoot string) (ip, socketDir string, err error)
}

// Tunnel is one Hub-managed tunnel route.
type Tunnel struct {
	Domain    string
	Container string
	Token     string
}

// ClientCertStore is where issued client certificates live. They left the config
// store because of their number, so the proxy payload has to ask for them.
// domains.MTLS implements it. It must not take the config lock: payloads are
// assembled around it.
type ClientCertStore interface {
	CertSnapshot(now time.Time) (mtls.CertSnapshot, error)
}

// Analytics is what the proxy needs from odac-server's analytics service
// (internal/analytics): the §9.4 fields of every config push, and one last drain
// before the proxy stops, since its buffer lives in memory. Site and GeoPath run
// while the payload is assembled under the config write lock, so they must not
// take it.
type Analytics interface {
	// Site returns a record's analytics block: on, pageviews, bucket, top.
	Site(domain string) map[string]any
	// GeoPath is the installed GeoIP database, or "".
	GeoPath() string
	// FinalDrain pulls what the proxy buffered before it goes away.
	FinalDrain()
}

// ErrAnalyticsUnsupported is DrainAnalytics' answer from a proxy that predates
// the analytics drain.
var ErrAnalyticsUnsupported = errors.New("proxy has no analytics drain")

// errProxyDown is DrainAnalytics' answer while no proxy is running.
var errProxyDown = errors.New("proxy is not running")

// maxDrainBytes bounds one drain answer. The proxy's own caps (65,536 pageviews
// and 65,536 rows) keep a real one near 40 MB.
const maxDrainBytes = 256 << 20

// Proxy is the Go port of server/src/Proxy.js: supervises bin/odac-proxy and
// pushes routing/firewall/tunnel config per contracts/proxy-control.md.
type Proxy struct {
	cfg        *config.Store
	log        *logx.Logger
	proc       process
	containers ContainerIPs

	retryDelay time.Duration // sync retry spacing (1s)
	readyPoll  time.Duration // waitForReady poll (200ms)
	dockerWait time.Duration // max Docker wait on first sync (3s)
	dockerPoll time.Duration // Docker availability poll (100ms)

	syncMu    sync.Mutex // serializes config pushes (Node's event loop did)
	lastCerts *mtls.CertSnapshot

	mu        sync.Mutex
	active    bool
	certStore ClientCertStore
	analytics Analytics
	tunnels   map[string]Tunnel // by domain; full-replace semantics
}

// NewProxy wires the service. containers may be nil until task 3.4.
func NewProxy(cfg *config.Store, binDir string, containers ContainerIPs) *Proxy {
	p := &Proxy{
		cfg:        cfg,
		log:        logx.New("Proxy"),
		containers: containers,
		retryDelay: time.Second,
		readyPoll:  200 * time.Millisecond,
		dockerWait: 3 * time.Second,
		dockerPoll: 100 * time.Millisecond,
		tunnels:    map[string]Tunnel{},
	}
	p.proc = supervise.New(supervise.Options{
		Name:         "proxy",
		Binary:       "odac-proxy",
		SocketEnv:    "ODAC_SOCKET_PATH",
		Display:      "Proxy",
		BinDir:       binDir,
		RunDir:       rundir.Control(cfg.BaseDir()),
		LegacyRunDir: rundir.App(cfg.BaseDir()),
		Log:          p.log,
		OnSync:       p.SyncConfig,
		OnExit:       func(pid int, st *os.ProcessState) { report.Exited(report.Proxy, pid, st) },
		Env:          proxyEnv(cfg.BaseDir()),
	})
	return p
}

func proxyEnv(base string) []string {
	if root := rundir.Backends(base); root != "" {
		return []string{"ODAC_BACKEND_SOCKET_DIR=" + root}
	}
	return nil
}

// Start ports start(): restore persisted tunnels, then spawn/adopt.
func (p *Proxy) Start() {
	p.mu.Lock()
	p.active = true
	for domain, v := range p.cfg.Map("tunnels") {
		val, _ := v.(map[string]any)
		if val != nil && truthy(val["token"]) && truthy(val["container"]) {
			p.tunnels[domain] = Tunnel{Domain: domain, Container: str(val["container"]), Token: str(val["token"])}
		}
	}
	restored := len(p.tunnels)
	p.mu.Unlock()
	if restored > 0 {
		p.log.Log("Restored %d tunnel(s) from config", restored)
	}
	p.proc.Ensure()
}

// Stop ports stop(): SIGTERM the binary, unlink its socket, cancel timers.
// Analytics drains the proxy first: its buffer is in memory, and an update's
// outgoing server stops its proxy this way after the handover.
func (p *Proxy) Stop() {
	p.mu.Lock()
	p.active = false
	a := p.analytics
	p.mu.Unlock()
	if a != nil && p.proc.Running() {
		a.FinalDrain()
	}
	p.proc.Stop()
}

// SetAnalytics connects the analytics service: the payload carries its fields
// from the next push on, and Stop drains through it.
func (p *Proxy) SetAnalytics(a Analytics) {
	p.mu.Lock()
	p.analytics = a
	p.mu.Unlock()
}

// DrainAnalytics returns and clears what the proxy buffered for analytics
// (GET /analytics/drain, D15), read whole: the proxy has already forgotten it.
func (p *Proxy) DrainAnalytics() ([]byte, error) {
	if !p.proc.Running() {
		return nil, errProxyDown
	}
	sock := p.proc.SocketPath()
	if _, err := os.Stat(sock); err != nil {
		return nil, errProxyDown
	}
	resp, err := socketClient(sock, controlTimeout).Get("http://localhost/analytics/drain")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		io.Copy(io.Discard, resp.Body)
		return nil, ErrAnalyticsUnsupported
	}
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, resp.Body)
		return nil, fmt.Errorf("analytics drain answered %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDrainBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxDrainBytes {
		return nil, errors.New("analytics drain over the size cap")
	}
	return body, nil
}

// Check runs on the 1s tick: respawn the binary if it is gone.
func (p *Proxy) Check() {
	p.mu.Lock()
	active := p.active
	p.mu.Unlock()
	if active {
		p.proc.Ensure()
	}
}

// PurgeCache ports purgeCache(): flush the proxy's static-asset cache via
// POST /cache/purge (contract 0.3) — whole cache when domain is empty.
// Returns the purged entry count; transport errors log and return 0 like
// Node's catch.
func (p *Proxy) PurgeCache(domain string) int {
	sock := p.proc.SocketPath()
	if _, err := os.Stat(sock); err != nil {
		return 0 // proxy not running / socket gone (Node: !#proxyProcess)
	}

	payload := map[string]any{}
	if domain != "" {
		payload["domain"] = domain
	}

	envelope, err := requestJSON(sock, "POST", "/cache/purge", payload, controlTimeout)
	if err != nil {
		p.log.Error("Failed to purge cache: %s", err.Error())
		return 0
	}
	purged := 0
	if n, ok := envelope["purged"].(float64); ok {
		purged = int(n)
	}
	if purged > 0 {
		suffix := ""
		if domain != "" {
			suffix = " for " + domain
		}
		p.log.Log("Cache purged: " + fmt.Sprintf("%d", purged) + " entries" + suffix)
	}
	return purged
}

// PurgeCacheForApp ports purgeCacheForApp(): purge every domain mapped to
// the app (matched by name or id, whichever config.domains recorded).
// Deviation from Node (deliberate): Node's `if (!appId) return` also skips
// the numeric id 0 — the FIRST app ever created (ids start at 0) never got
// its cache purged. Only nil/"" no-op here.
func (p *Proxy) PurgeCacheForApp(appID any) {
	if appID == nil || appID == "" {
		return
	}

	var targets []string
	p.cfg.View(func() {
		domains, _ := p.cfg.Get("domains").(map[string]any)
		for domainName, rec := range domains {
			record, _ := rec.(map[string]any)
			if record != nil && record["appId"] == appID {
				targets = append(targets, domainName)
			}
		}
	})

	sort.Strings(targets) // map order is random; Node walked insertion order
	for _, domain := range targets {
		p.PurgeCache(domain)
	}
}

// SetACMEChallenge ports setACMEChallenge(): push an HTTP-01 challenge token
// to the proxy via POST /acme/challenge (contract 0.3) so it answers
// /.well-known/acme-challenge/<token> on port 80. Unlike the other pushes
// this one PROPAGATES failure — the SSL module must fall back to DNS-01 when
// the proxy cannot serve the token (Node throws on !== 200 the same way).
func (p *Proxy) SetACMEChallenge(token, keyAuthorization string) error {
	if !p.proc.Running() {
		return errors.New("Proxy process not running")
	}
	sock := p.proc.SocketPath()
	if _, err := os.Stat(sock); err != nil {
		return errors.New("Proxy API not available")
	}

	status, err := requestStatus(sock, "POST", "/acme/challenge",
		map[string]any{"keyAuthorization": keyAuthorization, "token": token})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("Proxy returned HTTP %d for ACME challenge", status)
	}
	return nil
}

// DeleteACMEChallenge ports deleteACMEChallenge(): best-effort removal of a
// served HTTP-01 token via DELETE /acme/challenge. Failures only log — the
// token expires with the proxy's own TTL anyway.
func (p *Proxy) DeleteACMEChallenge(token string) {
	if !p.proc.Running() {
		return
	}
	sock := p.proc.SocketPath()
	if _, err := os.Stat(sock); err != nil {
		return
	}
	if _, err := requestStatus(sock, "DELETE", "/acme/challenge", map[string]any{"token": token}); err != nil {
		p.log.Error("Failed to delete ACME challenge token: %s", err.Error())
	}
}

// SetTunnels ports setTunnels(): the Hub always sends the complete list, so
// this is a full replace — missing entries are deletions. Persists
// config.tunnels and syncs immediately. Returns the configured count; the
// API-result envelope around it lands with tasks 3.3/3.6.
func (p *Proxy) SetTunnels(tunnels []Tunnel) int {
	incoming := map[string]Tunnel{}
	persist := map[string]any{}
	for _, t := range tunnels {
		if t.Domain == "" || t.Token == "" || t.Container == "" {
			continue
		}
		incoming[t.Domain] = t
		persist[t.Domain] = map[string]any{"container": t.Container, "token": t.Token}
	}

	p.mu.Lock()
	p.tunnels = incoming
	p.mu.Unlock()
	p.cfg.Set("tunnels", persist)

	p.log.Log("Tunnel config replaced: %d tunnel(s)", len(incoming))
	p.SyncConfig()
	return len(incoming)
}

// TunnelDomains lists the tunnel routes pointing at an app.
func (p *Proxy) TunnelDomains(app string) []string {
	var out []string
	for _, tn := range p.tunnelList() {
		if tn.Container == app {
			out = append(out, tn.Domain)
		}
	}
	return out
}

// WaitForReady ports waitForReady(): poll /ready every 200ms until both :80
// and :443 are bound, then push config immediately so the binary routes with
// current state the moment it serves. Used by the updater handshake (3.7).
func (p *Proxy) WaitForReady(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if p.proc.Running() {
			sock := p.proc.SocketPath()
			if _, err := os.Stat(sock); err == nil {
				if status, err := getStatus(sock, "/ready", time.Second); err == nil && status == 200 {
					p.SyncConfig()
					return true
				}
			}
		}
		time.Sleep(p.readyPoll)
	}
	return false
}

// SetClientCerts closes the seam with domains.MTLS, which already needs this
// service to push its changes.
func (p *Proxy) SetClientCerts(store ClientCertStore) {
	p.mu.Lock()
	p.certStore = store
	p.mu.Unlock()
}

// certSnapshot reads the certificates for a push, outside the value lock since it
// scans the whole store. On a read failure the last good copy is the right answer:
// sending nothing would lock out every required host over a disk hiccup. Only with
// no good copy at all does it report false, and the proxy then gets no CAs and
// trusts nothing, because an empty revocation list would revive revoked certificates.
// Caller holds syncMu.
func (p *Proxy) certSnapshot() (mtls.CertSnapshot, bool) {
	p.mu.Lock()
	store := p.certStore
	p.mu.Unlock()
	if store == nil {
		return mtls.CertSnapshot{}, true
	}
	certs, err := store.CertSnapshot(time.Now())
	if err == nil {
		p.lastCerts = &certs
		return certs, true
	}
	p.log.Error(fmt.Sprintf("Failed to read client certificates: %s", err))
	if p.lastCerts != nil {
		return *p.lastCerts, true
	}
	return mtls.CertSnapshot{}, false
}

// SyncClientCerts pushes only the client certificates. Issuing one must not cost
// every other site what a full push costs: /config resets the proxy's TLS and OCSP
// caches. A proxy from before this route answers 404, so anything but success falls
// back to the full push, which carries the same data.
func (p *Proxy) SyncClientCerts() {
	p.syncMu.Lock()
	defer p.syncMu.Unlock()
	if !p.proc.Running() {
		return
	}
	sock := p.proc.SocketPath()
	if _, err := os.Stat(sock); err != nil {
		return
	}
	certs, ok := p.certSnapshot()
	if !ok {
		return // the proxy keeps the table it has
	}
	var body []byte
	var marshalErr error
	p.cfg.View(func() {
		body, marshalErr = json.Marshal(mtls.StorePayload(p.cfg.Map("mtls"), certs))
	})
	if marshalErr == nil {
		status, err := postStatus(sock, "/client-certs", body)
		if err == nil && status == http.StatusOK {
			return
		}
	}
	p.syncConfig(0)
}

// SyncConfig pushes the full routing config (Proxy.js syncConfig).
func (p *Proxy) SyncConfig() {
	p.syncMu.Lock()
	defer p.syncMu.Unlock()
	p.syncConfig(0)
}

func (p *Proxy) syncConfig(retry int) {
	p.log.Log("Proxy: syncConfig called (Retry: %d)", retry)
	if !p.proc.Running() {
		return
	}
	sock := p.proc.SocketPath()
	if _, err := os.Stat(sock); err != nil {
		return // socket not ready yet
	}

	p.dockerWaitFirstSync(retry)

	certs, certsOK := p.certSnapshot()
	ips, sockets := p.resolveContainerIPs()

	// Payload assembly and marshal run under the config value WRITE lock:
	// resolveBackend caches container IPs back onto the live app entries
	// (app.ip), so this is a mutation, not just a read. Docker is asked
	// before it (resolveContainerIPs) and the send happens after it, so the
	// lock every config reader takes never waits on the daemon.
	var body []byte
	var marshalErr error
	p.cfg.Mutate(func() {
		payload := p.buildPayload(ips, sockets)
		if certsOK {
			if store := mtls.StorePayload(p.cfg.Map("mtls"), certs); store != nil {
				payload["mtls"] = store
			}
		}
		body, marshalErr = json.Marshal(payload)
	})
	if marshalErr != nil {
		p.log.Error(fmt.Sprintf("Failed to sync config to proxy: %s", marshalErr))
		return
	}
	if err := postRaw(sock, "/config", body); err != nil {
		if retry < syncRetries && retryable(err) {
			p.log.Log(fmt.Sprintf("Config sync failed (%s). Retrying in 1s...", errCode(err)))
			time.Sleep(p.retryDelay)
			p.syncConfig(retry + 1)
			return
		}
		p.log.Error(fmt.Sprintf("Failed to sync config to proxy: %s", err))
	}
}

// dockerWaitFirstSync ports the boot guard: with container-network apps
// present, the first attempt waits ≤3s for Docker so backends don't fall
// back to 127.0.0.1. Runs before the value lock — it sleeps.
func (p *Proxy) dockerWaitFirstSync(retry int) {
	if retry != 0 || p.containers == nil {
		return
	}
	hasContainer := false
	p.cfg.View(func() {
		apps, _ := p.cfg.Get("apps").([]any)
		hasContainer = hasContainerApps(apps)
	})
	if !hasContainer {
		return
	}
	deadline := time.Now().Add(p.dockerWait)
	for !p.containers.Available() && time.Now().Before(deadline) {
		time.Sleep(p.dockerPoll)
	}
}

// resolveTimeBudget bounds the container IP lookups of one sync. Each
// lookup has its own timeout; this keeps a stalled daemon from costing that
// timeout once per app while syncMu is held. Apps past the budget use their
// cached app.ip, as when Docker is unreachable.
const resolveTimeBudget = 5 * time.Second

// resolveContainerIPs asks Docker for the address of every container a
// domain or tunnel routes to, once per container, before syncConfig takes
// the config write lock. Both results are keyed by containerTarget. sockets
// holds a container's backend socket only when the same lookup produced its
// address and the socket exists, so a cached address never carries one.
func (p *Proxy) resolveContainerIPs() (ips, sockets map[string]string) {
	ips, sockets = map[string]string{}, map[string]string{}
	if p.containers == nil {
		return ips, sockets
	}
	root := rundir.Backends(p.cfg.BaseDir())
	targets := map[string]bool{}
	p.cfg.View(func() {
		apps, _ := p.cfg.Get("apps").([]any)
		add := func(app map[string]any) {
			if target := containerTarget(app); target != "" {
				targets[target] = true
			}
		}
		for _, rec := range p.cfg.Map("domains") {
			if record, _ := rec.(map[string]any); record != nil {
				if app := findApp(apps, record["appId"]); app != nil {
					add(app)
				}
			}
		}
		for _, tn := range p.tunnelList() {
			if app := findAppByName(apps, tn.Container); app != nil {
				add(app)
			}
		}
	})

	names := make([]string, 0, len(targets))
	for target := range targets {
		names = append(names, target)
	}
	sort.Strings(names)
	deadline := time.Now().Add(resolveTimeBudget)
	for i, target := range names {
		if time.Now().After(deadline) {
			p.log.Log("Proxy: Docker lookups over budget, %d container(s) use their cached address", len(names)-i)
			break
		}
		ip, dir, err := p.containers.GetBackend(target, root)
		if err != nil || ip == "" {
			continue
		}
		ips[target] = ip
		if dir != "" {
			sock := filepath.Join(dir, rundir.BackendSocket)
			if fi, err := os.Lstat(sock); err == nil && fi.Mode().Type() == fs.ModeSocket {
				sockets[target] = sock
			}
		}
	}
	return ips, sockets
}

// buildPayload assembles the /config body, except its mtls member, which syncConfig
// adds. ips and sockets are what resolveContainerIPs found. Caller holds
// cfg.Mutate (see syncConfig).
func (p *Proxy) buildPayload(ips, sockets map[string]string) map[string]any {
	domains := p.cfg.Map("domains")
	apps, _ := p.cfg.Get("apps").([]any)

	clientAuthApps := mtls.AppIDs(domains)
	authKey, _ := p.cfg.Map("api")["auth"].(string)
	p.mu.Lock()
	analytics := p.analytics
	p.mu.Unlock()

	proxyDomains := map[string]any{}
	for name, rec := range domains {
		record, _ := rec.(map[string]any)
		if record == nil {
			continue
		}
		app := findApp(apps, record["appId"])
		if app == nil {
			p.log.Log("Proxy: App %s not found for domain %s", record["appId"], name)
			continue
		}
		backend, why := p.resolveBackend(app, ips)
		entry := map[string]any{
			"domain":    name,
			"subdomain": orList(record["subdomain"]),
			"cert":      orMap(record["cert"]),
		}
		if backend == nil {
			p.log.Log("Proxy: Domain [%s] -> App [%s] is offline: %s", name, app["name"], why)
			markOffline(entry)
		} else {
			target := "Host Network"
			if backend.internal {
				target = "Container Network"
			}
			p.log.Log("Proxy: Routing domain [%s] -> App [%s] via %s (%s:%d)", name, app["name"], target, backend.host, backend.port)
			entry["port"] = backend.port
			entry["containerIP"] = backend.host
			if backend.internal {
				entry["container"] = backend.host
				if sock := sockets[containerTarget(app)]; sock != "" {
					entry["socket"] = sock
				}
			}
		}
		appKey := mtls.AppKey(authKey, mtls.AppIdentity(app))
		if authKey != "" {
			entry["key"] = appKey
		}
		if clientAuthApps[fmt.Sprint(record["appId"])] {
			entry["mtls"] = mtls.DomainPayload(record, appKey)
		}
		if record["errorPage"] == true {
			entry["errorPage"] = errorpage.Path(p.cfg.BaseDir(), name)
		}
		if analytics != nil {
			entry["analytics"] = analytics.Site(name)
		}
		proxyDomains[name] = entry
	}

	tunnels := []any{}
	for _, tn := range p.tunnelList() {
		app := findAppByName(apps, tn.Container)
		if app == nil {
			p.log.Log(fmt.Sprintf("Tunnel: App not found for container %s (domain: %s)", tn.Container, tn.Domain))
			continue
		}
		// A tunnel dials the backend directly, past every check in the proxy. The
		// mTLS door refuses this pairing too; this one covers a tunnel set later
		// and a hand-edited config.
		if clientAuthApps[fmt.Sprint(app["name"])] || clientAuthApps[fmt.Sprint(app["id"])] {
			p.log.Log(fmt.Sprintf("Tunnel: Skipping %s, app %s uses client certificates", tn.Domain, tn.Container))
			continue
		}
		backend, why := p.resolveBackend(app, ips)
		entry := map[string]any{"domain": tn.Domain, "token": tn.Token}
		if backend == nil {
			p.log.Log(fmt.Sprintf("Tunnel: %s is offline, app %s: %s", tn.Domain, tn.Container, why))
			markOffline(entry)
		} else {
			entry["host"], entry["port"] = backend.host, backend.port
		}
		if authKey != "" {
			entry["key"] = mtls.AppKey(authKey, mtls.AppIdentity(app))
		}
		if analytics != nil {
			entry["analytics"] = analytics.Site(tn.Domain)
		}
		tunnels = append(tunnels, entry)
	}

	p.log.Log("Proxy: Syncing %d domains, %d tunnels", len(proxyDomains), len(tunnels))

	total, used := memInfo()
	firewall := p.cfg.Get("firewall")
	if !truthy(firewall) {
		firewall = map[string]any{"enabled": true}
	}
	var ssl any // JSON null when unset (Node: config.ssl || null)
	if v := p.cfg.Get("ssl"); truthy(v) {
		ssl = v
	}

	payload := map[string]any{
		"domains":  proxyDomains,
		"firewall": firewall,
		"memory":   map[string]any{"total": total, "used": used},
		"ssl":      ssl,
		"tunnels":  tunnels,
	}
	if analytics != nil {
		payload["analytics"] = map[string]any{"geo": analytics.GeoPath()}
	}
	return payload
}

// tunnelList snapshots the tunnel map, sorted by domain for a deterministic
// payload (Node emitted Map insertion order; the binary treats the list as a
// set, so ordering is free to differ).
func (p *Proxy) tunnelList() []Tunnel {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Tunnel, 0, len(p.tunnels))
	for _, t := range p.tunnels {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Domain < out[j].Domain })
	return out
}

type backendInfo struct {
	host     string
	port     int
	internal bool
}

// markOffline turns a domain or tunnel entry into one without a backend. Port 0
// and no address are for a proxy that predates the field: nothing can listen on
// port 0, so it fails to connect where a real port would reach loopback.
func markOffline(entry map[string]any) {
	entry["offline"] = true
	entry["port"] = 0
}

// backendPort is the port half of #resolveAppBackend (dev 5a23c38/db7cdb2
// semantics): Ports.primary picks the first proxy-routed entry (missing host
// or the 'proxy' sentinel), else ports[0]; a published primary routes to its
// host port, a proxy-routed one to its container port over the container
// network; then app.port → app.http. Zero means no port.
func backendPort(app map[string]any) (port int, internal bool) {
	portList, _ := app["ports"].([]any)
	if primary := ports.Primary(portList); primary != nil {
		if ports.IsPublished(primary) {
			return jsParseInt(primary["host"]), false
		} else if truthy(primary["container"]) {
			return jsParseInt(primary["container"]), true
		}
	} else if truthy(app["port"]) {
		return jsParseInt(app["port"]), false
	} else if truthy(app["http"]) {
		return jsParseInt(app["http"]), true
	}
	return 0, false
}

// containerTarget names the container whose address the app's backend
// needs, or "" when the backend is not reached over a container network.
func containerTarget(app map[string]any) string {
	port, internal := backendPort(app)
	if port == 0 || !internal || netmode.IsHost(app["networkMode"]) {
		return ""
	}
	target := app["activeContainerId"]
	if !truthy(target) {
		target = app["name"]
	}
	return str(target)
}

// resolveBackend finds where an app's traffic goes, or nil and the reason when
// it has no backend and its domains go out offline. Never guess an address
// here: loopback, or one the app no longer holds, hands its public traffic to
// whatever answers there.
//
// An address Docker just reported wins over the record, since a container that
// has one is running. The cached app.ip only covers a Docker that did not
// answer or a container between two starts, so it is refused for a stopped app
// (the engine gives a freed address to the next container) and when another
// container is seen holding it.
func (p *Proxy) resolveBackend(app map[string]any, ips map[string]string) (*backendInfo, string) {
	port, internal := backendPort(app)
	if port == 0 {
		return nil, "no port found"
	}

	stopped := app["active"] == false // absent on records from before the flag
	hostMode := internal && netmode.IsHost(app["networkMode"])
	if stopped && (!internal || hostMode) {
		return nil, "app is stopped"
	}
	if hostMode {
		// A host-namespace app has no container IP to inspect: it binds the
		// port on the host, and ODAC shares that namespace, so the container
		// port is already reachable on loopback.
		return &backendInfo{host: netmode.LoopbackAddr, port: port, internal: internal}, ""
	}

	host := "127.0.0.1"
	if internal {
		target := containerTarget(app)
		if resolved := ips[target]; resolved != "" {
			// Cache like Node (app.ip = containerIP): the live config map is
			// mutated without marking the module dirty — it persists whenever
			// the app module is next saved for another reason.
			app["ip"] = resolved
			host = resolved
		} else if stopped {
			return nil, "app is stopped"
		} else if !truthy(app["ip"]) {
			return nil, "no container address known"
		} else if host = str(app["ip"]); heldByAnother(ips, target, host) {
			return nil, "its last address belongs to another container"
		}
	}

	return &backendInfo{host: host, port: port, internal: internal}, ""
}

// heldByAnother reports whether Docker gave ip to a container other than target.
func heldByAnother(ips map[string]string, target, ip string) bool {
	for name, addr := range ips {
		if addr == ip && name != target {
			return true
		}
	}
	return false
}

// findApp ports apps.find(a => a.name === record.appId || a.id === record.appId).
func findApp(apps []any, appID any) map[string]any {
	for _, a := range apps {
		app, _ := a.(map[string]any)
		if app == nil {
			continue
		}
		if jsEqual(app["name"], appID) || jsEqual(app["id"], appID) {
			return app
		}
	}
	return nil
}

// findAppByName ports apps.find(a => a.name === val.container).
func findAppByName(apps []any, name string) map[string]any {
	for _, a := range apps {
		app, _ := a.(map[string]any)
		if app != nil && jsEqual(app["name"], name) {
			return app
		}
	}
	return nil
}

// hasContainerApps ports apps.some(a => a.ports?.some(p => p.container && Ports.isProxy(p))).
func hasContainerApps(apps []any) bool {
	for _, a := range apps {
		app, _ := a.(map[string]any)
		if app == nil {
			continue
		}
		portList, _ := app["ports"].([]any)
		for _, pp := range portList {
			pm, _ := pp.(map[string]any)
			if pm != nil && truthy(pm["container"]) && ports.IsProxy(pm) {
				return true
			}
		}
	}
	return false
}
