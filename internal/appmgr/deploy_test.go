package appmgr

// Deploy.js spec tests. Node covers ~14% of Deploy.js, so these pin the
// behavior from the line-by-line read (PLAN 3.4 trap note): green readiness
// gating, the switch order, rename retries, artifact sweeps.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"odac/internal/api"
	"odac/internal/docker"
	"odac/internal/gpu"
)

// gitAppWithDomain builds a fixture whose single git app has a routed domain
// (the ZDD gate).
func gitAppWithDomain(t *testing.T) *fixture {
	fx := newFixture(t, []any{map[string]any{
		"id": float64(1), "name": "web", "type": "git", "image": "odac-app-web",
		"url":   "https://github.com/a/b.git",
		"ports": []any{map[string]any{"host": "proxy", "container": float64(3000)}},
	}})
	fx.cfg.Mutate(func() {
		fx.cfg.Set("domains", map[string]any{"example.com": map[string]any{"appId": "web"}})
	})
	fx.setHTTPPorts(3000)
	return fx
}

// The GPU request lives in the app config, so every later start has to read
// it back. Miss this and a GPU app takes the card on create and silently
// loses it on the first restart — the container comes up healthy on the CPU
// and nothing in the system says why inference crawled. Both restart shapes
// are covered: the standard stop-then-start of a catalog container, and the
// Blue-Green green container of a git app.
func TestRestartKeepsGPU(t *testing.T) {
	nvidia := map[string]any{"vendor": "nvidia", "runtime": "nvidia", "count": "all"}

	t.Run("container", func(t *testing.T) {
		fx := newFixture(t, []any{map[string]any{
			"id": float64(1), "name": "comfyui", "type": "container",
			"image": "x/comfyui:cuda", "gpu": nvidia,
		}})

		if r := fx.m.Restart(float64(1)); !r.Status {
			t.Fatalf("restart failed: %v", r.Message)
		}
		fx.waitIdle(t)

		if got := fx.dock.runCallCount(); got != 1 {
			t.Fatalf("runApp calls = %d", got)
		}
		if spec := fx.dock.runCallAt(0).options.GPU; spec == nil || spec.Runtime != gpu.RuntimeNvidia {
			t.Fatalf("restarted container lost the GPU: %+v", spec)
		}
	})

	t.Run("blue-green", func(t *testing.T) {
		fx := gitAppWithDomain(t)
		fx.cfg.Mutate(func() {
			if app := fx.m.getLocked(float64(1)); app != nil {
				app["gpu"] = nvidia
			}
		})

		if r := fx.m.Restart(float64(1)); !r.Status {
			t.Fatalf("restart failed: %v", r.Message)
		}
		fx.waitIdle(t)

		if got := fx.dock.runCallCount(); got != 1 {
			t.Fatalf("runApp calls = %d", got)
		}
		green := fx.dock.runCallAt(0)
		if !strings.HasPrefix(green.name, "web-green-") {
			t.Fatalf("green name = %q", green.name)
		}
		if green.options.GPU == nil || green.options.GPU.Runtime != gpu.RuntimeNvidia {
			t.Fatalf("green container lost the GPU: %+v", green.options.GPU)
		}
	})
}

func TestBlueGreenRestartSwitchesContainers(t *testing.T) {
	fx := gitAppWithDomain(t)

	r := fx.m.Restart(float64(1))
	if !r.Status {
		t.Fatalf("restart failed: %v", r.Message)
	}
	if !strings.Contains(jsString(r.Message), "zero-downtime") {
		t.Fatalf("message = %q", jsString(r.Message))
	}
	fx.waitIdle(t)

	fx.dock.mu.Lock()
	defer fx.dock.mu.Unlock()

	// Green container ran under a temporary name.
	if len(fx.dock.runCalls) != 1 {
		t.Fatalf("runApp calls = %d", len(fx.dock.runCalls))
	}
	greenName := fx.dock.runCalls[0].name
	if !strings.HasPrefix(greenName, "web-green-") || !greenSuffix.MatchString(greenName) {
		t.Fatalf("green name = %q", greenName)
	}

	// The blue container was stopped+removed, green renamed into its place.
	if len(fx.dock.renames) != 1 || fx.dock.renames[0] != [2]string{greenName, "web"} {
		t.Fatalf("renames = %v", fx.dock.renames)
	}
	stoppedWeb := false
	for _, s := range fx.dock.stopped {
		if s == "web" {
			stoppedWeb = true
		}
	}
	if !stoppedWeb {
		t.Fatalf("blue container not stopped: %v", fx.dock.stopped)
	}

	// activeContainerId cleared after the successful rename.
	if acid, present := fx.app(0)["activeContainerId"]; !present || acid != nil {
		t.Fatalf("activeContainerId = %v (present=%v)", acid, present)
	}
}

func TestBlueGreenAbortsWhenGreenNeverListens(t *testing.T) {
	fx := gitAppWithDomain(t)
	// Only the blue app's name gets listening ports; the green container
	// never binds -> readiness must fail and the green gets cleaned up.
	fx.dock.setListening("web", []int{3000})

	r := fx.m.Restart(float64(1))
	if r.Status {
		t.Fatal("expected failure")
	}
	if !strings.Contains(jsString(r.Message), "Failed to restart app web") {
		t.Fatalf("message = %q", jsString(r.Message))
	}
	fx.waitIdle(t)

	fx.dock.mu.Lock()
	defer fx.dock.mu.Unlock()
	greenName := fx.dock.runCalls[0].name
	removedGreen := false
	for _, rm := range fx.dock.removed {
		if rm == greenName {
			removedGreen = true
		}
	}
	if !removedGreen {
		t.Fatalf("green not removed: %v", fx.dock.removed)
	}
	// The blue container must NOT have been stopped — uptime maintained.
	for _, s := range fx.dock.stopped {
		if s == "web" {
			t.Fatalf("blue container stopped on aborted deploy: %v", fx.dock.stopped)
		}
	}
	if len(fx.dock.renames) != 0 {
		t.Fatalf("unexpected rename: %v", fx.dock.renames)
	}
}

func TestBlueGreenAbortsWhenGreenFailsHTTPProbe(t *testing.T) {
	fx := gitAppWithDomain(t)
	fx.setHTTPPorts() // TCP listens (default), but nothing answers HTTP

	r := fx.m.Restart(float64(1))
	if r.Status {
		t.Fatal("expected failure")
	}
	fx.waitIdle(t)

	// Status marked errored (Restart's catch).
	// Note: status is ephemeral, but the working set keeps it until the
	// next Check reload — read it through the manager, not the store.
	fx.cfg.View(func() {
		app := fx.m.getLocked(float64(1))
		if app["status"] != "errored" {
			t.Fatalf("status = %v", app["status"])
		}
	})
}

func TestBlueGreenRenameFailureKeepsActiveContainerID(t *testing.T) {
	fx := gitAppWithDomain(t)
	fx.dock.mu.Lock()
	fx.dock.renameErr = errTest
	fx.dock.mu.Unlock()

	r := fx.m.Restart(float64(1))
	// The deploy itself still succeeds — ZDD persists with the green name.
	if !r.Status {
		t.Fatalf("restart failed: %v", r.Message)
	}
	fx.waitIdle(t)

	acid, _ := fx.app(0)["activeContainerId"].(string)
	if !strings.HasPrefix(acid, "web-green-") {
		t.Fatalf("activeContainerId = %q", acid)
	}
}

func TestStandardRestartForAppWithoutDomains(t *testing.T) {
	fx := newFixture(t, []any{map[string]any{
		"id": float64(1), "name": "plain", "type": "container", "image": "app", "active": true,
	}})

	r := fx.m.Restart(float64(1))
	if !r.Status {
		t.Fatalf("restart failed: %v", r.Message)
	}
	if strings.Contains(jsString(r.Message), "zero-downtime") {
		t.Fatalf("standard restart took the ZDD path: %q", jsString(r.Message))
	}
	fx.waitIdle(t)

	fx.dock.mu.Lock()
	defer fx.dock.mu.Unlock()
	// Stop first, then a fresh run under the app's own name.
	if len(fx.dock.stopped) == 0 || fx.dock.stopped[0] != "plain" {
		t.Fatalf("stopped = %v", fx.dock.stopped)
	}
	if len(fx.dock.runCalls) != 1 || fx.dock.runCalls[0].name != "plain" {
		t.Fatalf("runCalls = %v", fx.dock.runCalls)
	}
}

// A host-networked app owns its port host-wide, so a green container would
// die on bind and every deploy would abort on the readiness probe. The ZDD
// gate must decline it up front and recreate in place instead — domains or
// not.
func TestHostNetworkSkipsBlueGreen(t *testing.T) {
	t.Run("restart recreates in place", func(t *testing.T) {
		fx := gitAppWithDomain(t)
		fx.cfg.Mutate(func() {
			if app := fx.m.getLocked(float64(1)); app != nil {
				app["networkMode"] = "host"
			}
		})

		r := fx.m.Restart(float64(1))
		if !r.Status {
			t.Fatalf("restart failed: %v", r.Message)
		}
		if strings.Contains(jsString(r.Message), "zero-downtime") {
			t.Fatalf("host-mode restart took the ZDD path: %q", jsString(r.Message))
		}
		fx.waitIdle(t)

		fx.dock.mu.Lock()
		defer fx.dock.mu.Unlock()
		if len(fx.dock.runCalls) != 1 || fx.dock.runCalls[0].name != "web" {
			t.Fatalf("runCalls = %v, want a single in-place run named web", fx.dock.runCalls)
		}
		if len(fx.dock.renames) != 0 {
			t.Fatalf("renames = %v, want none without a green container", fx.dock.renames)
		}
	})

	t.Run("bridge app with the same shape still gets ZDD", func(t *testing.T) {
		fx := gitAppWithDomain(t)
		if r := fx.m.Restart(float64(1)); !r.Status {
			t.Fatalf("restart failed: %v", r.Message)
		}
		fx.waitIdle(t)

		fx.dock.mu.Lock()
		defer fx.dock.mu.Unlock()
		if len(fx.dock.runCalls) != 1 || !strings.HasPrefix(fx.dock.runCalls[0].name, "web-green-") {
			t.Fatalf("runCalls = %v, want a green container", fx.dock.runCalls)
		}
	})
}

// A published host port can only be held by one container and Docker cannot add
// a binding to a running one, so a green container would fail on "port is
// already allocated" and every deploy of the app would abort.
func TestPublishedPortSkipsBlueGreen(t *testing.T) {
	fx := gitAppWithDomain(t)
	fx.cfg.Mutate(func() {
		if app := fx.m.getLocked(float64(1)); app != nil {
			app["ports"] = []any{
				map[string]any{"host": "proxy", "container": float64(3000)},
				map[string]any{"host": float64(8730), "container": float64(8730), "public": true},
			}
		}
	})

	r := fx.m.Restart(float64(1))
	if !r.Status {
		t.Fatalf("restart failed: %v", r.Message)
	}
	if strings.Contains(jsString(r.Message), "zero-downtime") {
		t.Fatalf("published-port restart took the ZDD path: %q", jsString(r.Message))
	}
	fx.waitIdle(t)

	fx.dock.mu.Lock()
	defer fx.dock.mu.Unlock()
	if len(fx.dock.runCalls) != 1 || fx.dock.runCalls[0].name != "web" {
		t.Fatalf("runCalls = %v, want a single in-place run named web", fx.dock.runCalls)
	}
	if got := fx.dock.runCalls[0].options.Ports; len(got) != 1 {
		t.Fatalf("published ports = %v", got)
	}
	if len(fx.dock.renames) != 0 {
		t.Fatalf("renames = %v, want none without a green container", fx.dock.renames)
	}
}

func TestRestartRejectsConcurrentProcessing(t *testing.T) {
	fx := newFixture(t, []any{map[string]any{
		"id": float64(1), "name": "busy", "type": "container", "image": "app",
	}})
	fx.m.mu.Lock()
	fx.m.processing[1] = true
	fx.m.mu.Unlock()

	r := fx.m.Restart(float64(1))
	if r.Status || !strings.Contains(jsString(r.Message), "already being processed") {
		t.Fatalf("r = %+v", r)
	}
}

// The Cloud keeps a busy deploy queued; any other refusal ends it as failed.
func TestRedeployOfAHeldAppAnswersBusy(t *testing.T) {
	fx := newFixture(t, []any{map[string]any{
		"id": float64(1), "name": "web", "type": "git", "image": "odac-app-web",
	}})
	fx.m.mu.Lock()
	fx.m.processing[1] = true
	fx.m.mu.Unlock()

	r := fx.m.Redeploy(RedeployPayload{Container: "web", URL: "https://github.com/a/b.git"})
	data, _ := r.Data.(map[string]any)
	if r.Status || data["reason"] != ImageBusy {
		t.Fatalf("r = %+v", r)
	}
}

func TestDeleteSweepsGreenCompanions(t *testing.T) {
	green := "web-green-1751234567890_abcd1234"
	fx := newFixture(t, []any{map[string]any{
		"id": float64(1), "name": "web", "type": "git",
		"activeContainerId": green,
	}})
	// A second ghost green is still visible to Docker.
	ghost := "web-green-1751234567891_deadbeef"
	fx.dock.mu.Lock()
	fx.dock.containers = []docker.ContainerInfo{{Names: []string{"/" + ghost}}}
	fx.dock.mu.Unlock()

	r := fx.m.Delete(api.Operator, float64(1), true)
	if !r.Status {
		t.Fatalf("delete failed: %v", r.Message)
	}

	fx.dock.mu.Lock()
	defer fx.dock.mu.Unlock()
	removed := map[string]bool{}
	for _, rm := range fx.dock.removed {
		removed[rm] = true
	}
	if !removed["web"] || !removed[green] || !removed[ghost] {
		t.Fatalf("removed = %v", fx.dock.removed)
	}
}

func TestCleanupStaleGreenLogsSweepsOrphans(t *testing.T) {
	fx := newFixture(t, []any{})
	orphan := filepath.Join(fx.m.logsRoot, "old-green-1751234567890_abcd1234")
	keeper := filepath.Join(fx.m.logsRoot, "normal-app")
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(keeper, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := fx.m.CleanupStaleGreenLogs(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatal("orphan green log dir survived")
	}
	if _, err := os.Stat(keeper); err != nil {
		t.Fatal("normal app log dir was swept")
	}
}

func TestRedeployWithDomainsUsesBlueGreen(t *testing.T) {
	fx := gitAppWithDomain(t)

	r := fx.m.Redeploy(RedeployPayload{Container: "web"})
	if !r.Status {
		t.Fatalf("redeploy failed: %v", r.Message)
	}
	fx.waitIdle(t)

	fx.dock.mu.Lock()
	defer fx.dock.mu.Unlock()
	// Fresh clone (no .git in the temp dir) + build + green run + rename.
	if len(fx.dock.cloneCalls) != 1 {
		t.Fatalf("cloneCalls = %v", fx.dock.cloneCalls)
	}
	if len(fx.dock.buildCalls) != 1 || fx.dock.buildCalls[0] != "odac-app-web" {
		t.Fatalf("buildCalls = %v", fx.dock.buildCalls)
	}
	if len(fx.dock.renames) != 1 || fx.dock.renames[0][1] != "web" {
		t.Fatalf("renames = %v", fx.dock.renames)
	}
	// Dangling layers from the rebuild's retag are swept after the switch.
	if !fx.dock.prunedImages {
		t.Fatal("dangling images not pruned after successful redeploy")
	}
	// Cache purged for the app after the switch.
	fx.proxy.mu.Lock()
	defer fx.proxy.mu.Unlock()
	if len(fx.proxy.purges) == 0 {
		t.Fatal("proxy cache not purged")
	}
}

// ---- delete cancellation (dev 8a399e6 + a4c6285; Node shipped these
// checkpoints without jest coverage — these tests are the spec) ----

// TestDeleteAbortsInFlightRunApp: a delete lands while runApp is under way —
// the isCancelled callback flips, the container never starts and no runtime
// logger is attached to the corpse.
func TestDeleteAbortsInFlightRunApp(t *testing.T) {
	fx := newFixture(t, []any{map[string]any{
		"id": float64(1), "name": "victim", "type": "container", "image": "app",
		"active": true, "status": "running",
	}})

	block := make(chan struct{})
	fx.dock.mu.Lock()
	fx.dock.runBlock = block
	fx.dock.mu.Unlock()

	fx.m.Check()
	waitFor(t, "run to reach runApp", func() bool { return fx.dock.runCallCount() == 1 })

	r := fx.m.Delete(api.Operator, float64(1), false)
	if !r.Status {
		t.Fatalf("delete failed: %v", r.Message)
	}

	if call := fx.dock.runCallAt(0); call.isCancelled == nil || !call.isCancelled() {
		t.Fatal("isCancelled must report true after delete")
	}

	close(block)
	fx.waitIdle(t)

	if fx.dock.IsRunning("victim") {
		t.Fatal("cancelled container reported running")
	}
	fx.m.mu.Lock()
	_, hasStream := fx.m.logStreams["victim"]
	fx.m.mu.Unlock()
	if hasStream {
		t.Fatal("log stream attached to a deleted app")
	}
	if fx.appCount() != 0 {
		t.Fatalf("app not removed: %d left", fx.appCount())
	}
}

// TestRunSkipsWhenFlaggedDeleted: the pre-runApp checkpoint — a flagged app
// never reaches Docker, and the flag itself never reaches persisted config.
func TestRunSkipsWhenFlaggedDeleted(t *testing.T) {
	fx := newFixture(t, []any{map[string]any{
		"id": float64(1), "name": "flagged", "type": "container", "image": "app", "active": true,
	}})
	fx.cfg.Mutate(func() {
		fx.m.getLocked(float64(1))["_deleted"] = true
	})

	fx.m.run(float64(1), nil)
	fx.waitIdle(t)

	if got := fx.dock.runCallCount(); got != 0 {
		t.Fatalf("runApp called %d times for a deleted app", got)
	}

	// _deleted is ephemeral (Go deviation: saveApps strips it so a crash in
	// the delete window can never brick the app on disk).
	fx.m.set(float64(1), map[string]any{"status": "stopped"}) // forces a save
	if _, present := fx.app(0)["_deleted"]; present {
		t.Fatal("_deleted leaked into persisted config")
	}
}

func TestRedeployAbortsWhenDeletedDuringGitFetch(t *testing.T) {
	fx := gitAppWithDomain(t)
	// A .git dir routes redeploy through FetchRepo instead of a fresh clone.
	if err := os.MkdirAll(filepath.Join(fx.m.appsPath(), "web", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	fx.dock.mu.Lock()
	fx.dock.fetchHook = func() { fx.m.Delete(api.Operator, float64(1), false) }
	fx.dock.mu.Unlock()

	r := fx.m.Redeploy(RedeployPayload{Container: "web"})
	if r.Status || jsString(r.Message) != "App was deleted during git fetch phase." {
		t.Fatalf("r = %v %q", r.Status, jsString(r.Message))
	}
	fx.waitIdle(t)

	fx.dock.mu.Lock()
	defer fx.dock.mu.Unlock()
	if len(fx.dock.buildCalls) != 0 {
		t.Fatalf("build ran after abort: %v", fx.dock.buildCalls)
	}
}

func TestRedeployAbortsWhenDeletedDuringBuild(t *testing.T) {
	fx := gitAppWithDomain(t)
	fx.dock.mu.Lock()
	fx.dock.buildHook = func() { fx.m.Delete(api.Operator, float64(1), false) }
	fx.dock.mu.Unlock()

	r := fx.m.Redeploy(RedeployPayload{Container: "web"})
	if r.Status || jsString(r.Message) != "App was deleted during build phase." {
		t.Fatalf("r = %v %q", r.Status, jsString(r.Message))
	}
	fx.waitIdle(t)

	fx.dock.mu.Lock()
	defer fx.dock.mu.Unlock()
	if len(fx.dock.runCalls) != 0 || len(fx.dock.renames) != 0 {
		t.Fatalf("deploy proceeded after abort: %v %v", fx.dock.runCalls, fx.dock.renames)
	}
}

// The delete removed what existed when it ran. A deploy that finishes after it
// must not leave its image behind or report success.
func TestRedeployLeavesNothingOfADeletedApp(t *testing.T) {
	remove := func(fx *fixture) func(string) {
		return func(string) { fx.m.Delete(api.Operator, float64(1), false) }
	}
	for name, arrange := range map[string]func(*fixture){
		"during the build": func(fx *fixture) { fx.dock.buildHook = func() { remove(fx)("") } },
		"during the start": func(fx *fixture) { fx.dock.runHook = remove(fx) },
	} {
		t.Run(name, func(t *testing.T) {
			fx := gitAppWithDomain(t)
			fx.dock.buildImageID = "sha256:new"
			arrange(fx)
			if r := fx.m.Redeploy(RedeployPayload{Container: "web"}); r.Status {
				t.Errorf("a deleted app was redeployed: %v", r.Message)
			}
			fx.waitIdle(t)
			fx.dock.mu.Lock()
			defer fx.dock.mu.Unlock()
			for ref := range fx.dock.images {
				if strings.HasPrefix(ref, "odac-app-web") {
					t.Errorf("%s was left behind", ref)
				}
			}
		})
	}
}

// TestBlueGreenEntryGuardWhenFlaggedDeleted: performBlueGreenDeploy bails at
// entry — the green container is never started.
func TestBlueGreenEntryGuardWhenFlaggedDeleted(t *testing.T) {
	fx := gitAppWithDomain(t)
	fx.cfg.Mutate(func() {
		fx.m.getLocked(float64(1))["_deleted"] = true
	})

	// Node quirk preserved: the abort is silent, Restart still reports the
	// zero-downtime success message.
	r := fx.m.Restart(float64(1))
	if !r.Status {
		t.Fatalf("restart = %v %v", r.Status, r.Message)
	}
	fx.waitIdle(t)

	if got := fx.dock.runCallCount(); got != 0 {
		t.Fatalf("green container started for a deleted app: %d runs", got)
	}
}

// TestBlueGreenAbortsAfterGreenStartWhenDeleted: the delete lands while the
// green container is coming up — the green is stopped, removed and its
// artifacts swept; nothing is renamed.
func TestBlueGreenAbortsAfterGreenStartWhenDeleted(t *testing.T) {
	fx := gitAppWithDomain(t)
	fx.dock.mu.Lock()
	fx.dock.runHook = func(string) { fx.m.Delete(api.Operator, float64(1), false) }
	fx.dock.mu.Unlock()

	r := fx.m.Redeploy(RedeployPayload{Container: "web"})
	if r.Status {
		t.Fatalf("redeploy = %v %v", r.Status, r.Message)
	}
	fx.waitIdle(t)

	fx.dock.mu.Lock()
	defer fx.dock.mu.Unlock()
	if len(fx.dock.runCalls) != 1 {
		t.Fatalf("runCalls = %v", fx.dock.runCalls)
	}
	greenName := fx.dock.runCalls[0].name
	stopped, removed := false, false
	for _, s := range fx.dock.stopped {
		if s == greenName {
			stopped = true
		}
	}
	for _, rm := range fx.dock.removed {
		if rm == greenName {
			removed = true
		}
	}
	if !stopped || !removed {
		t.Fatalf("green not cleaned: stopped=%v removed=%v", fx.dock.stopped, fx.dock.removed)
	}
	if len(fx.dock.renames) != 0 {
		t.Fatalf("rename after abort: %v", fx.dock.renames)
	}
}

// TestBlueGreenAbortsBeforeRenameWhenDeleted: the delete lands in the switch
// window (blue already stopped) — the green must NOT be renamed into the
// deleted app's name.
func TestBlueGreenAbortsBeforeRenameWhenDeleted(t *testing.T) {
	fx := gitAppWithDomain(t)
	deleted := false
	fx.dock.mu.Lock()
	fx.dock.stopHook = func(name string) {
		// Fires on the deploy's own Stop(web); the nested Stop from Delete
		// re-enters on the same goroutine — the flag stops the recursion.
		if name == "web" && !deleted {
			deleted = true
			fx.m.Delete(api.Operator, float64(1), false)
		}
	}
	fx.dock.mu.Unlock()

	r := fx.m.Redeploy(RedeployPayload{Container: "web"})
	if r.Status {
		t.Fatalf("redeploy = %v %v", r.Status, r.Message)
	}
	fx.waitIdle(t)

	fx.dock.mu.Lock()
	defer fx.dock.mu.Unlock()
	if len(fx.dock.renames) != 0 {
		t.Fatalf("deleted app's green was renamed: %v", fx.dock.renames)
	}
	greenName := fx.dock.runCalls[0].name
	removedGreen := false
	for _, rm := range fx.dock.removed {
		if rm == greenName {
			removedGreen = true
		}
	}
	if !removedGreen {
		t.Fatalf("green not removed: %v", fx.dock.removed)
	}
}

func TestStopEndsAppAndLogStream(t *testing.T) {
	fx := newFixture(t, []any{map[string]any{
		"id": float64(1), "name": "web", "type": "container", "image": "app", "active": true,
	}})
	fx.checkAndSettle(t) // start it (attaches a log stream)

	r := fx.m.Stop(float64(1))
	if !r.Status {
		t.Fatalf("stop failed: %v", r.Message)
	}

	app := fx.app(0)
	if app["active"] != false {
		t.Fatalf("active = %v", app["active"])
	}
	fx.m.mu.Lock()
	_, hasStream := fx.m.logStreams["web"]
	fx.m.mu.Unlock()
	if hasStream {
		t.Fatal("log stream not cleaned up")
	}

	// Second stop: the working set still holds the ephemeral status.
	r2 := fx.m.Stop(float64(1))
	if !r2.Status || !strings.Contains(jsString(r2.Message), "already stopped") {
		t.Fatalf("r2 = %+v", r2)
	}
}

func TestStartResumesStoppedApp(t *testing.T) {
	fx := newFixture(t, []any{map[string]any{
		"id": float64(1), "name": "web", "type": "container", "image": "app", "active": true,
	}})
	fx.checkAndSettle(t) // start it

	if r := fx.m.Stop(float64(1)); !r.Status {
		t.Fatalf("stop failed: %v", r.Message)
	}
	if app := fx.app(0); app["active"] != false {
		t.Fatalf("active after stop = %v", app["active"])
	}

	r := fx.m.Start(float64(1))
	if !r.Status {
		t.Fatalf("start failed: %v", r.Message)
	}
	fx.waitIdle(t)

	if app := fx.app(0); app["active"] != true {
		t.Fatalf("active after start = %v", app["active"])
	}
	if got := fx.dock.runCallCount(); got != 2 {
		t.Fatalf("runApp calls = %d, want 2 (initial start + resume)", got)
	}

	// Starting an already-running app is a no-op: no extra run call.
	r2 := fx.m.Start(float64(1))
	if !r2.Status || !strings.Contains(jsString(r2.Message), "already running") {
		t.Fatalf("r2 = %+v", r2)
	}
	if got := fx.dock.runCallCount(); got != 2 {
		t.Fatalf("runApp calls after redundant start = %d, want 2", got)
	}
}

func TestStartUnknownApp(t *testing.T) {
	fx := newFixture(t, nil)
	r := fx.m.Start(float64(99))
	if r.Status {
		t.Fatal("expected failure for unknown app")
	}
	if !strings.Contains(jsString(r.Message), "not found") {
		t.Fatalf("message = %q", jsString(r.Message))
	}
}

// fakeSnapshotter records when a deploy starts its snapshot and when it
// waits for it, with what the deploy had done by then.
type fakeSnapshotter struct {
	fx       *fixture
	mu       sync.Mutex
	events   []string
	canceled bool
}

func (s *fakeSnapshotter) BeforeDeploy(app, event string) (DeploySnapshot, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "start "+app+" "+event)
	return s, ""
}

func (s *fakeSnapshotter) BeforeDelete(app string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, "delete "+app)
	return "snapshot of " + app
}

func (s *fakeSnapshotter) Wait(limit time.Duration) (string, string) {
	s.fx.dock.mu.Lock()
	builds := len(s.fx.dock.buildCalls)
	s.fx.dock.mu.Unlock()
	runs := s.fx.dock.runCallCount()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, fmt.Sprintf("wait builds=%d runs=%d limit=%s", builds, runs, limit))
	return "", "Deploying without a snapshot: it did not finish in time."
}

func (s *fakeSnapshotter) Cancel() {
	s.mu.Lock()
	s.canceled = true
	s.mu.Unlock()
}

// The snapshot starts with the deploy and is waited for after the build,
// before the green container starts; one that is not ready does not stop
// the deploy.
func TestRedeployWaitsForItsSnapshotBeforeTheNewContainer(t *testing.T) {
	fx := gitAppWithDomain(t)
	snap := &fakeSnapshotter{fx: fx}
	fx.m.SetSnapshotter(snap)
	r := fx.m.Redeploy(RedeployPayload{Container: "web"})
	if !r.Status {
		t.Fatalf("redeploy failed: %v", r.Message)
	}
	fx.waitIdle(t)
	snap.mu.Lock()
	defer snap.mu.Unlock()
	if !slices.Equal(snap.events, []string{"start web deploy", "wait builds=1 runs=0 limit=0s"}) {
		t.Fatalf("events %v", snap.events)
	}
	fx.dock.mu.Lock()
	defer fx.dock.mu.Unlock()
	if len(fx.dock.renames) != 1 {
		t.Fatal("a snapshot that was not ready stopped the deploy")
	}
}

// A delete takes its snapshot first; a restore removing an app it made
// does not.
func TestDeleteTakesASnapshotFirst(t *testing.T) {
	fx := newFixture(t, []any{
		map[string]any{"id": float64(1), "name": "victim", "type": "container", "image": "app"},
		map[string]any{"id": float64(2), "name": "copy", "type": "container", "image": "app"},
	})
	snap := &fakeSnapshotter{fx: fx}
	fx.m.SetSnapshotter(snap)
	if r := fx.m.Delete(api.Operator, float64(1), false); !r.Status {
		t.Fatal(r.Message)
	}
	if err := fx.m.DeleteRestoredApp("copy"); err != nil {
		t.Fatal(err)
	}
	snap.mu.Lock()
	defer snap.mu.Unlock()
	if !slices.Equal(snap.events, []string{"delete victim"}) {
		t.Fatalf("events %v", snap.events)
	}
}

// TestCleanupGreenArtifactsEndsTheGreensLogStream: dropping the stream
// from the map without ending it left its goroutine and its log file open.
func TestCleanupGreenArtifactsEndsTheGreensLogStream(t *testing.T) {
	fx := newFixture(t, nil)
	green := "web-green-1700000000000_abcdef12"
	stopped := false
	fx.m.mu.Lock()
	fx.m.logStreams[green] = &runtimeStream{stopStream: func() { stopped = true }}
	fx.m.mu.Unlock()
	fx.m.cleanupGreenArtifacts(green)
	if !stopped {
		t.Fatal("the green's log stream was left running")
	}
}
