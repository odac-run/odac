package dataplane

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"odac/internal/config"
	"odac/internal/logx"
	"odac/internal/report"
	"odac/internal/rundir"
	"odac/internal/supervise"
)

// DNSService is what Mail borrows from the DNS service: the detected
// address set for the config payload and record creation for publishing
// DKIM TXT keys (Node reads both off Odac.server('DNS')).
type DNSService interface {
	IPSource
	Record(args ...map[string]any)
}

// HubService is the Hub surface Mail needs: account changes are pushed to
// the cloud whoever made them (Hub command, CLI or API).
type HubService interface {
	Trigger(event string)
}

// Mail is the Go port of server/src/Mail.js: supervise bin/odac-mail, push
// domain/TLS/IP config per contracts/mail-control.md, and run the
// orchestrator-side command logic (account CRUD pass-through, send()
// message assembly, DKIM generation on the check tick — mailcmd.go).
//
// Mail has no /ready endpoint and no waitForReady — it takes no part in the
// SO_REUSEPORT overlap handover; System.stop() always stops it.
type Mail struct {
	cfg  *config.Store
	log  *logx.Logger
	proc process
	dns  DNSService // the DNS service; nil-safe
	hub  HubService // filled by SetHub; nil-safe

	retryDelay time.Duration

	syncMu sync.Mutex

	mu       sync.Mutex
	active   bool
	checking bool // Node's #checking re-entrance guard for the DKIM scan
}

// NewMail wires the service; dns is normally the *DNS service.
func NewMail(cfg *config.Store, binDir string, dns DNSService) *Mail {
	m := &Mail{
		cfg:        cfg,
		log:        logx.New("Mail"),
		dns:        dns,
		retryDelay: time.Second,
	}
	m.proc = supervise.New(supervise.Options{
		Name:         "mail",
		Binary:       "odac-mail",
		SocketEnv:    "ODAC_MAIL_SOCKET_PATH",
		Display:      "Mail",
		BinDir:       binDir,
		RunDir:       rundir.Control(cfg.BaseDir()),
		LegacyRunDir: rundir.App(cfg.BaseDir()),
		Log:          m.log,
		OnSync:       m.onProcessUp,
		OnExit:       func(pid int, st *os.ProcessState) { report.Exited(report.Mail, pid, st) },
	})
	return m
}

// SetHub fills the Hub seam after construction: the Hub client's command
// table calls Mail, so the two are wired in two steps. Must be called
// before System.Init starts the tick (no lock: single-threaded startup).
func (m *Mail) SetHub(hub HubService) { m.hub = hub }

func (m *Mail) hubTrigger(event string) {
	if m.hub != nil {
		m.hub.Trigger(event)
	}
}

// onProcessUp runs SyncDelay after every spawn/adopt. The account list is
// pushed here too because the binary starts a second after the Hub does:
// the Hub's own connect-time mail.list can land before this socket exists,
// and the next scheduled one is an hour out.
func (m *Mail) onProcessUp() {
	m.SyncConfig()
	m.hubTrigger("mail.list")
}

// Start ports start(): spawn/adopt the binary.
func (m *Mail) Start() {
	m.mu.Lock()
	if m.active {
		m.mu.Unlock()
		return
	}
	m.active = true
	m.mu.Unlock()
	m.proc.Ensure()
}

// Stop ports stop(): SIGTERM the binary, unlink its socket, cancel timers.
func (m *Mail) Stop() {
	m.mu.Lock()
	m.active = false
	m.mu.Unlock()
	m.proc.Stop()
}

// Check runs on the 1s tick, porting Mail.check(): respawn the binary if it
// is gone, then generate DKIM keys for MX-enabled domains that lack them.
// The checking flag is Node's #checking guard — overlapping ticks skip the
// whole check while a DKIM pass is in flight. The respawn stays synchronous
// (Node's spawnMail runs before the first await); the DKIM scan runs in a
// goroutine, like the un-awaited async check() Node's tick fires.
func (m *Mail) Check() {
	m.mu.Lock()
	if m.checking || !m.active {
		m.mu.Unlock()
		return
	}
	m.checking = true
	m.mu.Unlock()

	m.proc.Ensure()

	go func() {
		defer func() {
			m.mu.Lock()
			m.checking = false
			m.mu.Unlock()
		}()
		m.dkimCheck()
	}()
}

// ClearSSLCache ports clearSSLCache(): tell the mail binary to drop its
// cached TLS context for domain ("" = all) via POST /ssl/clear (contract
// 0.5). Invoked by the SSL module after cert renewal and by Domain deletes;
// a missing/silent binary is fine — the cache dies with the process.
func (m *Mail) ClearSSLCache(domain string) {
	if !m.proc.Running() {
		return
	}
	sock := m.proc.SocketPath()
	if _, err := os.Stat(sock); err != nil {
		return
	}
	if err := postJSON(sock, "/ssl/clear", map[string]any{"domain": domain}); err != nil {
		m.log.Error("Failed to clear SSL cache: %s", err.Error())
	}
}

// SyncConfig pushes domains/TLS/IP data (Mail.js syncConfig).
func (m *Mail) SyncConfig() {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	m.syncConfig(0)
}

func (m *Mail) syncConfig(retry int) {
	m.log.Log("Mail: syncConfig called (Retry: %d)", retry)
	if !m.proc.Running() {
		return
	}
	sock := m.proc.SocketPath()
	if _, err := os.Stat(sock); err != nil {
		return
	}

	// Payload assembly and marshal run under the config value lock (the
	// domain/zone/ssl maps are live and 3.3's handlers mutate them); the
	// send happens outside it.
	var body []byte
	var marshalErr error
	domainCount := 0
	m.cfg.View(func() {
		dnsZones := m.cfg.Map("dns")
		mailDomains := map[string]any{}
		for name, rec := range m.cfg.Map("domains") {
			record, _ := rec.(map[string]any) // nil map reads as absent keys below
			mailDomains[name] = map[string]any{
				"cert":       orMap(record["cert"]),
				"mxEnabled":  zoneHasMX(dnsZones[name]), // exact-name zone only
				"subdomains": orList(record["subdomain"]),
			}
		}

		var v4, v6 []IPEntry
		primary := "127.0.0.1"
		if m.dns != nil {
			var p string
			v4, v6, p = m.dns.IPInfo()
			if p != "" {
				primary = p
			}
		}

		hostname, _ := os.Hostname()
		payload := map[string]any{
			"accounts": []any{}, // reserved; accounts live in the Go binary's SQLite
			"domains":  mailDomains,
			"hostname": hostname,
			"ips":      map[string]any{"ipv4": entries(v4), "ipv6": entries(v6), "primary": primary},
			"ssl":      orMap(m.cfg.Get("ssl")),
		}
		domainCount = len(mailDomains)
		body, marshalErr = json.Marshal(payload)
	})
	if marshalErr != nil {
		m.log.Error(fmt.Sprintf("Failed to sync Mail config to Go binary: %s", marshalErr))
		return
	}

	m.log.Log("Mail: Syncing %d domains to Go binary", domainCount)

	if err := postRaw(sock, "/config", body); err != nil {
		if retry < syncRetries && retryable(err) {
			m.log.Log(fmt.Sprintf("Mail config sync failed (%s). Retrying in 1s...", errCode(err)))
			time.Sleep(m.retryDelay)
			m.syncConfig(retry + 1)
			return
		}
		m.log.Error(fmt.Sprintf("Failed to sync Mail config to Go binary: %s", err))
	}
}

// zoneHasMX ports zone?.records?.some(r => r.type === 'MX').
func zoneHasMX(zone any) bool {
	zm, _ := zone.(map[string]any)
	records, _ := zm["records"].([]any)
	for _, r := range records {
		rm, _ := r.(map[string]any)
		if rm != nil && rm["type"] == "MX" {
			return true
		}
	}
	return false
}
