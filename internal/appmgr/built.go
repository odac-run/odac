package appmgr

// An app ODAC builds itself: its code comes from a source (a repository, an
// uploaded archive), the builder makes odac-app-<name> from it, and that image
// runs. Everything past "the code is in a directory" is the same for every
// source and lives here once: the build, the switch, build tags, retention and
// what the record says. A source only knows how to provide its code and how to
// describe it.

import (
	"errors"
	"path/filepath"
	"strings"

	"odac/internal/api"
	"odac/internal/applog"
	"odac/internal/backup/consistency"
	"odac/internal/docker"
	"odac/internal/kernel"
	"odac/internal/ports"
	"odac/internal/report"
	"odac/internal/resources"
)

// The app types ODAC builds. An upload is deliberately not a git app without
// a URL: every path that fetches from a repository would fail on it late, or
// quietly do nothing.
const (
	typeGit    = "git"
	typeUpload = "upload"
)

// builtType reports whether apps of this record type run an image ODAC built.
func builtType(typ any) bool { return typ == typeGit || typ == typeUpload }

// codeSource provides the code of one build. The deploy calls its functions in
// the order they are listed.
type codeSource struct {
	typ      string // the record's type
	strategy string // the build log's initial strategy
	step     string // names the prepare step in messages

	// prepare puts the code in a directory the builder may write to, and
	// logs its own phases.
	prepare func(log *applog.BuildControl) (dir string, err error)
	// built runs once the image exists and before any container changes, nil
	// for nothing to do. An error fails the deploy.
	built func() error
	// describe writes what is known about the running code onto the record.
	// Caller holds cfg.Mutate.
	describe func(app map[string]any)
	// summarize stores the same in the build's summary, where a later
	// rollback reads it. Nil for nothing.
	summarize func(log *applog.BuildControl)
	// live runs once the new container serves, nil for nothing.
	live func()
	// failed cleans up after a failed create, recorded saying whether the
	// app record exists and will be started again. Nil for nothing.
	failed func(recorded bool)
	// close releases what the source holds, always called. Nil for nothing.
	close func()
}

func (s *codeSource) release() {
	if s.close != nil {
		s.close()
	}
}

// builtApp is the validated part of a create payload every source shares.
type builtApp struct {
	name      string
	cfg       map[string]any
	override  string
	kernel    *kernel.Spec
	resources *resources.Spec
	backup    *consistency.Spec
}

// parseBuiltApp validates it, before anything is fetched: an unknown
// capability is a payload bug, and finding it out after a multi-minute clone
// and build wastes both.
func (m *Manager) parseBuiltApp(cfg map[string]any) (builtApp, *api.Result) {
	spec := builtApp{cfg: cfg}
	spec.name, _ = cfg["name"].(string)
	if spec.name == "" {
		return spec, res(false, __("Missing app name"))
	}
	// Validate the app name: blocks path traversal and shell metacharacters
	// that would otherwise be interpolated into "odac-app-"+name and passed to
	// the `docker build -t` command run with host docker.sock access.
	if !validAppName(spec.name) {
		return spec, res(false, __("Invalid app name."))
	}
	var err error
	if spec.kernel, err = parseKernelRequest(cfg, nil); err != nil {
		m.clog.Log("Create: %s", err.Error())
		return spec, res(false, __("Invalid kernel configuration: %s", err.Error()))
	}
	if spec.resources, err = parseResourcesRequest(cfg, nil); err != nil {
		m.clog.Log("Create: %s", err.Error())
		return spec, res(false, __("Invalid resource configuration: %s", err.Error()))
	}
	if spec.backup, err = parseBackupRequest(cfg, nil); err != nil {
		m.clog.Log("Create: %s", err.Error())
		return spec, res(false, __("Invalid backup configuration: %s", err.Error()))
	}
	rawRuntime, hasRuntime := cfg["runtime"]
	if spec.override, _, err = parseRuntimeOverride(rawRuntime, hasRuntime); err != nil {
		m.clog.Log("Create: %s", err.Error())
		return spec, res(false, err.Error())
	}
	return spec, nil
}

// createEnv reads a create payload's env: the structured {manual, linked}
// shape or a legacy flat map. A top-level `linked` list applies only to the
// legacy shape.
func createEnv(cfg map[string]any) map[string]any {
	env, _ := cfg["env"].(map[string]any)
	linked, _ := cfg["linked"].([]any)
	var envManual any = map[string]any{}
	var envLinked any = []any{}
	if isNewEnvStructure(env) {
		if manual, _ := env["manual"].(map[string]any); manual != nil {
			envManual = manual
		}
		if l, _ := env["linked"].([]any); l != nil {
			envLinked = l
		}
	} else {
		if env != nil {
			envManual = env
		}
		if linked != nil {
			envLinked = linked
		}
	}
	return map[string]any{"manual": envManual, "linked": envLinked}
}

// createBuilt builds a new app from src and starts it. It releases src.
func (m *Manager) createBuilt(caller api.Caller, spec builtApp, src *codeSource) *api.Result {
	defer src.release()
	name := spec.name

	exists := false
	m.cfg.View(func() { exists = m.getLocked(name) != nil })
	if exists {
		return res(false, __("App %s already exists", name))
	}
	if refusal := m.lockNewName(name); refusal != nil {
		return refusal
	}
	defer m.unlockCreating(name)

	logger := m.getLoggerInstance(name)
	m.deps.Docker.RegisterBuildLogger(name, logger)
	defer m.deps.Docker.UnregisterBuildLogger(name)

	// Only the operator may take over what an earlier app of the name left.
	if appDir := filepath.Join(m.appsPath(), name); !caller.Root && leftBehind(appDir) {
		return res(false, __("The directory of an earlier app named %s is still on disk. An app may only create an app under a name that left nothing behind.", name))
	}

	if err := logger.Init(); err != nil {
		report.InstallFailed(storageFailure(err))
		return res(false, err.Error())
	}

	imageName := buildRepo(name)
	logCtrl, err := logger.NewBuildStream(generateRuntimeID("build"), map[string]any{
		"image":    imageName,
		"strategy": src.strategy,
	})
	if err != nil {
		report.InstallFailed(storageFailure(err))
		return res(false, err.Error())
	}

	recorded := false
	fail := func(err error) *api.Result {
		m.clog.Error("Create %s: Failed: %s", name, err.Error())
		logCtrl.Finalize(false)
		if src.failed != nil {
			src.failed(recorded)
		}
		return res(false, err.Error())
	}

	sourceDir, err := src.prepare(logCtrl)
	if err != nil {
		report.InstallFailed(m.prepareFailure(src.typ, err))
		return fail(err)
	}

	m.clog.Log("Create %s: Building image...", name)
	built, err := m.deps.Docker.Build(sourceDir, imageName, name, spec.override, logCtrl)
	m.trimBuildCache()
	recordBuildRuntime(logCtrl, built)
	if err != nil {
		if reason := m.buildFailure(err); reason != "" {
			report.InstallFailed(reason)
		}
		return fail(err)
	}
	if src.built != nil {
		if err := src.built(); err != nil {
			report.InstallFailed(storageFailure(err))
			return fail(err)
		}
	}
	m.clog.Log("Create %s: Build successful", name)

	// Auto-detect the port from image EXPOSE unless manually specified.
	detectedPort := 3000
	if p, present := spec.cfg["port"]; present {
		if n, ok := jsNumber(p); ok {
			detectedPort = int(n)
		}
	} else if exposed := m.deps.Docker.GetImageExposedPorts(imageName); len(exposed) > 0 {
		detectedPort = exposed[0]
		m.clog.Log("Create %s: Auto-detected port from image: %s", name, itoa(detectedPort))
	}

	var appID any
	var idNum float64
	held := false
	m.cfg.Mutate(func() {
		idNum = m.getNextIDLocked()
		// Held before the record is visible, so no operation that finds
		// the new id (restart, stop, delete) can take the app before its
		// first start.
		if held = m.reserveProcessing(idNum); !held {
			return
		}
		app := map[string]any{
			"id":      idNum,
			"name":    name,
			"type":    src.typ,
			"image":   imageName,
			"env":     createEnv(spec.cfg),
			"ports":   []any{map[string]any{"host": ports.Proxy, "container": float64(detectedPort)}},
			"active":  true,
			"created": nowMs(),
			"status":  "starting",
		}
		// The image is built, so these describe what the record now runs.
		if rt := built.Map(); rt != nil {
			app["runtime"] = rt
		}
		src.describe(app)
		applyRuntimeOverrideLocked(app, spec.override)
		spec.kernel.Apply(app)
		spec.resources.Apply(app)
		spec.backup.Apply(app)
		appID = app["id"]
		m.apps = append(m.apps, app)
		m.saveAppsLocked()
	})
	if !held {
		logCtrl.Finalize(false)
		if src.failed != nil {
			src.failed(false)
		}
		return res(false, __("App %s is already being processed.", name))
	}
	recorded = true
	m.reportHeld(idNum)

	m.hubTrigger("app.list")

	m.clog.Log("Create %s: Starting container...", name)
	logCtrl.StartPhase("start_new_container")
	if err := m.startCreatedBuiltApp(idNum); err != nil {
		if !m.appDeleted(idNum) {
			report.InstallFailed(m.startFailure(err))
		}
		return fail(err)
	}
	logCtrl.EndPhase("start_new_container", true)

	runningState := map[string]any{"status": "running", "started": nowMs()}
	// The first build is live: keep it, and drop any tag a deleted app of
	// the same name left behind, so it never becomes this app's target.
	if src.summarize != nil {
		src.summarize(logCtrl)
	}
	tagged := m.tagBuild(name, imageName, logCtrl.ID())
	if tagged {
		runningState[buildIDKey] = logCtrl.ID()
	}
	m.set(appID, runningState)
	if tagged {
		m.retainBuilds(name, logCtrl.ID(), true)
	}
	if src.live != nil {
		src.live()
	}
	m.spawn(func() {
		if scanErr := m.scanAndSaveHTTPStatus(appID); scanErr != nil {
			m.clog.Error("HTTP scan failed for %s: %s", name, scanErr.Error())
		}
	})
	m.clog.Log("Create %s: App started successfully", name)

	m.hubTrigger("app.list")

	logCtrl.Finalize(true)
	return res(true, __("App %s deployed successfully.", name))
}

// startCreatedBuiltApp starts a new app under the processing lock its create
// took before announcing it, like run does for a recipe: its release is what
// tells the pulse that a container list taken before it ended is too old to
// restart the app on.
func (m *Manager) startCreatedBuiltApp(id float64) error {
	defer m.unlockProcessing(id)
	return m.runBuiltApp(id, "")
}

// RedeployPayload carries app.redeploy's named arguments. URL, Token, Branch
// and CommitSha belong to a git app. Source belongs to an uploaded one: the
// fetched archive to deploy, "" to build the running version again. Runtime is the
// payload's raw runtime member and HasRuntime whether it was sent at all,
// because an absent member and a null one mean different things
// (parseRuntimeOverride).
type RedeployPayload struct {
	Container  string
	URL        string
	Token      string
	Branch     string
	CommitSha  string
	Source     string
	Runtime    any
	HasRuntime bool
}

// busyRefusal answers that another operation holds the app: nothing was tried,
// so the Cloud keeps the deploy queued instead of reporting it as failed.
func busyRefusal(message string) *api.Result {
	return res(false, message, map[string]any{"reason": ImageBusy})
}

// Redeploy ports App.redeploy: provide the code, rebuild and (Blue-Green)
// restart.
func (m *Manager) Redeploy(payload RedeployPayload) *api.Result {
	appName := payload.Container
	if appName == "" {
		return res(false, __("Missing container name"))
	}

	var name, typ, appImage, storedOverride string
	var idNum float64
	var storedOverrideOK bool
	found := false
	m.cfg.View(func() {
		if app := m.getLocked(appName); app != nil {
			found = true
			name, _ = app["name"].(string)
			typ, _ = app["type"].(string)
			idNum, _ = app["id"].(float64)
			appImage, _ = app["image"].(string)
			storedOverride, storedOverrideOK = storedRuntimeOverride(app)
		}
	})
	if !found {
		return res(false, __("App %s not found.", appName))
	}

	switch typ {
	case typeGit:
		if refusal := gitRedeployRefusal(payload); refusal != nil {
			return refusal
		}
	case typeUpload:
		if refusal := uploadRedeployRefusal(payload); refusal != nil {
			return refusal
		}
	default:
		return res(false, __("Redeploy is only supported for git apps."))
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

	if !m.tryLockProcessing(idNum) {
		return busyRefusal(__("App %s is already being processed.", name))
	}
	defer m.unlockProcessing(idNum)
	// A marker no operation holds is a switch a restart cut short: until
	// recoverImageChange has run, a deploy's container would be removed by it.
	// The record is copied under the lock too: an operation that ended just
	// before it may have changed which source runs.
	var pending bool
	var app map[string]any
	m.cfg.View(func() {
		if live := m.getLocked(idNum); live != nil {
			app = copyMap(live)
			pending = live[imageChangeKey] != nil
		}
	})
	if app == nil {
		return res(false, __("App %s not found.", appName))
	}
	if pending {
		return busyRefusal(__("App %s is already being processed.", name))
	}

	// Defense-in-depth: prevent path traversal before destructive fs ops.
	appsPath := m.appsPath()
	cleanBase := filepath.Clean(appsPath)
	if !strings.HasPrefix(filepath.Clean(filepath.Join(appsPath, name)), cleanBase+string(filepath.Separator)) {
		return res(false, __("Invalid application directory."))
	}

	var src *codeSource
	if typ == typeUpload {
		var refusal *api.Result
		if src, refusal = m.redeployUploadSource(name, app, payload); refusal != nil {
			return refusal
		}
	} else {
		src = m.redeployGitSource(name, app, payload)
	}
	defer src.release()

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

	m.log.Log("Redeploying app %s (type: %s)", name, typ)

	imageName := appImage
	if imageName == "" {
		imageName = buildRepo(name)
	}

	var logCtrl *applog.BuildControl
	greenName := ""
	// rebuilt: the app's image reference names the new build. stopped: the
	// old container is gone (recreate path).
	rebuilt, stopped := false, false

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
		if rebuilt && m.appDeleted(idNum) {
			m.dropAbandonedBuild(name, imageName)
		} else if rebuilt {
			previous, _ := app[buildIDKey].(string)
			m.returnToBuild(name, imageName, previous, idNum, stopped)
		}
		m.set(idNum, map[string]any{"status": "errored"})
		if errors.Is(err, docker.ErrUnsupportedRuntimeVersion) {
			return res(false, err.Error())
		}
		return res(false, __("Redeploy failed: %s", err.Error()))
	}

	// abandon ends a deploy whose app was deleted under it. The delete ran
	// beside it, so what the deploy made since then is its own to remove.
	abandon := func(phase string) *api.Result {
		logCtrl.Finalize(false)
		if rebuilt {
			m.dropAbandonedBuild(name, imageName)
		}
		return res(false, "App was deleted during "+phase+" phase.")
	}

	// Step 1: fetch the latest code (app still running -> zero downtime).
	m.set(idNum, map[string]any{"status": "updating"})

	if err := logger.Init(); err != nil {
		return fail(err)
	}

	buildID := generateRuntimeID("build")
	logCtrl, err = logger.NewBuildStream(buildID, map[string]any{
		"image":    imageName,
		"strategy": src.strategy,
	})
	if err != nil {
		return fail(err)
	}

	sourceDir, err := src.prepare(logCtrl)
	if err != nil {
		return fail(err)
	}

	if m.appDeleted(idNum) {
		return abandon(src.step)
	}

	// Step 2: rebuild the image (app still running on the old one).
	m.set(idNum, map[string]any{"status": "building"})
	built, err := m.deps.Docker.Build(sourceDir, imageName, name, override, logCtrl)
	m.trimBuildCache()
	recordBuildRuntime(logCtrl, built)
	if err != nil {
		return fail(err)
	}

	rebuilt = true

	if m.appDeleted(idNum) {
		return abandon("build")
	}
	if src.built != nil {
		if err := src.built(); err != nil {
			return fail(err)
		}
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
				return m.runBuiltApp(idNum, greenName)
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
		stopped = true
		logCtrl.EndPhase("stop_old_container", true)

		m.set(idNum, map[string]any{"active": true, "status": "starting"})

		logCtrl.StartPhase("start_new_container")
		if err := m.runBuiltApp(idNum, ""); err != nil {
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

	// A deleted app ends the switch without an error.
	if m.appDeleted(idNum) {
		return abandon("deploy")
	}

	// The build is live: keep its image for a rollback, and record what it
	// deployed in its summary, which is where a rollback reads it back.
	if src.summarize != nil {
		src.summarize(logCtrl)
	}
	tagged := m.tagBuild(name, imageName, buildID)

	// Persist updated metadata. What the record says about its code and
	// runtime describes the image now running, so it is written only here,
	// past every failure.
	recorded := false
	m.cfg.Mutate(func() {
		app := m.getLocked(idNum)
		if app == nil {
			return // deleted meanwhile
		}
		recorded = true
		if rt := built.Map(); rt != nil {
			app["runtime"] = rt
		}
		if tagged {
			app[buildIDKey] = buildID
		} else {
			// The running build has no tag a rollback could name.
			delete(app, buildIDKey)
		}
		src.describe(app)
		m.saveAppsLocked()
	})
	if !recorded {
		return abandon("deploy")
	}
	if src.live != nil {
		src.live()
	}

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

// dropAbandonedBuild removes the container, the image and the kept builds a
// deploy left under the name of an app that was deleted meanwhile, unless a new
// app took the name.
func (m *Manager) dropAbandonedBuild(name, imageName string) {
	taken := false
	m.cfg.View(func() {
		if app := m.getLocked(name); app != nil {
			taken = app["_deleted"] != true
		}
	})
	m.mu.Lock()
	taken = taken || m.creating[name]
	m.mu.Unlock()
	if taken {
		return
	}
	m.deps.Docker.Stop(name)
	m.deps.Docker.Remove(name)
	m.removeBuildTags(name)
	m.deps.Docker.RemoveImage(imageName)
}

// returnToBuild undoes what a failed redeploy did to the version that was live.
// The build already moved the app's image reference, so without this the next
// restart or respawn would start the version that just failed. With stopped the
// old container is gone too, and is started again from its kept image.
func (m *Manager) returnToBuild(name, imageName, previous string, id float64, stopped bool) {
	if !validBuildID(previous) {
		return // nothing kept to go back to
	}
	if err := m.deps.Docker.TagImage(buildRef(name, previous), imageName); err != nil {
		m.log.Error("Could not return %s to build %s: %s", name, previous, err.Error())
		return
	}
	// The failed build has no name left. Its container, if it still exists,
	// keeps it until the next deploy's sweep.
	defer m.deps.Docker.PruneDanglingImages()
	if !stopped {
		return
	}
	if err := m.runBuiltApp(id, ""); err != nil {
		m.log.Error("Could not start build %s of %s again: %s", previous, name, err.Error())
		return
	}
	m.log.Log("Returned %s to build %s", name, previous)
	m.proxySync()
}
