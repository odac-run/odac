// odac-server is the Go orchestrator (Phase 3 of the Node→Go migration; the
// counterpart of node server/index.js). Until task 3.8 flips the cutover it
// is built and tested but never wired into bin/odac or the Docker image —
// the Node orchestrator keeps running production.
//
// Lifecycle notes (parity with Node, see contracts/lifecycle.md):
//   - SIGTERM/SIGINT close the Hub connection (bounded by hubStopTimeout)
//     and exit non-zero, so a stray signal still reads as a crash to the
//     watchdog and is restarted. Config loss is bounded by the 500ms
//     autosave; there is no exit-time save.
//   - No panic recovery: Node's uncaughtException handler logs and exits 1.
//     A Go panic prints its stack and exits 2 — same watchdog outcome.
//     Node's global ECONNRESET/EPIPE swallowing needs no equivalent: those
//     surface as ordinary error returns at their call sites in Go.
package main

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"odac/internal/analytics"
	"odac/internal/api"
	"odac/internal/appmgr"
	"odac/internal/backup"
	"odac/internal/backup/service"
	"odac/internal/config"
	"odac/internal/dataplane"
	"odac/internal/docker"
	"odac/internal/domains"
	"odac/internal/hub"
	"odac/internal/logx"
	"odac/internal/proxy/analytics/geoip"
	"odac/internal/report"
	reportservice "odac/internal/report/service"
	"odac/internal/serverid"
	"odac/internal/source"
	"odac/internal/sysinfo"
	"odac/internal/system"
	"odac/internal/system/swap"
	"odac/internal/updater"
)

func main() {
	log := logx.New("Server")
	if err := report.Capture(report.Server); err != nil {
		log.Warn("Crash reports are unavailable:", err.Error())
	}

	baseDir := config.DefaultBaseDir()
	// A restore of ODAC's own state staged on the last run is swapped in
	// before anything reads the config, certificates or databases.
	if sr, err := backup.ApplyServerRestore(baseDir); err != nil {
		log.Error("Applying the staged restore of ODAC's state failed, starting with the state as it is:", err.Error())
	} else if sr != nil {
		log.Log("Applied the restore of ODAC's state from run %s (%s); the state it replaced is in %s and every app is stopped until its data is restored", sr.Run, strings.Join(sr.Dirs, ", "), sr.Previous)
	}
	cfg, err := config.Open(baseDir)
	if err != nil {
		log.Error("Config initialization failed:", err.Error())
		os.Exit(1)
	}

	// Server-side autosave per contract 0.6; the stop function is unused —
	// autosave runs for the life of the process, exactly like Node's
	// unref'd 500ms interval.
	cfg.AutoSave(500*time.Millisecond, func(err error) {
		log.Error("Config autosave failed:", err.Error())
	})

	// Minted on the first start so the identity predates anything written
	// under it. A failure is not fatal: only backups depend on the id.
	serverID, err := serverid.Ensure(baseDir)
	if err != nil {
		log.Error("Server identity unavailable, backups are disabled:", err.Error())
	}

	// Started this early to read what a crash before Init leaves behind.
	reports := reportservice.New(cfg, config.EnvOff(os.Getenv("ODAC_REPORTS")), report.Options{
		BaseDir:   baseDir,
		OS:        sysinfo.HostPlatform(),
		OSVersion: osVersion(sysinfo.LinuxDistro()),
	})
	reports.Start()

	// Docker client (Container.js port). Availability is probed once here,
	// exactly like Node's constructor-time ping; a docker-less host keeps a
	// non-nil but unavailable client and every operation no-ops.
	containers, err := docker.Connect(docker.Options{
		HostRoot:       os.Getenv("ODAC_HOST_ROOT"),
		LogsRoot:       filepath.Join(baseDir, "logs"),
		AppLogMaxSize:  sizeEnv(log, "ODAC_APP_LOG_MAX_SIZE", docker.DefaultAppLogMaxSize),
		BuildCacheKeep: sizeEnv(log, "ODAC_BUILD_CACHE_MAX", docker.DefaultBuildCacheKeep),
	})
	if err != nil {
		// Client construction only fails on malformed DOCKER_HOST-style env;
		// treat it like an unreachable daemon (Node would too).
		log.Error("Docker client initialization failed:", err.Error())
	}

	binDir := moduleBinDir()
	dnsSvc := dataplane.NewDNS(cfg, binDir)
	var containerIPs dataplane.ContainerIPs
	if containers != nil {
		containerIPs = containers
	}
	proxySvc := dataplane.NewProxy(cfg, binDir, containerIPs)
	mailSvc := dataplane.NewMail(cfg, binDir, dnsSvc)

	// HTTP analytics: drains the proxy into a spool the Hub link empties, and
	// keeps the proxy's analytics config and GeoIP file. Collection stays off
	// until the Hub sends analytics.config.
	analyticsSvc := analytics.New(cfg, proxySvc, analytics.Options{
		BaseDir:  baseDir,
		Disabled: config.EnvOff(os.Getenv("ODAC_ANALYTICS")),
		Linked:   func() bool { return hubLinked(cfg) },
		Verify:   geoip.Verify,
	})
	proxySvc.SetAnalytics(analyticsSvc)

	apiSrv := api.NewServer(cfg)
	apiSrv.Addr = os.Getenv("ODAC_API_ADDR") // test/smoke override only, like the CLI's
	apiSrv.Init()                            // generates config.api.auth on first start

	// Domain + SSL managers (task 3.5). SSL rides the 1s check tick; Domain
	// fills appmgr's DomainDeleter seam for app-delete cascades.
	sslSvc := domains.NewSSL(cfg, dnsSvc, proxySvc, mailSvc)
	domainSvc := domains.NewDomain(cfg, dnsSvc, sslSvc, proxySvc, mailSvc)
	mtlsSvc := domains.NewMTLS(cfg, proxySvc)
	proxySvc.SetClientCerts(mtlsSvc)
	domainSvc.SetClientAuth(mtlsSvc)

	// System inventory. Built before appmgr because it also answers the GPU
	// pre-flight ("can this engine hand a card to a container"), which app
	// creation consults before pulling a single byte.
	sysInfo := sysinfo.New(
		func() bool { return containers != nil && containers.Available() },
		func() []string {
			if containers == nil {
				return nil
			}
			return containers.Runtimes()
		},
	)

	// App manager (task 3.4e). Skipped only when the Docker client could not
	// even be constructed (malformed DOCKER_HOST-style env) — an unreachable
	// daemon still yields a client, and appmgr no-ops like Node does.
	var appMgr *appmgr.Manager
	if containers != nil {
		appMgr = appmgr.New(cfg, filepath.Join(baseDir, "logs"), appmgr.Deps{
			Sources: sourceFetcher(log),
			Docker:  containers,
			Api:     apiSrv,
			Proxy:   proxySvc,
			Domains: domainSvc,
			GPUHost: sysInfo,
		})
		appMgr.Init() // Node: the DI registry runs App.init() on first resolve
	}

	// Backups (internal/backup). They need the app manager and the server
	// identity; the system starts them once an update's handover is
	// complete and stops them first.
	var backupMgr *backup.Manager
	var backupSvc *service.Service
	relay := &hubRelay{}
	if appMgr != nil && serverID != "" {
		backupMgr, backupSvc = newBackups(log, cfg, baseDir, serverID, containers, appMgr, relay)
	}

	// Updater (task 3.7): zero-downtime self-update. It owns its own SDK
	// client like Node's Updater constructs its own dockerode instance; a
	// docker-less host degrades to an always-failing client (update checks
	// answer like Node's would against a dead socket).
	updDocker, uerr := updater.ConnectDocker()
	if uerr != nil {
		log.Error("Updater docker client initialization failed:", uerr.Error())
	}
	upd := updater.New(baseDir, updater.Deps{
		Docker: updDocker,
		Proxy:  proxySvc,
		DNS:    dnsSvc,
	})

	// Hub client (task 3.6); app/container slots stay nil on docker-less
	// hosts. system.update delegates to the updater like System.update().
	hubURL := os.Getenv("ODAC_HUB_URL")
	if hubURL == "" {
		hubURL = hub.DefaultURL
	}
	hubDeps := hub.Deps{
		DNS:        dnsSvc,
		Domain:     domainSvc,
		MTLS:       mtlsSvc,
		Proxy:      proxySvc,
		Mail:       mailSvc,
		Analytics:  analyticsSvc,
		Report:     reports,
		SysInfo:    sysInfo.Get,
		SysStats:   sysInfo.Stats,
		DiskHealth: sysInfo.DiskHealth,
		SysUpdate: func() (any, error) {
			r, err := upd.Start()
			if err != nil {
				return nil, err
			}
			return r, nil
		},
	}
	if appMgr != nil {
		hubDeps.App = appMgr
	}
	if backupSvc != nil {
		hubDeps.Backup = backupSvc
	}
	if containers != nil {
		hubDeps.Container = hubContainers{containers}
		// Terminal sessions validate the target against the managed-app
		// list (Node went through App.list(); only the names are consulted).
		containers.SetAppNames(func() []string {
			var names []string
			cfg.View(func() {
				apps, _ := cfg.Get("apps").([]any)
				for _, item := range apps {
					if app, _ := item.(map[string]any); app != nil {
						if name, _ := app["name"].(string); name != "" {
							names = append(names, name)
						}
					}
				}
			})
			return names
		})
	}
	hubSvc := hub.New(cfg, hubURL, hubDeps)
	relay.set(hubSvc)
	if appMgr != nil {
		appMgr.SetHub(appHub{Hub: hubSvc, backups: backupSvc != nil}) // closes the 3.4e seam (triggers + recipe fetch)
	}
	mailSvc.SetHub(hubSvc)
	// A GPU that becomes schedulable mid-flight (driver loaded, toolkit
	// installed, daemon restarted) must not wait for the hourly system.info.
	sysInfo.SetGPUChangeHook(func() { hubSvc.Trigger("system.info") })

	svc := system.Services{
		Proxy: proxySvc,
		DNS:   dnsSvc,
		Mail:  mailSvc,
		Api:   apiSrv,
		SSL:   sslSvc,
		Hub:   hubSvc,
		Swap:  swap.New(cfg),
	}
	if appMgr != nil {
		svc.App = appMgr
		svc.AppWatch = appMgr.StateWatch()
	}
	if backupMgr != nil {
		svc.Backup = backupMgr
		// ODAC's own state is snapshotted before every update.
		upd.SetSnapshotter(backupMgr)
	}
	sys := system.New(cfg, svc, upd)
	upd.SetSystem(sys) // closes the System↔Updater cycle (rollback re-Init)

	registerActions(apiSrv, sys, upd, dnsSvc, mailSvc, appMgr, domainSvc, mtlsSvc, sslSvc, hubSvc, reports)
	if backupSvc != nil {
		registerBackupActions(apiSrv, backupSvc, hubSvc)
	}

	// Before Init: in update mode Init blocks until the handover completes, and
	// the new proxy is serving (and buffering) long before that. It runs for the
	// life of the process; the proxy outlives a restart and the next server
	// drains it, while a proxy that stops is drained by its own Stop.
	analyticsSvc.Start()

	if err := sys.Init(); err != nil {
		log.Error("System initialization failed:", err.Error())
		os.Exit(1)
	}
	log.Log("Odac server started")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, os.Interrupt)
	os.Exit(awaitShutdown(log, sig, hubStopTimeout, hubSvc.Stop, analyticsSvc.Stop, reports.Stop))
}

// osVersion is the host distribution as an error report names it, "ubuntu 24.04", or ""
// where there is none.
func osVersion(distro map[string]any) string {
	id, _ := distro["id"].(string)
	version, _ := distro["version"].(string)
	return strings.ToLower(strings.TrimSpace(id + " " + version))
}

// sourceFetcher downloads uploads from the configured edge. A malformed
// address disables uploads instead of falling back to the production edge,
// which would only answer that it knows no such upload.
func sourceFetcher(log *logx.Logger) appmgr.SourceFetcher {
	base, err := source.ParseEdgeURL(os.Getenv(source.EdgeURLEnv))
	if err != nil {
		log.Error("Uploads are disabled, "+source.EdgeURLEnv+" is not usable:", err.Error())
		return nil
	}
	return source.NewFetcher(base)
}

// hubLinked reports whether the server holds Hub credentials, so analytics
// knows whether anyone will ever take what it collects.
func hubLinked(cfg *config.Store) bool {
	linked := false
	cfg.View(func() {
		token, _ := cfg.Map("hub")["token"].(string)
		linked = token != ""
	})
	return linked
}

// hubStopTimeout bounds the Hub's close handshake and the analytics loops'
// stop on shutdown; it must stay under the watchdog's stop grace.
const hubStopTimeout = 3 * time.Second

// awaitShutdown blocks until a signal arrives, then runs every stop at once
// within timeout. The Hub needs a close frame: without one the Cloud keeps
// the old session and refuses the restarted server with 1008 until that
// session times out. Analytics needs its drain loop to finish a drain it
// started, since the proxy forgot those rows when it answered. It returns
// the shell's exit code for the signal.
func awaitShutdown(log *logx.Logger, sig <-chan os.Signal, timeout time.Duration, stops ...func()) int {
	s := <-sig
	log.Log("Received %s, shutting down...", s.String())
	var wg sync.WaitGroup
	for _, stop := range stops {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stop()
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		log.Error("Shutdown did not finish in time, exiting anyway")
	}
	if n, ok := s.(syscall.Signal); ok {
		return 128 + int(n)
	}
	return 1
}

// hubContainers adapts *docker.Client to hub.ContainerService — Go cannot
// covary CreateTerminalSession's concrete *docker.Terminal return into the
// interface's hub.TerminalExec.
type hubContainers struct{ *docker.Client }

func (h hubContainers) CreateTerminalSession(appName string, opts docker.TerminalOptions) (hub.TerminalExec, error) {
	t, err := h.Client.CreateTerminalSession(appName, opts)
	if err != nil {
		return nil, err
	}
	return t, nil
}

// registerActions wires the full contract-0.1 action table (complete as of
// task 3.7 — every action in Node's Api.js #commands is registered).
func registerActions(apiSrv *api.Server, sys *system.System, upd *updater.Updater, dnsSvc *dataplane.DNS, mailSvc *dataplane.Mail, appMgr *appmgr.Manager, domainSvc *domains.Domain, mtlsSvc *domains.MTLS, sslSvc *domains.SSL, hubSvc *hub.Hub, reports *reportservice.Service) {
	res := func(r api.Result) (*api.Result, error) { return &r, nil }

	apiSrv.Register("auth", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(hubSvc.Auth(a.At(0)))
	})
	// Node: update → System.update() → Updater.start(). A returned error
	// renders as result(false, message), matching Node's thrown path.
	apiSrv.Register("update", func(_ api.Args, _ api.Progress) (*api.Result, error) {
		r, err := upd.Start()
		if err != nil {
			return nil, err
		}
		return &r, nil
	})

	if appMgr != nil {
		// argStr renders an argument the way Node's string coercions saw it,
		// with JS null/undefined staying empty (falsy) rather than "null".
		argStr := func(v any) string {
			if v == nil {
				return ""
			}
			if s, ok := v.(string); ok {
				return s
			}
			return fmt.Sprint(v)
		}

		apiSrv.Register("app.api", func(a api.Args, _ api.Progress) (*api.Result, error) {
			return appMgr.SetAPI(a.At(0), a.At(1)), nil
		})
		apiSrv.Register("app.create", func(a api.Args, _ api.Progress) (*api.Result, error) {
			return appMgr.Create(a.Caller(), a.At(0)), nil
		})
		apiSrv.Register("app.delete", func(a api.Args, _ api.Progress) (*api.Result, error) {
			purge := true // Node: delete(id, {purge = true} = {})
			if opts, ok := a.At(1).(map[string]any); ok {
				if v, present := opts["purge"]; present {
					purge = v == true
				}
			}
			return appMgr.Delete(a.Caller(), a.At(0), purge), nil
		})
		apiSrv.Register("app.device.add", func(a api.Args, _ api.Progress) (*api.Result, error) {
			return appMgr.DeviceAdd(a.At(0), argStr(a.At(1)), argStr(a.At(2))), nil
		})
		apiSrv.Register("app.device.delete", func(a api.Args, _ api.Progress) (*api.Result, error) {
			return appMgr.DeviceDelete(a.At(0), argStr(a.At(1))), nil
		})
		apiSrv.Register("app.gpu", func(a api.Args, _ api.Progress) (*api.Result, error) {
			return appMgr.SetGPU(a.At(0), a.At(1)), nil
		})
		apiSrv.Register("app.list", func(a api.Args, _ api.Progress) (*api.Result, error) {
			return appMgr.List(a.At(0) == true), nil
		})
		apiSrv.Register("app.network", func(a api.Args, _ api.Progress) (*api.Result, error) {
			return appMgr.SetNetworkMode(a.At(0), argStr(a.At(1))), nil
		})
		apiSrv.Register("app.isolate", func(a api.Args, _ api.Progress) (*api.Result, error) {
			return appMgr.SetIsolated(a.At(0), a.At(1) == true), nil
		})
		apiSrv.Register("app.privileged", func(a api.Args, _ api.Progress) (*api.Result, error) {
			return appMgr.SetPrivileged(a.At(0), argStr(a.At(1))), nil
		})
		apiSrv.Register("app.restart", func(a api.Args, _ api.Progress) (*api.Result, error) {
			return appMgr.Restart(a.At(0)), nil
		})
		apiSrv.Register("app.start", func(a api.Args, _ api.Progress) (*api.Result, error) {
			return appMgr.Start(a.At(0)), nil
		})
		apiSrv.Register("app.stop", func(a api.Args, _ api.Progress) (*api.Result, error) {
			return appMgr.Stop(a.At(0)), nil
		})
	}

	apiSrv.Register("dns.list", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(dnsSvc.List(a.At(0)))
	})
	apiSrv.Register("domain.add", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(domainSvc.Add(a.Caller(), a.At(0), a.At(1)))
	})
	apiSrv.Register("domain.delete", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(domainSvc.Delete(a.Caller(), a.At(0), a.At(1) == true))
	})
	apiSrv.Register("domain.list", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(domainSvc.List(a.At(0)))
	})
	apiSrv.Register("domain.errorpage.reset", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(domainSvc.ResetErrorPage(a.At(0)))
	})
	apiSrv.Register("domain.errorpage.set", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(domainSvc.SetErrorPage(a.At(0), a.At(1)))
	})
	apiSrv.Register("domain.errorpage.show", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(domainSvc.ShowErrorPage(a.At(0)))
	})
	apiSrv.Register("domain.mtls.set", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(mtlsSvc.Set(a.At(0), a.At(1), a.At(2)))
	})
	apiSrv.Register("domain.mtls.cert.issue", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(mtlsSvc.Issue(a.Caller(), a.At(0), a.At(1)))
	})
	apiSrv.Register("domain.mtls.cert.scope", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(mtlsSvc.Scope(a.At(0), a.At(1)))
	})
	apiSrv.Register("domain.mtls.cert.revoke", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(mtlsSvc.Revoke(a.Caller(), a.At(0)))
	})
	apiSrv.Register("domain.mtls.cert.import", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(mtlsSvc.Import(a.Caller(), a.At(0)))
	})
	apiSrv.Register("domain.mtls.cert.list", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(mtlsSvc.List(a.Caller(), a.At(0)))
	})
	// Local API only, never the hub: the request carries a CA's private key.
	apiSrv.Register("domain.mtls.ca.import", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(mtlsSvc.ImportCA(a.Caller(), a.At(0), a.At(1)))
	})
	// Local API only too: removing a CA destroys a key, the operator's decision.
	apiSrv.Register("domain.mtls.ca.remove", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(mtlsSvc.RemoveCA(a.Caller(), a.At(0), a.At(1)))
	})
	apiSrv.Register("report.config", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(reports.Configure(a.At(0)))
	})
	apiSrv.Register("report.list", func(api.Args, api.Progress) (*api.Result, error) {
		return res(reports.List())
	})
	apiSrv.Register("ssl.renew", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(sslSvc.Renew(a.At(0)))
	})
	apiSrv.Register("mail.create", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(mailSvc.Create(a.At(0), a.At(1), a.At(2)))
	})
	apiSrv.Register("mail.delete", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(mailSvc.Delete(a.At(0)))
	})
	apiSrv.Register("mail.list", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(mailSvc.List(a.At(0)))
	})
	apiSrv.Register("mail.password", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(mailSvc.Password(a.At(0), a.At(1), a.At(2)))
	})
	apiSrv.Register("mail.send", func(a api.Args, _ api.Progress) (*api.Result, error) {
		return res(mailSvc.Send(a.Caller(), a.At(0), a.Raw(0)))
	})
	// System.stop() returns nothing; the nil Result reproduces Node's
	// {"id":"..."}-only final response for server.stop.
	apiSrv.Register("server.stop", func(_ api.Args, _ api.Progress) (*api.Result, error) {
		sys.Stop(false)
		return nil, nil
	})
}

// moduleBinDir locates the data-plane binaries (odac-proxy/dns/mail). They
// ship next to this executable in bin/ (Node resolved the same directory as
// ../../bin relative to server/src). ODAC_BIN_DIR overrides for tests only.
func moduleBinDir() string {
	if dir := os.Getenv("ODAC_BIN_DIR"); dir != "" {
		return dir
	}
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
		exe = resolved
	}
	return filepath.Dir(exe)
}

// sizeEnv reads a size setting from the environment, falling back to def
// with an error line when the value cannot be read.
func sizeEnv(log *logx.Logger, name string, def int64) int64 {
	size, err := docker.SizeSetting(os.Getenv(name), def)
	if err != nil {
		log.Error("Ignoring %s: %s", name, err.Error())
		return def
	}
	return size
}
