// Package appmgr is the app list state machine and 1s check tick:
// run/stop/restart/redeploy/delete, env manual/linked resolution, the
// port/volume/device/network/privilege handlers, recipe/template/git
// creation, Blue-Green deploys and runtime port auto-discovery.
//
// State model: the working set `apps` holds live maps shared with the config
// store between saves. SaveApps rebuilds ephemeral-stripped copies into cfg,
// so the working set keeps in-memory fields (status, pid, ip, started ...)
// until the next Check() reload drops them. Every access to the working set
// runs under cfg.View/Mutate, the same lock domain the dataplane payload
// builders use.
//
//   - The auto-discovery adoption (pollForPort) re-fetches the app from the
//     current working set at write time instead of mutating a pointer
//     captured before the poll loop, whose array may have been rebuilt by an
//     intervening SaveApps and would silently lose the adoption.
//   - Container log streams are explicitly stopped when their runtime log
//     control ends.
//   - Poll/retry cadences are fields so tests can shrink them.
package appmgr

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"odac/internal/api"
	"odac/internal/applog"
	"odac/internal/config"
	"odac/internal/diskspace"
	"odac/internal/docker"
	"odac/internal/lang"
	"odac/internal/logx"
	"odac/internal/ports"
)

var __ = lang.T

// sensitiveKeyPattern mirrors SENSITIVE_KEY_PATTERN (dev cd7f08b: `pass`
// dropped — DB_PASS-style keys render unmasked).
var sensitiveKeys = []string{"cert", "key", "salt", "secret", "token"}

// Docker is the slice of *docker.Client that App/Create/Deploy call.
// Narrowed to an interface so tests run against a fake (no daemon).
var _ Docker = (*docker.Client)(nil)

type Docker interface {
	Available() bool
	RunApp(name string, options docker.RunOptions, buildLog docker.BuildLog, isCancelled func() bool) (bool, error)
	Stop(name string)
	Remove(name string)
	RemoveImage(imageName string)
	PruneDanglingImages()
	PruneBuildCache(lowDisk bool)
	Rename(oldName, newName string) error
	StreamLogs(name string, since time.Time, stdout, stderr io.Writer) (stop func(), err error)
	IsRunning(name string) bool
	RunningNames() (map[string]bool, error)
	List() []docker.ContainerInfo
	GetIP(nameOrID string) (string, error)
	GetStatus(name string) docker.Status
	GetListeningPorts(name string) []int
	GetImageExposedPorts(imageName string) []int
	SetNetworks(name string, networks []string) docker.SetNetworksResult
	EnsureNetworks(names []string) error
	EnsureImage(imageName string, logw io.Writer) error
	InstallImage(ref string, opts docker.InstallOptions) (docker.InstalledImage, error)
	SeedVolumes(app, ref string, mounts []docker.Mount) error
	PullImage(ctx context.Context, ref string, force bool) error
	ImageMeta(ref string) (docker.ImageMeta, error)
	TagImage(source, target string) error
	ImageTags(pattern string) ([]docker.ImageTag, error)
	UntagImage(ref string) error
	DataRootSpace() (free, total uint64, ok bool)
	InspectState(name string) (docker.ContainerState, error)
	StatPathIsDir(name, containerPath string) (isDir bool, ok bool)
	CloneRepo(url, branch, targetDir, token string, buildLog docker.BuildLog) (string, error)
	FetchRepo(url, branch, targetDir, token, commitSha string, buildLog docker.BuildLog) (string, error)
	Build(sourceDir, imageName, appName, runtimeVersion string, buildLog docker.BuildLog) (docker.Runtime, error)
	ImageDigest(imageID, ref string) string
	ImageVersionMeta(imageID string) (docker.ImageVersionMeta, bool)
	RetainImageInfo(inUse map[string]bool)
	ObservedRuntime(sourceDir, imageID string) (docker.Runtime, error)
	CheckoutHead(targetDir string) (string, error)
	RegisterBuildLogger(appName string, logger *applog.Logger)
	UnregisterBuildLogger(appName string)
	ResolveHostPath(localPath string) string
	ProxySocketDirs() (map[string]bool, error)
	WatchContainers(ctx context.Context, fn func(docker.ContainerEvent))
}

// TokenIssuer is the Api surface App needs: app tokens for ODAC_API_KEY, the
// run dir holding api.sock (mounted read-only into api-enabled apps), and
// the registered action set SetAPI validates a grant against.
type TokenIssuer interface {
	GenerateAppToken(appName string, permissions any) string
	HostSocketDir() string
	HasAction(action string) bool
}

// ProxyController is the Proxy surface App needs after (re)starts.
type ProxyController interface {
	SyncConfig()
	PurgeCacheForApp(appID any)
}

// Hub is the Hub surface App needs: change notifications and recipe fetch.
// Task 3.6 provides the real client; a nil Hub drops triggers and fails
// recipe fetches.
type Hub interface {
	Trigger(event string)
	GetApp(appType string) (map[string]any, error)
}

// GPUHost answers what this host can do with GPUs: CanPassthrough gates a
// request (can the engine hand this runtime to a container), GPURuntime
// names the card that is present so a request need not spell out a vendor
// ODAC already detected. *sysinfo.Info provides both; a nil GPUHost skips
// the pre-flight and lets Docker be the judge at start time.
type GPUHost interface {
	CanPassthrough(runtime string) bool
	GPURuntime() string
}

// DomainDeleter cascades app deletion into the domain table (task 3.5).
// HasClientAuthPolicy lets Delete refuse an app caller a cascade that would
// drop a client certificate policy.
type DomainDeleter interface {
	DeleteByApp(appName string) error
	HasClientAuthPolicy(appName string) bool
}

// DeployWatcher hears when an operation takes an app (a deploy, restart,
// redeploy or a start by the check pulse) and when it lets go, since that
// is when a new container, and a migration with it, can start. The backup
// manager cancels a dump that would hold up that migration and runs it
// again afterwards. Both calls must return at once: the check tick makes
// them.
type DeployWatcher interface {
	DeployStarted(app string)
	DeployEnded(app string)
}

// Deps carries the Manager's collaborators. Hub, Domains, Api and Proxy may
// be nil until their tasks land; every use is nil-tolerant like the Node
// registry, which never resolves a missing module.
type Deps struct {
	Docker  Docker
	Api     TokenIssuer
	Proxy   ProxyController
	Hub     Hub
	Domains DomainDeleter
	GPUHost GPUHost
	// Sources downloads uploaded archives; nil refuses app.source.fetch.
	Sources SourceFetcher
}

// Manager is the App.js singleton.
type Manager struct {
	cfg      *config.Store
	logsRoot string
	log      *logx.Logger
	clog     *logx.Logger // App.Create's own log module prefix
	dlog     *logx.Logger // App.Deploy's own log module prefix
	deps     Deps

	// Working set — Node's #apps. Reads require cfg.View, writes cfg.Mutate.
	apps []map[string]any

	// bg tracks fire-and-forget goroutines (check dispatches, port pollers,
	// HTTP scans) so tests — and a future graceful stop — can drain them.
	bg sync.WaitGroup

	// socketSweep runs the first proxy socket sweep once Docker answers, since
	// it is not reachable yet when Init runs.
	socketSweep sync.Once

	// push coalesces autonomous state changes into app.list pushes, and
	// watch is the service that feeds it Docker's container events
	// (statewatch.go).
	push  *statePush
	watch *StateWatch

	// mu guards the bookkeeping maps below (Node relied on the event loop).
	mu         sync.Mutex
	processing map[float64]bool          // app ids mid-operation
	creating   map[string]bool           // app names mid-create
	netFollow  map[float64]bool          // app ids with a network reconcile queued
	logStreams map[string]*runtimeStream // app name -> live runtime log
	loggers    map[string]*applog.Logger // app name -> logger instance
	probeDown  bool                      // last pulse could not list containers
	deploys    DeployWatcher             // set once by SetDeployWatcher
	snapshots  Snapshotter               // set once by SetSnapshotter
	held       map[float64]string        // app id -> name reported to deploys
	restoring  map[float64]bool          // app ids a restore holds
	opSeq      uint64                    // processing locks released so far
	opEnded    map[float64]uint64        // app id -> opSeq at its last release
	// imageRetries paces the pulse for apps whose image cannot be had.
	imageRetries map[float64]imageRetry

	// Uploaded sources (upload_source.go).
	uploadsHeld  map[string]bool // entries of the uploads directory in use
	fetches      int             // downloads running
	sourcesSwept time.Time       // last SweepSources started by the pulse

	// diskMu is apart from mu because measuring a disk can stall.
	diskMu     sync.Mutex
	fetchBytes uint64 // disk space running downloads may still take
	diskFree   func(path string) (free, total uint64, ok bool)

	// Runtime backfill: apps tried this process, failures included, and the
	// queue its single worker drains.
	runtimeTried    map[float64]bool
	backfillQueue   []backfillJob
	backfillRunning bool

	// Test hooks: cadences default to Node's literals; sleep defaults to
	// time.Sleep. deploySwitchDelay is Deploy.js's NODE_ENV!=='test' 5s.
	// httpProbe answers whether ip:port speaks HTTP (jest mocked the http
	// module the same way).
	httpProbe func(ip string, port int, timeout time.Duration, method string) bool
	// portOpen answers whether ip:port accepts a TCP connection.
	portOpen          func(ip string, port int, timeout time.Duration) bool
	sleep             func(time.Duration)
	pollInterval      time.Duration // #pollForPort retry (1s)
	scanPortInterval  time.Duration // #scanAndSaveHttpStatus port wait (500ms)
	scanProbeInterval time.Duration // #scanAndSaveHttpStatus probe retry (1s)
	probeTimeout      time.Duration // #detectHttpPort per-port timeout (2.5s)
	healthTimeout     time.Duration // Deploy http health per-request (2s)
	readyInterval     time.Duration // Deploy readiness retry (1s)
	renameInterval    time.Duration // Deploy rename retry (2s)
	restartDelay      time.Duration // standard restart settle (1s)
	deploySwitchDelay time.Duration // Blue-Green pre-stop drain (5s)

	// app.image.set budgets (image_set.go), fields so tests do not sleep.
	imageSetBudget     time.Duration // the switch: snapshot, start, health gate, rollback (12m)
	imagePullTimeout   time.Duration // the pull, while the old container serves (6h)
	imageStableFor     time.Duration // continuous running the gate needs (30s)
	imageHealthTimeout time.Duration // HEALTHCHECK must report healthy within (120s)
	imageGateInterval  time.Duration // gate probe cadence (1s)
}

// spawn runs fn on a tracked goroutine (Node's un-awaited promises).
func (m *Manager) spawn(fn func()) {
	m.bg.Add(1)
	go func() {
		defer m.bg.Done()
		fn()
	}()
}

// runtimeStream pairs a runtime log control with its docker stream stopper.
type runtimeStream struct {
	ctrl       *applog.RuntimeControl
	stopStream func()
}

func (r *runtimeStream) end() {
	if r.stopStream != nil {
		r.stopStream()
	}
	if r.ctrl != nil {
		r.ctrl.End()
	}
}

// New builds the Manager. logsRoot is <baseDir>/logs (applog's root).
func New(cfg *config.Store, logsRoot string, deps Deps) *Manager {
	m := &Manager{
		cfg:      cfg,
		logsRoot: logsRoot,
		log:      logx.New("App"),
		clog:     logx.New("App.Create"),
		dlog:     logx.New("App.Deploy"),
		deps:     deps,

		processing:   map[float64]bool{},
		creating:     map[string]bool{},
		imageRetries: map[float64]imageRetry{},
		netFollow:    map[float64]bool{},
		logStreams:   map[string]*runtimeStream{},
		loggers:      map[string]*applog.Logger{},

		uploadsHeld: map[string]bool{},
		diskFree:    diskspace.Of,

		runtimeTried: map[float64]bool{},

		httpProbe:         realHTTPProbe,
		portOpen:          realPortOpen,
		sleep:             time.Sleep,
		pollInterval:      time.Second,
		scanPortInterval:  500 * time.Millisecond,
		scanProbeInterval: time.Second,
		probeTimeout:      2500 * time.Millisecond,
		healthTimeout:     2 * time.Second,
		readyInterval:     time.Second,
		renameInterval:    2 * time.Second,
		restartDelay:      time.Second,
		deploySwitchDelay: 5 * time.Second,

		imageSetBudget:     12 * time.Minute,
		imagePullTimeout:   6 * time.Hour,
		imageStableFor:     30 * time.Second,
		imageHealthTimeout: 120 * time.Second,
		imageGateInterval:  time.Second,
	}
	m.push = &statePush{window: statePushWindow, after: realAfter, fire: func() { m.hubTrigger("app.list") }}
	m.watch = &StateWatch{m: m}
	return m
}

// Init ports App.init: default+create the apps directory, load the app list,
// sweep orphaned green log dirs.
func (m *Manager) Init() {
	m.log.Log("Initializing apps...")

	m.cfg.Mutate(func() {
		appCfg, _ := m.cfg.Get("app").(map[string]any)
		if appCfg == nil {
			appCfg = map[string]any{}
			m.cfg.Set("app", appCfg)
		}
		if pathVal, _ := appCfg["path"].(string); pathVal == "" {
			switch {
			case os.Getenv("ODAC_APPS_PATH") != "":
				appCfg["path"] = os.Getenv("ODAC_APPS_PATH")
			case runtime.GOOS == "windows" || runtime.GOOS == "darwin":
				home, _ := os.UserHomeDir()
				appCfg["path"] = home + "/Odac/apps/"
			default:
				// Linux (prod & dev): relative path inside the container.
				appCfg["path"] = "/app/.odac/apps/"
			}
			m.cfg.Touch("app")
		}
	})

	if err := os.MkdirAll(m.appsPath(), 0o755); err != nil {
		m.log.Error("Failed to create apps directory: " + err.Error())
	}

	m.cfg.Mutate(func() {
		m.apps = m.loadAppsFromConfig()
	})

	// Best-effort sweep — green log dirs are short-lived by design, so any
	// surviving at startup is an orphan from a past Blue-Green deploy.
	m.spawn(func() {
		if err := m.CleanupStaleGreenLogs(); err != nil {
			m.log.Error("Stale green log sweep failed: " + err.Error())
		}
	})
}

// Check ports App.check — the 1s watchdog pulse: reload the working set from
// config and (re)start active apps that are not running.
//
// Liveness comes from one bounded container list per pulse rather than an
// inspect per app (Node's #isAppRunning): the pulse rides the system tick
// that also drives the data-plane supervisors, so its cost must not grow
// with the app count or wait on a stalled daemon. When the list fails the
// state is unknown, and the pulse does nothing rather than read every app
// as stopped and recreate it.
func (m *Manager) Check() {
	type pulse struct {
		id     float64
		name   string
		status string
		typ    string
		pid    int
		// backfill marks a git app whose record has no runtime yet.
		backfill bool
	}
	var pulses []pulse
	var interrupted []float64

	// The first pulse sweeps too, which is the sweep at startup.
	m.sweepSourcesDue(time.Now())

	if m.deps.Docker.Available() {
		m.socketSweep.Do(func() { m.spawn(m.SweepProxySockets) })
	}

	m.cfg.Mutate(func() {
		m.apps = m.loadAppsFromConfig()
		for _, app := range m.apps {
			id, _ := app["id"].(float64)
			if app[imageChangeKey] != nil {
				interrupted = append(interrupted, id)
			}
			if app["active"] != true {
				continue
			}
			name, _ := app["name"].(string)
			status, _ := app["status"].(string)
			typ, _ := app["type"].(string)
			pid, _ := app["pid"].(float64)
			pulses = append(pulses, pulse{id: id, name: name, status: status, typ: typ, pid: int(pid), backfill: needsRuntimeBackfill(app)})
		}
	})

	// A marker on an app no operation holds is an image change a restart
	// cut short. Claiming the processing lock here keeps the loop below from
	// starting the app before the recovery has decided what it runs.
	if m.deps.Docker.Available() {
		for _, id := range interrupted {
			if m.tryLockProcessing(id) {
				m.spawn(func() {
					defer m.unlockProcessing(id)
					m.recoverImageChange(id)
					m.requestStatePush()
				})
			}
		}
	}

	if len(pulses) == 0 {
		return
	}

	var running map[string]bool
	// A list is only as new as its start: an app whose operation ends
	// while it is taken may be running and missing from it.
	m.mu.Lock()
	listed := m.opSeq
	m.mu.Unlock()
	useDocker := m.deps.Docker.Available()
	needDocker := useDocker
	for _, p := range pulses {
		needDocker = needDocker || p.typ == "container"
	}
	if needDocker {
		var err error
		running, err = m.deps.Docker.RunningNames()
		m.mu.Lock()
		wasDown := m.probeDown
		m.probeDown = err != nil
		m.mu.Unlock()
		if err != nil {
			if !wasDown {
				m.log.Error("[Watchdog] Cannot list containers, skipping app checks until Docker answers: %s", err.Error())
			}
			return
		}
		if wasDown {
			m.log.Log("[Watchdog] Docker answers again, app checks resumed")
		}
	}

	for _, p := range pulses {
		m.mu.Lock()
		// status is not persisted, so a create's app reads as one to start
		// until its own run takes the lock: the create owns it till then.
		busy := m.processing[p.id] || m.creating[p.name]
		hasStream := m.logStreams[p.name] != nil
		tried := m.runtimeTried[p.id]
		waiting := time.Now().Before(m.imageRetries[p.id].at)
		m.mu.Unlock()
		if busy {
			continue
		}

		// Same decision as isAppRunning, from the pulse's snapshot.
		var isRunning bool
		switch {
		case p.typ == "container" || useDocker:
			isRunning = running[p.name]
		case p.pid > 0:
			isRunning = pidAlive(p.pid)
		}

		if p.backfill && isRunning && useDocker && !tried {
			m.queueRuntimeBackfill(p.id)
		}

		// Re-attach logger for running apps (if missing). Fire-and-forget
		// like Node's un-awaited #attachLogger(app).catch(...).
		if isRunning && !hasStream {
			name := p.name
			m.spawn(func() {
				if err := m.attachLogger(name); err != nil {
					m.log.Error("[Watchdog] Failed to reattach logger for %s: %s", name, err.Error())
				}
			})
		}

		// Node dispatches #run without awaiting it — the tick must not block
		// behind a slow container start. The processing lock is claimed
		// synchronously (Node's pre-await section of #run) so back-to-back
		// pulses cannot double-start the app.
		shouldRun := false
		if waiting {
			// Its image just failed to come down, see stopRetrying.
		} else if !isRunning && p.status == "running" {
			m.log.Log("App %s is not running. Restarting...", p.name)
			shouldRun = true
		} else if !isRunning && p.status != "stopped" && p.status != "errored" && p.status != "starting" && p.status != "installing" {
			shouldRun = true
		}
		if shouldRun && m.claimProcessing(p.id, listed) {
			id := p.id
			// Both edges: a slow pull shows the app as starting within the
			// window, and the outcome (running or errored) follows.
			m.spawn(func() {
				defer m.unlockProcessing(id)
				m.requestStatePush()
				_ = m.runHeld(id, nil)
				m.requestStatePush()
			})
		}
	}
}

// ---- working-set primitives (Node's private App data management) ----

// appsPath returns config.app.path.
func (m *Manager) appsPath() string {
	var p string
	m.cfg.View(func() {
		if appCfg, _ := m.cfg.Get("app").(map[string]any); appCfg != nil {
			p, _ = appCfg["path"].(string)
		}
	})
	return p
}

// loadAppsFromConfig ports #loadAppsFromConfig. Caller holds cfg.Mutate
// (Normalize rewrites legacy port entries in place).
func (m *Manager) loadAppsFromConfig() []map[string]any {
	raw, _ := m.cfg.Get("apps").([]any)
	apps := make([]map[string]any, 0, len(raw))
	for _, a := range raw {
		if app, _ := a.(map[string]any); app != nil {
			if pl, _ := app["ports"].([]any); pl != nil {
				ports.Normalize(pl)
			}
			apps = append(apps, app)
		}
	}
	return apps
}

// getLocked ports #get: find by id, name or file (strict, like ===). Caller
// holds cfg.View or cfg.Mutate. Node's lazy first load is NOT reproduced
// here — it would write the working set under a read lock; Init()/Check()
// load it under the write lock instead, and both always run before any
// handler (main wires Init before the api server starts).
func (m *Manager) getLocked(id any) map[string]any {
	for _, app := range m.apps {
		if app["id"] == id || app["name"] == id || app["file"] == id {
			return app
		}
	}
	return nil
}

// appDeleted reports whether the app was deleted mid-flight: Delete flags
// the live object with _deleted before its cleanup. Node's checkpoints read
// the flag off the app object captured at flow start — but #saveApps
// rebuilds objects, so a captured reference can silently miss the flag
// (same class as the 3.4e adoption race, not replicated); re-fetching by id
// at decision time sees the current object, and an app already gone from
// the working set counts as deleted (only Delete removes apps).
func (m *Manager) appDeleted(id any) bool {
	deleted := true
	m.cfg.View(func() {
		if app := m.getLocked(id); app != nil {
			deleted = app["_deleted"] == true
		}
	})
	return deleted
}

// setLocked ports #set: merge updates into the app and persist. Caller
// holds cfg.Mutate. A nil value deletes nothing — it is stored like Node's
// explicit null (saveApps strips the ephemeral ones anyway).
func (m *Manager) setLocked(id any, updates map[string]any) bool {
	app := m.getLocked(id)
	if app == nil {
		return false
	}
	for k, v := range updates {
		app[k] = v
	}
	m.saveAppsLocked()
	return true
}

// set is setLocked wrapped in its own Mutate (for callers holding no lock).
func (m *Manager) set(id any, updates map[string]any) bool {
	var ok bool
	m.cfg.Mutate(func() { ok = m.setLocked(id, updates) })
	return ok
}

// ephemeralFields are stripped by saveApps on every persist (contract
// config-schema.md). _deleted is Go-only in this list: Node leaves the flag
// on the object #saveApps copies, so a save racing the delete window could
// persist it and brick the app after a crash — stripping it keeps the flag
// strictly in-memory.
var ephemeralFields = []string{"_appIdentity", "_deleted", "status", "pid", "uptime", "build", "health", "ip", "started"}

// saveAppsLocked ports #saveApps: rebuild ephemeral-stripped copies into the
// config store. The working set keeps the live (unstripped) maps — Node
// parity: #apps holds them until the next check-tick reload. Caller holds
// cfg.Mutate.
func (m *Manager) saveAppsLocked() {
	clean := make([]any, len(m.apps))
	for i, app := range m.apps {
		copy := make(map[string]any, len(app))
		for k, v := range app {
			copy[k] = v
		}
		for _, k := range ephemeralFields {
			delete(copy, k)
		}
		clean[i] = copy
	}
	m.cfg.Set("apps", clean)
}

// addLocked ports #add (script apps from App.start). Caller holds cfg.Mutate.
func (m *Manager) addLocked(file, typ string) map[string]any {
	name := filepath.Base(file)
	if typ == "script" {
		for _, ext := range scriptExts {
			if filepath.Ext(name) == ext {
				name = name[:len(name)-len(ext)]
				break
			}
		}
	}
	name = m.generateUniqueNameLocked(name)

	app := map[string]any{
		"id":      m.getNextIDLocked(),
		"name":    name,
		"file":    file,
		"type":    typ,
		"active":  true,
		"created": float64(time.Now().UnixMilli()),
	}
	m.apps = append(m.apps, app)
	m.saveAppsLocked()
	return app
}

// getNextIDLocked ports #getNextId. Caller holds cfg.View/Mutate.
func (m *Manager) getNextIDLocked() float64 {
	max := float64(-1)
	for _, app := range m.apps {
		if id, ok := app["id"].(float64); ok && id > max {
			max = id
		}
	}
	return max + 1
}

// generateUniqueNameLocked ports #generateUniqueName. Caller holds
// cfg.View/Mutate.
func (m *Manager) generateUniqueNameLocked(baseName string) string {
	name := baseName
	for counter := 1; m.getLocked(name) != nil; counter++ {
		name = baseName + "-" + itoa(counter)
	}
	return name
}

// ---- shared service shims (nil-tolerant Odac.server(...) lookups) ----

// SetHub fills the Hub seam after construction: the Hub client depends on
// the Manager (its command table calls App methods), so the two are wired
// in two steps — Node's DI registry resolved the same cycle lazily. Must be
// called before System.Init starts the tick (no lock: single-threaded
// startup wiring).
func (m *Manager) SetHub(hub Hub) { m.deps.Hub = hub }

func (m *Manager) hubTrigger(event string) {
	if m.deps.Hub != nil {
		m.deps.Hub.Trigger(event)
	}
}

func (m *Manager) proxySync() {
	if m.deps.Proxy != nil {
		m.deps.Proxy.SyncConfig()
	}
}

func (m *Manager) proxyPurge(appID any) {
	if m.deps.Proxy != nil {
		m.deps.Proxy.PurgeCacheForApp(appID)
	}
}

func res(status bool, message any, data ...any) *api.Result {
	r := api.Res(status, message, data...)
	return &r
}
