package appmgr

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"odac/internal/api"
	"odac/internal/applog"
	"odac/internal/appstatus"
	"odac/internal/docker"
	"odac/internal/gpu"
	"odac/internal/netmode"
	"odac/internal/ports"
)

var (
	scpLikeURL  = regexp.MustCompile(`^[a-zA-Z0-9_.][a-zA-Z0-9_\-.]*@[a-zA-Z0-9._][a-zA-Z0-9.\-_]*:`)
	commitShaRE = regexp.MustCompile(`^[a-fA-F0-9]{6,40}$`)
	// greenSuffix matches the green container name suffix produced by
	// generateRuntimeID: `<appName>-green-<13+digit-ms>_<8-hex>`.
	greenSuffix = regexp.MustCompile(`-green-\d+_[a-f0-9]{8}$`)
	// scriptExts is SCRIPT_EXTENSIONS: extensions stripped from script-type app names.
	scriptExts = []string{".js", ".py", ".php", ".sh", ".rb"}
)

// Stop ports App.stop.
func (m *Manager) Stop(id any) *api.Result {
	var name, status string
	var idVal any
	pid := 0
	found := false
	m.cfg.View(func() {
		if app := m.getLocked(id); app != nil {
			found = true
			name, _ = app["name"].(string)
			status, _ = app["status"].(string)
			idVal = app["id"]
			if p, ok := app["pid"].(float64); ok {
				pid = int(p)
			}
		}
	})
	if !found {
		return res(false, __("App ID %s not found.", jsString(id)))
	}

	if status == "stopped" {
		return res(true, __("App %s is already stopped.", name))
	}

	if pid > 0 {
		if err := pidTerminate(pid); err != nil {
			return res(false, err.Error())
		}
	}

	if m.deps.Docker.Available() {
		m.deps.Docker.Stop(name)
	}

	m.set(idVal, map[string]any{"status": "stopped", "pid": nil, "active": false})

	// Cleanup log stream.
	m.mu.Lock()
	stream := m.logStreams[name]
	delete(m.logStreams, name)
	m.mu.Unlock()
	if stream != nil {
		stream.end()
	}

	return res(true, __("App %s stopped.", name))
}

// Start starts an existing, currently-stopped app by ID/name — the
// counterpart to Stop. Unlike Restart it never stops a live container: a
// running app is left untouched and reported as such.
func (m *Manager) Start(id any) *api.Result {
	var name string
	var idVal any
	found := false
	m.cfg.View(func() {
		if app := m.getLocked(id); app != nil {
			found = true
			name, _ = app["name"].(string)
			idVal = app["id"]
		}
	})
	if !found {
		return res(false, __("App ID %s not found.", jsString(id)))
	}

	if m.isAppRunning(idVal) {
		return res(true, __("App %s is already running.", name))
	}

	m.log.Log("Starting app %s", name)
	m.set(idVal, map[string]any{"active": true})

	if m.run(idVal, nil) == nil {
		m.hubTrigger("app.list")
		return res(true, __("App %s started successfully.", name))
	}
	return res(false, __("Failed to start app %s.", name))
}

// StopAll ports App.stopAll.
func (m *Manager) StopAll() {
	m.log.Log("Stopping all apps...")
	var ids []any
	m.cfg.View(func() {
		for _, app := range m.apps {
			ids = append(ids, app["id"])
		}
	})
	for _, id := range ids {
		m.Stop(id)
	}
}

// Delete ports App.delete: force-cleanup regardless of in-flight state.
// An app caller may not delete an app whose domains carry a client certificate
// policy, since the cascade removes them (see Domain.Delete). A snapshot of the
// app is taken first, which is how a deleted app comes back.
func (m *Manager) Delete(caller api.Caller, id any, purge bool) *api.Result {
	return m.deleteApp(caller, id, purge, true)
}

func (m *Manager) deleteApp(caller api.Caller, id any, purge, snapshot bool) *api.Result {
	var name string
	var idNum float64
	var activeContainerID, hold string
	found := false
	m.cfg.View(func() {
		if app := m.getLocked(id); app != nil {
			found = true
			name, _ = app["name"].(string)
			idNum, _ = app["id"].(float64)
			activeContainerID, _ = app["activeContainerId"].(string)
			if marker, _ := app[imageChangeKey].(map[string]any); marker != nil {
				hold, _ = marker["hold"].(string)
			}
		}
	})
	if !found {
		return res(false, __("App %s not found.", jsString(id)))
	}
	if !caller.Root && m.deps.Domains != nil && m.deps.Domains.HasClientAuthPolicy(name) {
		return res(false, __("App %s has a domain with a client certificate policy, so only the server operator can delete it.", name))
	}

	if snapshot {
		m.deleteSnapshot(name)
	}

	m.log.Log("Deleting app %s (force-cleanup any in-flight blue/green containers)", name)

	// Flag the live object first (app._deleted = true) so in-flight flows
	// abandon at their next appDeleted checkpoint. In-memory only, never
	// persisted — a crash mid-delete must not brick the app on disk (Node
	// could persist the flag if a #saveApps raced the window; not replicated).
	m.cfg.Mutate(func() {
		if app := m.getLocked(id); app != nil {
			app["_deleted"] = true
		}
	})

	// The user has double-confirmed in the UI — delete must succeed
	// regardless of restart/redeploy/create state. Releasing in-flight locks
	// lets concurrent flows abandon gracefully; their set() calls become
	// no-ops once the app leaves the working set below.
	m.mu.Lock()
	delete(m.processing, idNum)
	delete(m.creating, name)
	m.mu.Unlock()

	m.Stop(idNum)

	if m.deps.Docker.Available() {
		m.deps.Docker.Remove(name)
		// Container.js left the built image behind; repeated create/delete
		// then leaked one odac-app-<name> image per app until the disk filled.
		// Its kept builds go first: each tag would otherwise hold its image.
		m.removeBuildTags(name)
		m.deps.Docker.RemoveImage(buildRepo(name))
		// An interrupted image change would otherwise leave its hold tag,
		// and the previous image with it, behind for good.
		if hold != "" && hold == holdTag(idNum) {
			m.deps.Docker.RemoveImage(hold)
		}
	}

	// Sweep Blue-Green companions left behind by an in-flight ZDD deploy —
	// a green container can survive as a ghost under its temporary name (or
	// worse, get renamed to app.name after we already removed it).
	m.SweepGreenContainersFor(name, activeContainerID)
	m.SweepProxySockets()

	var unlinked []string
	m.cfg.Mutate(func() {
		filtered := m.apps[:0]
		for _, app := range m.apps {
			if app["name"] == name || app["id"] == idNum {
				continue
			}
			filtered = append(filtered, app)
		}
		m.apps = filtered
		// Cascading delete: drop env links pointing at the removed app.
		unlinked = m.sweepLinkedRefsLocked(name)
		m.saveAppsLocked()
	})
	if len(unlinked) > 0 {
		m.log.Log("Removed env link to %s from %s - restart required to apply", name, strings.Join(unlinked, ", "))
	}

	m.mu.Lock()
	stream := m.logStreams[name]
	delete(m.logStreams, name)
	logger := m.loggers[name]
	delete(m.loggers, name)
	m.mu.Unlock()
	if stream != nil {
		stream.end()
	}
	m.deps.Docker.UnregisterBuildLogger(name)

	if purge {
		if logger != nil {
			if err := logger.Destroy(); err != nil {
				m.log.Error("Failed to remove app logs for %s: %s", name, err.Error())
			}
		}
		appDir := filepath.Join(m.appsPath(), name)
		if err := os.RemoveAll(appDir); err != nil {
			m.log.Error("Failed to remove app directory for %s: %s", name, err.Error())
		}
	}

	// Cascading delete: remove associated domains.
	if m.deps.Domains != nil {
		if err := m.deps.Domains.DeleteByApp(name); err != nil {
			m.log.Error("Failed to delete domains for app %s: %s", name, err.Error())
		}
	}

	m.hubTrigger("app.list")

	return res(true, __("App %s deleted successfully.", name))
}

// hasDomainsFor ports the ZDD gate: any config.domains record whose appId is
// the app's name or id.
func (m *Manager) hasDomainsFor(name string, id float64) bool {
	has := false
	m.cfg.View(func() {
		domains, _ := m.cfg.Get("domains").(map[string]any)
		for _, rec := range domains {
			record, _ := rec.(map[string]any)
			if record == nil {
				continue
			}
			if record["appId"] == name || record["appId"] == id {
				has = true
				return
			}
		}
	})
	return has
}

// zddEligible is the single Blue-Green gate. Domains are the reason to pay
// for a green container; host networking is the reason it cannot work — two
// containers in the host namespace compete for the same port, so the green
// one dies on bind and every deploy would abort on the readiness probe.
// Host-mode apps therefore fall back to a stop/start recreate and accept the
// gap, which is the only correct answer while the port is a host-wide
// singleton. A published port is the same singleton: Docker cannot add a
// binding to a running container, so the green one cannot take it over later.
func (m *Manager) zddEligible(name string, id float64) bool {
	if !m.hasDomainsFor(name, id) {
		return false
	}
	if m.hostNetworked(id) {
		m.log.Log("ZDD skipped for %s: host networking makes the app's port a host-wide singleton, so a green container cannot bind it. Falling back to a recreate (brief downtime).", name)
		return false
	}
	publishes := false
	m.cfg.View(func() {
		if app := m.getLocked(id); app != nil {
			publishes = len(publishedPorts(app)) > 0
		}
	})
	if publishes {
		m.log.Log("ZDD skipped for %s: a published host port can only be bound by one container, so a green container cannot start next to the old one. Falling back to a recreate (brief downtime).", name)
		return false
	}
	return true
}

// Restart ports App.restart: Blue-Green for git apps with domains, standard
// stop/start otherwise.
func (m *Manager) Restart(id any) *api.Result {
	var name, typ string
	var idNum float64
	found := false
	m.cfg.View(func() {
		if app := m.getLocked(id); app != nil {
			found = true
			name, _ = app["name"].(string)
			typ, _ = app["type"].(string)
			idNum, _ = app["id"].(float64)
		}
	})
	if !found {
		return res(false, __("App %s not found.", jsString(id)))
	}

	m.log.Log("Restarting app %s", name)

	if typ == "git" && m.zddEligible(name, idNum) {
		m.log.Log("ZDD enabled for %s (Has Domains). Executing Blue-Green restart.", name)

		if !m.tryLockProcessing(idNum) {
			return res(false, __("App %s is already being processed.", name))
		}
		defer m.unlockProcessing(idNum)

		greenName := name + "-green-" + generateRuntimeID("")
		err := m.performBlueGreenDeploy(idNum, greenName, deployOptions{
			operation:   "Restart",
			setStarting: true,
			runGreenContainer: func() error {
				if typ == "git" {
					return m.runGitApp(idNum, greenName)
				}
				return m.runContainer(idNum, greenName, "", nil)
			},
		})
		if err != nil {
			m.log.Error("Failed to restart app %s with ZDD: %s", name, err.Error())
			m.set(idNum, map[string]any{"status": "errored", "updated": nowMs()})
			return res(false, __("Failed to restart app %s: %s", name, err.Error()))
		}

		m.hubTrigger("app.list")
		return res(true, __("App %s restarted successfully with zero-downtime.", name))
	}

	// Standard restart (no domains or script app).
	if !m.tryLockProcessing(idNum) {
		return res(false, __("App %s is already being processed.", name))
	}

	m.log.Log("Standard restart for %s (not ZDD-eligible). Stopping old container first.", name)

	m.Stop(idNum)

	// Give the container environment a moment to release resources.
	m.sleep(m.restartDelay)

	m.set(idNum, map[string]any{"active": true})

	// Release the lock before run() so it can acquire its own processing
	// lock; the guard above already rejected concurrent callers.
	m.unlockProcessing(idNum)

	if m.run(idNum, nil) == nil {
		m.hubTrigger("app.list")
		return res(true, __("App %s restarted successfully.", name))
	}
	return res(false, __("Failed to restart app %s.", name))
}

func (m *Manager) isProcessing(id float64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.processing[id]
}

func (m *Manager) tryLockProcessing(id float64) bool {
	return m.claimProcessing(id, math.MaxUint64)
}

// claimProcessing is tryLockProcessing for a decision made on what Docker
// reported once opSeq was listed: an operation on the app that ended
// since may have started what the report says is missing, so the app is
// left to a later decision.
func (m *Manager) claimProcessing(id float64, listed uint64) bool {
	m.mu.Lock()
	if m.processing[id] || m.opEnded[id] > listed {
		m.mu.Unlock()
		return false
	}
	m.processing[id] = true
	m.mu.Unlock()
	m.reportHeld(id)
	return true
}

// reserveProcessing takes the processing lock for a new id from inside
// cfg.Mutate, so the lock is held the moment the record becomes visible.
// It takes only m.mu, a leaf lock, and reports nothing; the caller calls
// reportHeld once the config lock is released, since that reads the config.
func (m *Manager) reserveProcessing(id float64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.processing[id] {
		return false
	}
	m.processing[id] = true
	return true
}

// reportHeld tells the deploy watcher that an operation now holds id.
// It must not run under the config lock.
func (m *Manager) reportHeld(id float64) {
	m.mu.Lock()
	w := m.deploys
	m.mu.Unlock()
	if w != nil {
		// Read outside m.mu: the config lock is never taken under it.
		name := m.nameOf(id)
		m.mu.Lock()
		if m.processing[id] && name != "" {
			if m.held == nil {
				m.held = map[float64]string{}
			}
			m.held[id] = name
		} else {
			name = ""
		}
		m.mu.Unlock()
		if name != "" {
			w.DeployStarted(name)
		}
	}
}

func (m *Manager) unlockProcessing(id float64) {
	m.mu.Lock()
	delete(m.processing, id)
	m.opSeq++
	if m.opEnded == nil {
		m.opEnded = map[float64]uint64{}
	}
	m.opEnded[id] = m.opSeq
	name := m.held[id]
	delete(m.held, id)
	w := m.deploys
	m.mu.Unlock()
	if w != nil && name != "" {
		w.DeployEnded(name)
	}
}

// SetDeployWatcher reports every later operation on an app to w.
func (m *Manager) SetDeployWatcher(w DeployWatcher) {
	m.mu.Lock()
	m.deploys = w
	m.mu.Unlock()
}

func (m *Manager) nameOf(id float64) string {
	var name string
	m.cfg.View(func() {
		if app := m.getLocked(id); app != nil {
			name, _ = app["name"].(string)
		}
	})
	return name
}

// inFlight reports whether an operation currently holds this app, by id
// (run/redeploy/update) or by name (create). It gates the transient statuses
// in List so a status left behind by a crash mid-create decays to "stopped" on
// the next list instead of pinning the app to "installing" forever.
func (m *Manager) inFlight(id float64, name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.processing[id] || m.creating[name]
}

// RedeployPayload carries app.redeploy's named arguments. Runtime is the
// payload's raw runtime member and HasRuntime whether it was sent at all,
// because an absent member and a null one mean different things
// (parseRuntimeOverride).
type RedeployPayload struct {
	Container  string
	URL        string
	Token      string
	Branch     string
	CommitSha  string
	Runtime    any
	HasRuntime bool
}

// Redeploy ports App.redeploy: fetch + rebuild + (Blue-Green) restart.
func (m *Manager) Redeploy(payload RedeployPayload) *api.Result {
	appName := payload.Container
	if appName == "" {
		return res(false, __("Missing container name"))
	}

	var name, appBranch, appURL, appImage, storedOverride string
	var idNum float64
	var typ string
	var hasGitMeta, storedOverrideOK bool
	var gitMeta map[string]any
	found := false
	m.cfg.View(func() {
		if app := m.getLocked(appName); app != nil {
			found = true
			name, _ = app["name"].(string)
			typ, _ = app["type"].(string)
			idNum, _ = app["id"].(float64)
			appBranch, _ = app["branch"].(string)
			appURL, _ = app["url"].(string)
			appImage, _ = app["image"].(string)
			storedOverride, storedOverrideOK = storedRuntimeOverride(app)
			if g, _ := app["git"].(map[string]any); g != nil {
				hasGitMeta = true
				gitMeta = copyMap(g)
			}
		}
	})
	if !found {
		return res(false, __("App %s not found.", appName))
	}

	if typ != "git" {
		return res(false, __("Redeploy is only supported for git apps."))
	}

	// Validate overrides (same rules as createFromGit).
	if payload.URL != "" {
		if hasIllegalURLChars(payload.URL) {
			return res(false, __("Invalid Git URL: Contains illegal characters."))
		}
		if !validGitURL(payload.URL, true) {
			return res(false, __("Invalid Git URL: Unsupported protocol."))
		}
	}
	if payload.CommitSha != "" && !commitShaRE.MatchString(payload.CommitSha) {
		return res(false, __("Invalid commit SHA format."))
	}
	if !validBranch(payload.Branch) {
		return res(false, __("Invalid branch name format."))
	}
	override, overrideSet, err := parseRuntimeOverride(payload.Runtime, payload.HasRuntime)
	if err != nil {
		return res(false, err.Error())
	}
	if !overrideSet {
		if !storedOverrideOK {
			return res(false, docker.ErrUnsupportedRuntimeVersion.Error())
		}
		override = storedOverride
	}
	targetBranch := payload.Branch
	if targetBranch == "" {
		targetBranch = appBranch
	}
	if targetBranch == "" {
		targetBranch = "main"
	}

	if !m.tryLockProcessing(idNum) {
		return res(false, __("App %s is already being processed.", name))
	}
	defer m.unlockProcessing(idNum)
	// A marker no operation holds is a switch a restart cut short: until
	// recoverImageChange has run, a deploy's container would be removed by it.
	var pending bool
	m.cfg.View(func() {
		if app := m.getLocked(idNum); app != nil {
			pending = app[imageChangeKey] != nil
		}
	})
	if pending {
		return res(false, __("App %s is already being processed.", name))
	}

	// The override is the caller's standing choice, not this build's
	// outcome, so it is stored before the build and stays when it fails.
	if overrideSet {
		m.cfg.Mutate(func() {
			if app := m.getLocked(idNum); app != nil {
				applyRuntimeOverrideLocked(app, override)
				m.saveAppsLocked()
			}
		})
	}

	// The snapshot runs beside the fetch and the build; the deploy waits
	// for it only before the new container starts.
	snap := m.startDeploySnapshot(name)
	if snap != nil {
		defer snap.Cancel()
	}

	// Register the logger IMMEDIATELY to prevent races with Hub requests.
	logger := m.getLoggerInstance(name)
	m.deps.Docker.RegisterBuildLogger(name, logger)
	defer m.deps.Docker.UnregisterBuildLogger(name)

	commitLabel := payload.CommitSha
	if commitLabel == "" {
		commitLabel = "HEAD"
	}
	m.log.Log("Redeploying app %s (branch: %s, commit: %s)", name, targetBranch, commitLabel)

	var logCtrl *applog.BuildControl
	greenName := ""

	fail := func(err error) *api.Result {
		m.log.Error("Redeploy failed for %s: %s", name, err.Error())
		if logCtrl != nil {
			logCtrl.Write([]byte("[Error] " + err.Error() + "\n"))
			logCtrl.Finalize(false)
		}
		// Cleanup a leaked green container if ZDD failed mid-flight.
		// A green that never started or already exited is left over too.
		if greenName != "" {
			m.log.Log("ZDD Cleanup: Removing temporary container %s due to redeploy abort.", greenName)
			m.deps.Docker.Stop(greenName)
			m.deps.Docker.Remove(greenName)
			m.cleanupGreenArtifacts(greenName)
		}
		m.set(idNum, map[string]any{"status": "errored"})
		if errors.Is(err, docker.ErrUnsupportedRuntimeVersion) {
			return res(false, err.Error())
		}
		return res(false, __("Redeploy failed: %s", err.Error()))
	}

	appsPath := m.appsPath()
	appDir := filepath.Join(appsPath, name)

	// Defense-in-depth: prevent path traversal before destructive fs ops.
	cleanBase := filepath.Clean(appsPath)
	if !strings.HasPrefix(filepath.Clean(appDir), cleanBase+string(filepath.Separator)) {
		return res(false, __("Invalid application directory."))
	}

	targetURL := payload.URL
	if targetURL == "" {
		targetURL = appURL
	}
	imageName := appImage
	if imageName == "" {
		imageName = buildRepo(name)
	}

	// Step 1: fetch the latest code (app still running -> zero downtime).
	m.set(idNum, map[string]any{"status": "updating"})
	_, gitErr := os.Stat(filepath.Join(appDir, ".git"))
	hasGit := gitErr == nil

	if err := logger.Init(); err != nil {
		return fail(err)
	}

	buildID := generateRuntimeID("build")
	logCtrl, err = logger.NewBuildStream(buildID, map[string]any{
		"image":    imageName,
		"strategy": "git-app",
	})
	if err != nil {
		return fail(err)
	}

	gitPhase := "git_clone"
	if hasGit {
		gitPhase = "git_pull"
	}
	logCtrl.StartPhase(gitPhase)

	var head string
	if hasGit {
		// Fast path: incremental fetch (delta download only).
		if head, err = m.deps.Docker.FetchRepo(targetURL, targetBranch, appDir, payload.Token, payload.CommitSha, logCtrl); err != nil {
			return fail(err)
		}
	} else {
		// Fallback: fresh clone for legacy apps where .git was removed.
		m.log.Log("No .git found in %s, performing fresh clone", name)
		if err := os.RemoveAll(appDir); err != nil {
			return fail(err)
		}
		if err := os.MkdirAll(appDir, 0o755); err != nil {
			return fail(err)
		}
		if head, err = m.deps.Docker.CloneRepo(targetURL, targetBranch, appDir, payload.Token, logCtrl); err != nil {
			return fail(err)
		}
		// A clone checks out the branch head, so a pinned commit is fetched
		// onto it, or the deploy would build a commit nobody asked for.
		if payload.CommitSha != "" {
			if head, err = m.deps.Docker.FetchRepo(targetURL, targetBranch, appDir, payload.Token, payload.CommitSha, logCtrl); err != nil {
				return fail(err)
			}
		}
	}
	logCtrl.EndPhase(gitPhase, true)

	if m.appDeleted(idNum) {
		return res(false, "App was deleted during git fetch phase.")
	}

	// Step 2: rebuild the image (app still running on the old one).
	m.set(idNum, map[string]any{"status": "building"})
	built, err := m.deps.Docker.Build(appDir, imageName, name, override, logCtrl)
	m.trimBuildCache()
	recordBuildRuntime(logCtrl, built)
	if err != nil {
		return fail(err)
	}

	if m.appDeleted(idNum) {
		return res(false, "App was deleted during build phase.")
	}

	// A migration runs as the new container starts, so the snapshot must
	// be done or given up by then.
	m.awaitDeploySnapshot(name, snap, logCtrl)

	if m.zddEligible(name, idNum) {
		// Zero-Downtime Deployment (Blue-Green).
		m.log.Log("ZDD enabled for %s (Has Domains). Executing Blue-Green switch.", name)
		greenName = name + "-green-" + generateRuntimeID("")
		err := m.performBlueGreenDeploy(idNum, greenName, deployOptions{
			logCtrl:   logCtrl,
			operation: "Redeploy",
			runGreenContainer: func() error {
				return m.runGitApp(idNum, greenName)
			},
		})
		if err != nil {
			return fail(err)
		}
	} else {
		// Standard redeploy (no domains).
		m.log.Log("Standard redeploy for %s (not ZDD-eligible). Stopping old container first.", name)

		logCtrl.StartPhase("stop_old_container")
		m.Stop(idNum)
		logCtrl.EndPhase("stop_old_container", true)

		m.set(idNum, map[string]any{"active": true, "status": "starting"})

		logCtrl.StartPhase("start_new_container")
		if err := m.runGitApp(idNum, ""); err != nil {
			return fail(err)
		}
		logCtrl.EndPhase("start_new_container", true)

		m.set(idNum, map[string]any{"status": "running", "started": nowMs()})

		m.spawn(func() {
			if scanErr := m.scanAndSaveHTTPStatus(idNum); scanErr != nil {
				m.log.Error("HTTP scan failed for %s: %s", name, scanErr.Error())
			}
		})

		logCtrl.StartPhase("proxy_propagation")
		m.proxySync()
		m.proxyPurge(idNum)
		logCtrl.EndPhase("proxy_propagation", true)
	}

	// The build is live: keep its image for a rollback, and record what it
	// deployed in its summary, which is where a rollback reads it back.
	commit := deployedCommit(head, payload.CommitSha)
	recordBuildCommit(logCtrl, commit)
	tagged := m.tagBuild(name, imageName, buildID)

	// Persist updated metadata. The runtime and the commit describe the
	// image now running, so they are written only here, past every failure.
	updates := map[string]any{}
	if rt := built.Map(); rt != nil {
		updates["runtime"] = rt
	}
	if commit != "" {
		updates["commitSha"] = commit
	}
	if tagged {
		updates[buildIDKey] = buildID
	}
	if payload.Branch != "" || payload.URL != "" {
		if payload.Branch != "" {
			updates["branch"] = targetBranch
		}
		if payload.URL != "" {
			updates["url"] = payload.URL
		}
		if hasGitMeta {
			repo, provider := gitMetadata(targetURL)
			gitMeta["repo"] = repo
			gitMeta["branch"] = targetBranch
			gitMeta["provider"] = provider
			updates["git"] = gitMeta
		}
	}
	m.cfg.Mutate(func() {
		app := m.getLocked(idNum)
		if app == nil {
			return
		}
		if commit == "" {
			// Unknown is better than the previous deploy's commit.
			delete(app, "commitSha")
		}
		if !tagged {
			// The running build has no tag a rollback could name.
			delete(app, buildIDKey)
		}
		for k, v := range updates {
			app[k] = v
		}
		m.saveAppsLocked()
	})

	// Retention only now that the new build is live, and before the prune
	// so the images it frees go in the same sweep.
	if tagged {
		m.retainBuilds(name, buildID, false)
	}

	// The rebuild retagged odac-app-<name> onto fresh layers, orphaning the
	// previous image as an untagged (<none>) dangling entry. Sweep those now
	// that the new container is live — Docker skips any image still in use, so
	// this never touches a running app.
	m.deps.Docker.PruneDanglingImages()

	m.hubTrigger("app.list")
	logCtrl.Finalize(true)
	return res(true, __("App %s redeployed successfully.", name))
}

// GetBuildStats ports App.getBuildStats.
func (m *Manager) GetBuildStats(id any) *api.Result {
	var name string
	found := false
	m.cfg.View(func() {
		if app := m.getLocked(id); app != nil {
			found = true
			name, _ = app["name"].(string)
		}
	})
	if !found {
		return res(false, __("App %s not found.", jsString(id)))
	}

	logger := applog.New(m.logsRoot, name)
	return res(true, logger.GetDailySummary())
}

// SubscribeToLogs ports App.subscribeToLogs: realtime runtime log feed.
// Returns nil when the app is unknown.
func (m *Manager) SubscribeToLogs(appName string, cb func(applog.Entry)) func() {
	m.mu.Lock()
	logger := m.loggers[appName]
	hasStream := m.logStreams[appName] != nil
	m.mu.Unlock()

	if logger == nil {
		if !hasStream {
			exists := false
			m.cfg.View(func() {
				for _, app := range m.apps {
					if app["name"] == appName {
						exists = true
						break
					}
				}
			})
			if !exists {
				var active []string
				m.mu.Lock()
				for name := range m.logStreams {
					active = append(active, name)
				}
				m.mu.Unlock()
				m.log.Log("No log stream found for %s. Active: %s", appName, strings.Join(active, ","))
				return nil
			}
		}
		// Create a logger for the known app (even if stopped); init is
		// fire-and-forget, not needed for subscribing.
		logger = m.getLoggerInstance(appName)
		m.spawn(func() { _ = logger.Init() })
	}

	return logger.Subscribe(cb, applog.Runtime)
}

// SetPorts ports App.setPorts: replace the port mappings after validation.
func (m *Manager) SetPorts(id any, portsPayload []any, payloadOK bool) *api.Result {
	var name string
	found := false
	m.cfg.View(func() {
		if app := m.getLocked(id); app != nil {
			found = true
			name, _ = app["name"].(string)
		}
	})
	if !found {
		return res(false, __("App %s not found.", jsString(id)))
	}

	if !payloadOK {
		return res(false, __("Invalid ports payload. Expected an array."))
	}

	// Validate each mapping. Both sides are mandatory: an entry with no host
	// is ambiguous now that proxy ownership has an explicit spelling.
	entries := make([]map[string]any, 0, len(portsPayload))
	for _, raw := range portsPayload {
		entry, _ := raw.(map[string]any)
		if entry == nil {
			return res(false, __("Invalid port entry. Expected {host, container}."))
		}
		cv, present := entry["container"]
		if !present || cv == nil || cv == "" {
			return res(false, __("Each port entry must have a container port."))
		}
		containerPort, ok := jsNumber(cv)
		if !ok || !isInt(containerPort) || containerPort < 1 || containerPort > 65535 {
			return res(false, __("Invalid container port: %s. Must be 1-65535.", jsString(cv)))
		}
		hv, present := entry["host"]
		if !present || hv == nil || hv == "" {
			return res(false, __("Each port entry must have a host port, \"auto\", or \"%s\".", ports.Proxy))
		}
		if hv != "auto" && hv != ports.Proxy {
			hostPort, ok := jsNumber(hv)
			if !ok || !isInt(hostPort) || hostPort < 1 || hostPort > 65535 {
				return res(false, __("Invalid host port: %s. Must be 1-65535, \"auto\", or \"%s\".", jsString(hv), ports.Proxy))
			}
		}

		// A public entry reaches the internet, so an unparseable flag must
		// fail loudly rather than fall back to either interpretation.
		isPublic, ok := ports.ParsePublic(entry["public"])
		if !ok {
			return res(false, __("Invalid public flag: %s. Must be true or false.", jsString(entry["public"])))
		}
		if isPublic && hv == ports.Proxy {
			return res(false, __("A \"%s\" port cannot be public. Give it a host port to publish it.", ports.Proxy))
		}

		// The transport is validated here rather than defaulted, because
		// this is the path a user's first config edit takes: swallowing an
		// unreadable `proto` would quietly republish a VPN's tunnel as TCP,
		// which listens and answers nothing.
		proto, ok := ports.ParseProto(entry["proto"])
		if !ok {
			return res(false, __("Invalid protocol: %s. Must be \"%s\" or \"%s\".", jsString(entry["proto"]), ports.TCP, ports.UDP))
		}
		if proto == ports.UDP && hv == ports.Proxy {
			return res(false, __("A \"%s\" port cannot be %s: the proxy routes HTTP over TCP. Publish it on a host port instead.", ports.Proxy, ports.UDP))
		}
		entries = append(entries, entry)
	}

	// Reject sets that would collide instead of silently dropping an entry.
	if collision := findPortCollision(entries); collision != "" {
		return res(false, collision)
	}

	// Resolve 'auto' host ports, then persist.
	resolved := m.preparePorts(entries)
	list := make([]any, len(resolved))
	for i, e := range resolved {
		list[i] = e
	}

	m.cfg.Mutate(func() {
		if app := m.getLocked(id); app != nil {
			app["ports"] = list
			m.saveAppsLocked()
		}
	})

	return res(true, __("Ports updated for %s. Restart required to apply.", name))
}

// SetVolumes ports App.setVolumes.
func (m *Manager) SetVolumes(id any, volumes []any, payloadOK bool) *api.Result {
	var name string
	found := false
	m.cfg.View(func() {
		if app := m.getLocked(id); app != nil {
			found = true
			name, _ = app["name"].(string)
		}
	})
	if !found {
		return res(false, __("App %s not found.", jsString(id)))
	}

	if !payloadOK {
		return res(false, __("Invalid volumes payload. Expected an array."))
	}

	entries := make([]map[string]any, 0, len(volumes))
	for _, raw := range volumes {
		entry, _ := raw.(map[string]any)
		if entry == nil {
			return res(false, __("Invalid volume entry. Expected {host, container}."))
		}
		if c, _ := entry["container"].(string); c == "" {
			return res(false, __("Each volume entry must have a container path string."))
		}
		if h, _ := entry["host"].(string); h == "" {
			return res(false, __("Each volume entry must have a host path string."))
		}
		entries = append(entries, entry)
	}

	// Resolve named volumes relative to the app directory.
	appDir := filepath.Join(m.appsPath(), name)
	prepared := m.prepareVolumes(entries, appDir)

	m.cfg.Mutate(func() {
		if app := m.getLocked(id); app != nil {
			app["volumes"] = prepared
			m.saveAppsLocked()
		}
	})

	return res(true, __("Volumes updated for %s. Restart required to apply.", name))
}

// prepareVolumes ports #prepareVolumes: normalize host-native paths back to
// container-internal /app/... (DooD) and resolve named volumes under the app
// dir. It only resolves paths — materialization (creating the host dir or
// file) is deferred to fixVolumePermissions at run time, which classifies
// each mount as file-vs-directory; pre-creating a named volume as a directory
// here would defeat that classification (an existing host dir always reads as
// a directory).
func (m *Manager) prepareVolumes(recipeVolumes []map[string]any, appDir string) []any {
	out := make([]any, 0, len(recipeVolumes))
	hostRoot := os.Getenv("ODAC_HOST_ROOT")

	for _, vol := range recipeVolumes {
		host, _ := vol["host"].(string)

		if host != "" && hostRoot != "" && filepath.IsAbs(host) && strings.HasPrefix(host, hostRoot) {
			host = filepath.Join("/app", host[len(hostRoot):])
		}

		// Named volumes (non-absolute paths like 'data', 'config') are
		// resolved under the app's dedicated directory for isolation.
		if host != "" && !filepath.IsAbs(host) {
			host = filepath.Join(appDir, host)
		}

		out = append(out, map[string]any{"host": host, "container": vol["container"]})
	}
	return out
}

// DeviceAdd ports App.deviceAdd.
func (m *Manager) DeviceAdd(id any, hostPath, containerPath string) *api.Result {
	var result *api.Result
	m.cfg.Mutate(func() {
		app := m.getLocked(id)
		if app == nil {
			result = res(false, __("App %s not found.", jsString(id)))
			return
		}
		if hostPath == "" {
			result = res(false, __("Missing host device path."))
			return
		}

		mapped := containerPath
		if mapped == "" {
			mapped = hostPath
		}

		devices, _ := app["devices"].([]any)
		updated := false
		for _, d := range devices {
			if dev, _ := d.(map[string]any); dev != nil && dev["host"] == hostPath {
				dev["container"] = mapped
				updated = true
				break
			}
		}
		if !updated {
			devices = append(devices, map[string]any{"host": hostPath, "container": mapped})
		}
		app["devices"] = devices

		m.saveAppsLocked()
		result = res(true, __("Device %s added to %s. Restart required.", hostPath, app["name"]))
	})
	return result
}

// DeviceDelete ports App.deviceDelete.
func (m *Manager) DeviceDelete(id any, hostPath string) *api.Result {
	var result *api.Result
	m.cfg.Mutate(func() {
		app := m.getLocked(id)
		if app == nil {
			result = res(false, __("App %s not found.", jsString(id)))
			return
		}

		devices, hasDevices := app["devices"].([]any)
		if !hasDevices {
			result = res(true, __("No devices connected to %s.", app["name"]))
			return
		}

		filtered := make([]any, 0, len(devices))
		for _, d := range devices {
			if dev, _ := d.(map[string]any); dev != nil && dev["host"] == hostPath {
				continue
			}
			filtered = append(filtered, d)
		}
		app["devices"] = filtered

		m.saveAppsLocked()
		result = res(true, __("Device %s removed from %s. Restart required.", hostPath, app["name"]))
	})
	return result
}

// SetNetworks replaces the app's network list. The list is persisted on the
// record, so it survives restarts and Blue-Green deploys; a running container
// is also reconciled live. A list naming only docker.DefaultNetwork is stored
// as no list, since that is what every new app gets. An empty list is kept
// as one: docker places the app on its private network, which no reply names.
func (m *Manager) SetNetworks(id any, networks []any, payloadOK bool) *api.Result {
	var name, target string
	var idNum float64
	found, hostNet, isolated := false, false, false
	m.cfg.View(func() {
		if app := m.getLocked(id); app != nil {
			found = true
			name, _ = app["name"].(string)
			idNum, _ = app["id"].(float64)
			target, _ = app["activeContainerId"].(string)
			hostNet = netmode.IsHost(app["networkMode"])
			isolated = jsTruthy(app["isolated"])
		}
	})
	if !found {
		return res(false, __("App %s not found.", jsString(id)))
	}
	if target == "" {
		target = name
	}

	// Docker cannot attach a host-namespace container to a bridge, so
	// answer up front instead of surfacing the daemon's opaque refusal.
	if hostNet {
		return res(false, __("App %s uses host networking and cannot join additional networks. Switch it to bridge mode first.", name))
	}

	// Isolation is a property of the network, not the container: attaching an
	// isolated app to any ordinary bridge hands it a route to the internet
	// again and silently voids the guarantee. Refuse rather than let the app
	// keep reporting itself isolated.
	if isolated {
		return res(false, __("App %s is isolated, so it cannot join other networks — that would restore its outbound access. To let another app reach it, attach that app to %s instead.", name, docker.IsolatedNetwork))
	}

	if !payloadOK {
		return res(false, __("Invalid networks payload. Expected an array of network names."))
	}

	raw := make([]string, 0, len(networks))
	for _, item := range networks {
		netName, ok := item.(string)
		if !ok {
			return res(false, __("Invalid network name: %s", jsString(item)))
		}
		raw = append(raw, netName)
	}
	names, err := docker.NormalizeNetworks(raw)
	if err != nil {
		return res(false, err.Error())
	}

	// The Hub's Save & Restart sends this and app.restart together, so the
	// restart often holds the app first. Refusing here dropped the list
	// silently; it is saved instead, and the container is left to the
	// operation, which may already have read the old list.
	busy := !m.tryLockProcessing(idNum)
	if !busy {
		defer m.unlockProcessing(idNum)
	}

	running := !busy && m.deps.Docker.GetStatus(target).Running
	if running {
		result := m.deps.Docker.SetNetworks(target, names)
		if !result.Success {
			msg := result.Message
			if msg == "" {
				msg = __("Failed to update networks for %s.", name)
			}
			return res(false, msg)
		}
	} else if err := m.deps.Docker.EnsureNetworks(names); err != nil {
		return res(false, __("Failed to update networks for %s: %s", name, err.Error()))
	}

	m.cfg.Mutate(func() {
		app := m.getLocked(idNum)
		if app == nil {
			return
		}
		if docker.IsDefaultNetworks(names) {
			delete(app, "networks")
		} else {
			list := make([]any, len(names))
			for i, n := range names {
				list[i] = n
			}
			app["networks"] = list
		}
		m.saveAppsLocked()
	})

	if running {
		// The container's address moved with its networks; the proxy only
		// resolves it on a sync, and a stale one may now belong to another app.
		m.proxySync()
	}
	if busy {
		m.followNetworks(idNum, name)
		return res(true, __("Networks saved for %s. They apply when its current operation finishes.", name))
	}
	switch {
	case len(names) == 0 && running:
		return res(true, __("%s no longer shares a network with other apps. Its domains keep working.", name))
	case len(names) == 0:
		return res(true, __("%s will share no network with other apps from its next start. Its domains keep working.", name))
	case running:
		return res(true, __("Networks updated for %s: %s", name, strings.Join(names, ", ")))
	default:
		return res(true, __("Networks saved for %s: %s. They apply on the next start.", name, strings.Join(names, ", ")))
	}
}

// followNetworks reconciles the running container with the saved list once
// the operation holding the app ends. It never takes the processing lock: a
// standard restart releases it for a moment before run() takes it again, and
// grabbing it there would fail the restart. One follower per app is enough,
// since it reads the record when it runs.
func (m *Manager) followNetworks(id float64, name string) {
	m.mu.Lock()
	if m.netFollow[id] {
		m.mu.Unlock()
		return
	}
	m.netFollow[id] = true
	m.mu.Unlock()

	m.spawn(func() {
		defer func() {
			m.mu.Lock()
			delete(m.netFollow, id)
			m.mu.Unlock()
		}()
		// A deploy can build for a long time; past an hour the next start
		// applies the list anyway.
		for i := 0; m.inFlight(id, name); i++ {
			if i >= int(time.Hour/m.pollInterval) {
				m.log.Log("Networks for %s were not applied live: the app stayed busy. They apply on its next start.", name)
				return
			}
			m.sleep(m.pollInterval)
		}
		m.applySavedNetworks(id)
	})
}

// applySavedNetworks brings the running container onto the record's list.
// Docker's reconcile is a no-op when the operation already used it.
func (m *Manager) applySavedNetworks(id float64) {
	var name, target string
	var raw any
	skip := true
	m.cfg.View(func() {
		if app := m.getLocked(id); app != nil {
			name, _ = app["name"].(string)
			target, _ = app["activeContainerId"].(string)
			raw = app["networks"]
			skip = netmode.IsHost(app["networkMode"]) || jsTruthy(app["isolated"])
		}
	})
	if skip {
		return
	}
	if target == "" {
		target = name
	}
	if !m.deps.Docker.GetStatus(target).Running {
		return
	}
	names := []string{docker.DefaultNetwork}
	if list := toNetworks(raw); list != nil {
		var err error
		if names, err = docker.NormalizeNetworks(list); err != nil {
			m.log.Error("Networks for %s were not applied live: %s", name, err.Error())
			return
		}
	}
	if result := m.deps.Docker.SetNetworks(target, names); !result.Success {
		m.log.Error("Networks for %s were not applied live: %s", name, result.Message)
		return
	}
	m.proxySync()
}

// SetPrivileged ports App.setPrivileged — CLI-only escalation path,
// intentionally NOT exposed via Hub.
func (m *Manager) SetPrivileged(id any, mode string) *api.Result {
	if mode == "" {
		mode = "root"
	}

	var result *api.Result
	m.cfg.Mutate(func() {
		app := m.getLocked(id)
		if app == nil {
			result = res(false, __("App %s not found.", jsString(id)))
			return
		}

		if mode != "root" && mode != "full" && mode != "off" {
			result = res(false, __("Invalid mode: %s. Expected root, full, or off.", mode))
			return
		}

		if mode == "off" {
			delete(app, "privileged")
			m.saveAppsLocked()
			result = res(true, __("Elevated access removed from %s. Restart required to apply.", app["name"]))
			return
		}

		app["privileged"] = mode
		m.saveAppsLocked()

		label := __("root user")
		if mode == "full" {
			label = __("FULL privileged (Docker Privileged + root)")
		}
		result = res(true, __("%s now runs with %s. Restart required to apply.", app["name"], label))
	})
	return result
}

// SetNetworkMode selects the app's container network namespace: netmode.Host
// shares the host's (no isolation, the app binds host ports itself),
// netmode.Bridge returns it to ODAC's shared bridge. Persisted only —
// a container's network mode is fixed at create time, so it takes a restart.
func (m *Manager) SetNetworkMode(id any, mode string) *api.Result {
	parsed, err := netmode.Parse(mode)
	if err != nil {
		return res(false, __("Invalid network mode: %s. Expected %s or %s.", jsString(mode), netmode.Bridge, netmode.Host))
	}

	// Read the identity before the Mutate: hasDomainsFor takes cfg.View, and
	// a View nested inside a Mutate deadlocks.
	var name string
	var idNum float64
	var netSysctls []string
	found, isolated := false, false
	m.cfg.View(func() {
		if app := m.getLocked(id); app != nil {
			found = true
			name, _ = app["name"].(string)
			idNum, _ = app["id"].(float64)
			isolated = jsTruthy(app["isolated"])
			netSysctls = toKernel(app).NetSysctls()
		}
	})
	if !found {
		return res(false, __("App %s not found.", jsString(id)))
	}

	// Isolation is a property of a bridge; a host-namespace container has no
	// bridge of its own to cut off. Refusing beats silently dropping the
	// isolation an operator believes is still in force.
	if parsed == netmode.Host && isolated {
		return res(false, __("App %s is isolated, and host networking cannot be isolated — it shares the host's network stack. Turn isolation off first: odac app isolate %s --off", name, name))
	}

	// A routed app must keep zero-downtime deploys, and host networking makes
	// its port a host-wide singleton so a green container can never bind it
	// (see zddEligible). Rather than silently downgrading a live domain to
	// restart-with-downtime, refuse and let the operator choose.
	if parsed == netmode.Host && m.hasDomainsFor(name, idNum) {
		return res(false, __("App %s has domains routed to it, so it cannot use host networking — zero-downtime deploys would be lost. Remove its domains first, or keep it on the bridge network.", name))
	}

	var result *api.Result
	m.cfg.Mutate(func() {
		app := m.getLocked(id)
		if app == nil {
			result = res(false, __("App %s not found.", jsString(id)))
			return
		}

		if parsed == netmode.Bridge {
			delete(app, "networkMode")
		} else {
			app["networkMode"] = parsed
			// A host-namespace container configures the host's own network
			// namespace, so the engine refuses a create carrying net.*
			// sysctls outright — and a refused create is not a visible
			// failure, it is a container recreated on every check tick.
			// They are dropped here, named in the reply, rather than left to
			// turn the app into a respawn loop.
			if len(netSysctls) > 0 {
				toKernel(app).WithoutNetSysctls().Apply(app)
			}
		}
		// The cached address belongs to the old namespace; keeping it would
		// point the proxy at a dead bridge IP (or a stale loopback) until the
		// next discovery run overwrites it.
		delete(app, "ip")
		m.saveAppsLocked()

		if parsed == netmode.Host {
			if len(netSysctls) > 0 {
				result = res(true, __("%s now uses HOST networking (no network isolation from the host). Dropped the network sysctls %s: they configure the host's own namespace, so set them on the host instead. Restart required to apply.",
					app["name"], strings.Join(netSysctls, ", ")))
				return
			}
			result = res(true, __("%s now uses HOST networking (no network isolation from the host). Restart required to apply.", app["name"]))
			return
		}
		result = res(true, __("%s now uses ODAC's shared bridge network. Restart required to apply.", app["name"]))
	})
	return result
}

// SetIsolated cuts an app off from every network outside the host, or
// restores its outbound access. Orthogonal to SetNetworkMode: an isolated app
// is still a bridge app — same container IP, same proxy routing, same
// Blue-Green deploys — it just joins docker.IsolatedNetwork, whose `internal`
// flag drops everything routed in or out of its subnet. Persisted only; a
// container's network is fixed at create time, so it takes a restart.
func (m *Manager) SetIsolated(id any, isolated bool) *api.Result {
	var name string
	found, hostNet := false, false
	m.cfg.View(func() {
		if app := m.getLocked(id); app != nil {
			found = true
			name, _ = app["name"].(string)
			hostNet = netmode.IsHost(app["networkMode"])
		}
	})
	if !found {
		return res(false, __("App %s not found.", jsString(id)))
	}

	// Same invariant as SetNetworkMode's, from the other direction.
	if isolated && hostNet {
		return res(false, __("App %s uses host networking, which shares the host's network stack and cannot be isolated. Switch it to bridge networking first: odac app network %s --bridge", name, name))
	}

	var result *api.Result
	m.cfg.Mutate(func() {
		app := m.getLocked(id)
		if app == nil {
			result = res(false, __("App %s not found.", jsString(id)))
			return
		}

		if isolated {
			app["isolated"] = true
		} else {
			delete(app, "isolated")
		}
		// The cached address belongs to the previous network; the proxy would
		// aim at it until the next discovery run overwrites it.
		delete(app, "ip")
		m.saveAppsLocked()

		if isolated {
			result = res(true, __("%s is now ISOLATED: no outbound network access. Domains and the proxy keep working; published ports become reachable from this host only. Restart required to apply.", app["name"]))
			return
		}
		result = res(true, __("%s can reach the network again. Restart required to apply.", app["name"]))
	})
	return result
}

// SetGPU attaches or clears an app's GPU reservation after create time. The
// Cloud fills the same `gpu` field when it installs a ready-made AI app;
// this is the path for an app that was created without one, or that has
// outgrown the CPU.
//
// request is the app.create `gpu` object (runtime/vendor/count/optional);
// nil, false or "off" releases the reservation. An object that names neither
// runtime nor vendor inherits the host's detected runtime, so the common case
// needs no vendor at all. Persisted only: a container's device requests are
// fixed at create time, so it takes a restart.
func (m *Manager) SetGPU(id any, request any) *api.Result {
	wanted, reserve, err := gpuRequest(request)
	if err != nil {
		return res(false, __("Invalid GPU configuration: %s", err.Error()))
	}

	var spec *gpu.Spec
	if reserve {
		// A bare request pins the host's current card, so `odac app list`
		// shows what the app actually holds. An optional one deliberately
		// does not: it stays unresolved on purpose, so the app follows the
		// host across a card being added or removed instead of freezing
		// today's answer into the config.
		if gpuFieldEmpty(wanted, "runtime") && gpuFieldEmpty(wanted, "vendor") && !jsTruthy(wanted["optional"]) {
			runtime := ""
			if m.deps.GPUHost != nil {
				runtime = m.deps.GPUHost.GPURuntime()
			}
			if runtime == "" {
				return res(false, __("No GPU was detected on this host. Name the runtime explicitly (--nvidia, --amd or --intel), or pass --optional to run on the CPU until one appears."))
			}
			wanted["runtime"] = runtime
		}
		spec, err = gpu.Parse(wanted)
		if err != nil {
			return res(false, __("Invalid GPU configuration: %s", err.Error()))
		}
	}

	// The same create-time pre-flight, for the same reason: a host that
	// cannot pass this runtime through should say so now, with the missing
	// piece named, instead of failing every start from here on.
	if reason := m.checkGPUHost(spec); reason != "" {
		return res(false, reason)
	}

	var result *api.Result
	m.cfg.Mutate(func() {
		app := m.getLocked(id)
		if app == nil {
			result = res(false, __("App %s not found.", jsString(id)))
			return
		}

		if spec == nil {
			had := app["gpu"] != nil
			delete(app, "gpu")
			m.saveAppsLocked()
			if !had {
				result = res(true, __("%s has no GPU reservation.", app["name"]))
				return
			}
			result = res(true, __("GPU reservation removed from %s. Restart required to apply.", app["name"]))
			return
		}

		app["gpu"] = spec.Map()
		m.saveAppsLocked()
		result = res(true, __("%s now reserves %s. Restart required to apply.", app["name"], spec.String()))
	})
	return result
}

// gpuRequest normalizes a SetGPU request into the object gpu.Parse takes.
// reserve is false for a release (nil, false, or an "off"/"none"/"" string).
// An object always means a reservation, the empty one included: the CLI's
// bare `odac app gpu my-app` sends {} to mean "whatever this host has", so
// only an explicit release may clear the field. Anything else is an error
// rather than a silent release, which would drop a GPU an operator believes
// is still reserved.
func gpuRequest(request any) (map[string]any, bool, error) {
	switch v := request.(type) {
	case nil:
		return nil, false, nil
	case bool:
		if !v {
			return nil, false, nil
		}
		return map[string]any{}, true, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "", "off", "none", "false":
			return nil, false, nil
		default:
			return map[string]any{"runtime": v}, true, nil
		}
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, val := range v {
			out[key] = val
		}
		return out, true, nil
	}
	return nil, false, errors.New("gpu must be an object")
}

// gpuFieldEmpty reports whether a request member is absent or blank, so an
// unspelled runtime can be inferred from the host.
func gpuFieldEmpty(request map[string]any, key string) bool {
	s, _ := request[key].(string)
	return strings.TrimSpace(s) == ""
}

// SetAPI grants or revokes an app's access to ODAC's own API. permissions is
// the literal true (every grantable action, now and future), a list of action
// names, or
// false/nil to revoke; "*" anywhere in a list normalizes to true. The two
// directions are deliberately asymmetric: a revoke lands on the app's next
// request, because the API reads this grant from config per request, while a
// grant needs a restart, because ODAC_API_KEY and the read-only api.sock mount are
// injected at container start.
func (m *Manager) SetAPI(id any, permissions any) *api.Result {
	if m.deps.Api == nil {
		return res(false, __("The API server is unavailable, so API access cannot be changed."))
	}

	value, failure := m.normalizeAPIPermissions(permissions)
	if failure != nil {
		return failure
	}

	var result *api.Result
	m.cfg.Mutate(func() {
		app := m.getLocked(id)
		if app == nil {
			result = res(false, __("App %s not found.", jsString(id)))
			return
		}

		if value == nil {
			if _, had := app["api"]; !had {
				result = res(true, __("%s has no API access.", app["name"]))
				return
			}
			delete(app, "api")
			m.saveAppsLocked()
			result = res(true, __("API access revoked from %s. Requests are refused from now on; restart it to also drop the socket mount and its stale key.", app["name"]))
			return
		}

		app["api"] = value
		m.saveAppsLocked()

		if value == true {
			result = res(true, __("%s may now call every API action except %s. Restart required to apply.", app["name"], strings.Join(api.AppDeniedActions(), ", ")))
			return
		}
		result = res(true, __("%s may now call: %s. Restart required to apply.", app["name"], strings.Join(actionNames(value), ", ")))
	})
	return result
}

// normalizeAPIPermissions validates a grant against the registered action set
// and returns the value to persist (nil revokes). Rejecting unknown actions
// here is the point: an unrecognized shape used to persist happily and then
// answer permission_denied on every request, with nothing but a server log to
// explain it.
func (m *Manager) normalizeAPIPermissions(permissions any) (any, *api.Result) {
	switch v := permissions.(type) {
	case nil:
		return nil, nil
	case bool:
		if !v {
			return nil, nil
		}
		return true, nil
	case string:
		if v == "" || strings.EqualFold(v, "off") || strings.EqualFold(v, "false") {
			return nil, nil
		}
		return m.normalizeAPIActions(splitActions(v))
	case []any:
		var items []string
		for _, entry := range v {
			name, ok := entry.(string)
			if !ok {
				return nil, res(false, __("Invalid API permission entry: %s. Expected action names.", jsString(entry)))
			}
			items = append(items, splitActions(name)...)
		}
		return m.normalizeAPIActions(items)
	}
	return nil, res(false, __("Invalid API permissions. Expected true, false, or a list of action names."))
}

func (m *Manager) normalizeAPIActions(items []string) (any, *api.Result) {
	seen := map[string]bool{}
	list := []any{}
	var unknown, restricted []string
	for _, item := range items {
		action := strings.TrimSpace(item)
		if action == "" || seen[action] {
			continue
		}
		seen[action] = true
		if action == "*" {
			return true, nil
		}
		if !m.deps.Api.HasAction(action) {
			unknown = append(unknown, action)
			continue
		}
		if !api.AppMayCall(action) {
			restricted = append(restricted, action)
			continue
		}
		list = append(list, action)
	}
	if len(unknown) > 0 {
		return nil, res(false, __("Unknown API action(s): %s.", strings.Join(unknown, ", ")))
	}
	if len(restricted) > 0 {
		return nil, res(false, __("These actions can never be granted to an app: %s. They control the server itself.", strings.Join(restricted, ", ")))
	}
	if len(list) == 0 {
		return nil, res(false, __("No API actions given. Pass action names, * for all, or revoke access instead."))
	}
	return list, nil
}

// splitActions accepts one action name, or several separated by commas or
// whitespace, so `--allow "app.list, mail.send"` behaves as written.
func splitActions(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	})
}

// actionNames renders a normalized permission list for user-facing messages.
func actionNames(value any) []string {
	list, _ := value.([]any)
	names := make([]string, 0, len(list))
	for _, entry := range list {
		if name, ok := entry.(string); ok {
			names = append(names, name)
		}
	}
	return names
}

// List ports App.list: the dashboard/CLI app table.
func (m *Manager) List(detailed bool) *api.Result {
	type row struct {
		app      map[string]any
		id       float64
		name     string
		identity string
		file     string
	}
	var rows []row
	m.cfg.View(func() {
		if len(m.apps) == 0 {
			m.apps = m.loadAppsFromConfig()
		}
		for _, app := range m.apps {
			r := row{app: copyMap(app)}
			r.id, _ = app["id"].(float64)
			r.name, _ = app["name"].(string)
			r.identity = r.name
			if ai, _ := app["_appIdentity"].(string); ai != "" {
				r.identity = ai
			}
			r.file, _ = app["file"].(string)
			rows = append(rows, r)
		}
	})

	// One image list for every git app's kept builds, never one per row.
	// A failed list leaves localBuilds out, which the Cloud reads as "no
	// report", not as "none".
	var builds map[string][]localBuild
	buildsKnown := false
	for _, r := range rows {
		if r.app["type"] == "git" {
			if m.deps.Docker.Available() {
				if tags, err := m.deps.Docker.ImageTags(buildRepoPrefix + "*"); err == nil {
					builds, buildsKnown = groupBuildTags(tags), true
				} else {
					m.log.Error("Could not list the kept builds: %s", err.Error())
				}
			}
			break
		}
	}

	cleanApps := make([]any, 0, len(rows))
	imagesInUse := make(map[string]bool, len(rows))
	for _, r := range rows {
		cp := r.app
		statusInfo := m.deps.Docker.GetStatus(r.name)
		isRunning := statusInfo.Running
		if statusInfo.ImageID != "" {
			imagesInUse[statusInfo.ImageID] = true
		}

		logger := applog.New(m.logsRoot, r.name)
		if lastBuild := logger.GetLastBuild(); lastBuild != nil {
			phases := make([]any, len(lastBuild.Phases))
			for i, p := range lastBuild.Phases {
				switch {
				case p.Status == "failed" || p.Errors > 0:
					phases[i] = 2
				case p.Warnings > 0:
					phases[i] = 1
				default:
					phases[i] = 0
				}
			}
			build := map[string]any{
				"id":       lastBuild.ID,
				"status":   lastBuild.Status,
				"duration": lastBuild.Duration,
				"errors":   lastBuild.Errors,
				"warnings": lastBuild.Warnings,
				"phases":   phases,
			}
			if rt := docker.RuntimeRow(lastBuild.Metadata["runtime"]); rt != nil {
				build["runtime"] = rt
			}
			cp["build"] = build
		}
		health := logger.GetHealth()
		if health == nil {
			health = []int{}
		}
		cp["health"] = health

		configStatus, _ := cp["status"].(string)
		switch {
		case isRunning:
			cp["status"] = "running"
		case appstatus.IsTransient(configStatus) && m.inFlight(r.id, r.name):
			// Keep the lifecycle status: a slow pull or build must read as
			// installing/building, not as a stopped app.
		default:
			cp["status"] = "stopped"
		}
		if len(statusInfo.Networks) > 0 {
			cp["networks"] = statusInfo.Networks
		}
		// Only apps that asked for a GPU get the answer: inventing the member
		// on every other row would mark them all changed for nothing.
		if request, ok := cp["gpu"].(map[string]any); ok {
			cp["gpu"] = gpuRow(request, isRunning, statusInfo.GPU)
		}
		if isRunning && statusInfo.StartTime != "" {
			if t, err := time.Parse(time.RFC3339Nano, statusInfo.StartTime); err == nil {
				cp["started"] = float64(t.UnixMilli())
			}
		}
		m.applyIdentity(cp, statusInfo)
		applyContainerState(cp, statusInfo)
		applyBuilds(cp, builds, buildsKnown, r.name, statusInfo.ImageID)
		delete(cp, imageChangeKey)
		delete(cp, runtimeOverrideKey)

		if detailed {
			delete(cp, "pid")
			delete(cp, "ip")
			delete(cp, "uptime")

			internalAppDir := filepath.Join(m.appsPath(), r.identity)
			if r.file != "" {
				internalAppDir = filepath.Dir(r.file)
			}
			cp["path"] = m.deps.Docker.ResolveHostPath(internalAppDir)

			// Security: expose only env KEYS, never values.
			rawEnv, _ := cp["env"].(map[string]any)
			manualKeys := []any{}
			linked := []any{}
			if isNewEnvStructure(rawEnv) {
				for k := range getManualEnv(rawEnv) {
					manualKeys = append(manualKeys, k)
				}
				if l, _ := rawEnv["linked"].([]any); l != nil {
					linked = l
				}
			} else {
				for k := range rawEnv {
					manualKeys = append(manualKeys, k)
				}
			}
			sortAnyStrings(manualKeys)
			cp["env"] = map[string]any{"manual": manualKeys, "linked": linked}

			// Container-path to host-path resolution for volumes.
			if vols, _ := cp["volumes"].([]any); vols != nil {
				mapped := make([]any, 0, len(vols))
				for _, v := range vols {
					vol, _ := v.(map[string]any)
					if vol == nil {
						continue
					}
					host, _ := vol["host"].(string)
					mapped = append(mapped, map[string]any{
						"host":      m.deps.Docker.ResolveHostPath(host),
						"container": vol["container"],
					})
				}
				cp["volumes"] = mapped
			}

			cleanApps = append(cleanApps, cp)
		} else {
			cleanApps = append(cleanApps, map[string]any{
				"name":   cp["name"],
				"image":  cp["image"],
				"status": cp["status"],
			})
		}
	}
	// The image info cache keeps only what some app still runs, so a server
	// that rebuilds and pulls for months does not hold every image it saw.
	m.deps.Docker.RetainImageInfo(imagesInUse)

	return res(true, cleanApps)
}

// applyContainerState adds what the engine knows about an app's container
// health to its row: `restarts` (Docker's RestartCount, which counts the
// restart policy's own restarts and resets when the container is recreated),
// and `exitCode`/`oomKilled` for the last exit while the container is down
// or waiting out a restart backoff. They come off the inspect List already
// makes, never a call of their own. Each member is present only when known:
// no container (a local script, Docker down) means no `restarts` rather than
// a 0 that reads as healthy, and the Cloud diffs rows by serialization, so a
// member that is absent today must not flicker in as a placeholder. Stale
// values a hand-edited record might carry are always dropped.
func applyContainerState(cp map[string]any, status docker.Status) {
	delete(cp, "restarts")
	delete(cp, "exitCode")
	delete(cp, "oomKilled")
	if !status.Exists {
		return
	}
	cp["restarts"] = status.Restarts
	if status.ExitCode != nil && status.OOMKilled != nil {
		cp["exitCode"] = *status.ExitCode
		cp["oomKilled"] = *status.OOMKilled
	}
}

// sortAnyStrings sorts a []any of strings in place. Node's Object.keys keeps
// insertion order, which decoded-JSON maps cannot reproduce — sorted output
// is the same deviation the 3.3 handlers documented.
func sortAnyStrings(list []any) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0; j-- {
			a, _ := list[j-1].(string)
			b, _ := list[j].(string)
			if a <= b {
				break
			}
			list[j-1], list[j] = list[j], list[j-1]
		}
	}
}
