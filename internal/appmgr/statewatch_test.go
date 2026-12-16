package appmgr

import (
	"context"
	"sync"
	"testing"
	"time"

	"odac/internal/docker"
)

// WatchContainers parks until the watch is stopped, like the real reader.
func (f *fakeDocker) WatchContainers(ctx context.Context, fn func(docker.ContainerEvent)) {
	f.mu.Lock()
	f.watchFn = fn
	f.watchCalls++
	f.watching++
	f.mu.Unlock()
	<-ctx.Done()
	f.mu.Lock()
	f.watching--
	f.mu.Unlock()
}

// emit delivers an engine event to the current subscriber.
func (f *fakeDocker) emit(t *testing.T, ev docker.ContainerEvent) {
	t.Helper()
	waitFor(t, "a container event subscriber", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.watching > 0
	})
	f.mu.Lock()
	fn := f.watchFn
	f.mu.Unlock()
	fn(ev)
}

// fakeWindow stands in for time.AfterFunc: armed windows wait for fire.
type fakeWindow struct {
	mu    sync.Mutex
	armed []*fakeTimer
}

type fakeTimer struct {
	fn      func()
	stopped bool
}

func (t *fakeTimer) Stop() bool {
	t.stopped = true
	return true
}

func (w *fakeWindow) after(_ time.Duration, fn func()) stopTimer {
	w.mu.Lock()
	defer w.mu.Unlock()
	t := &fakeTimer{fn: fn}
	w.armed = append(w.armed, t)
	return t
}

func (w *fakeWindow) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.armed)
}

// fire runs the n-th armed window's callback, as the timer would.
func (w *fakeWindow) fire(n int) {
	w.mu.Lock()
	t := w.armed[n]
	w.mu.Unlock()
	t.fn()
}

func newTestPush() (*statePush, *fakeWindow, *int) {
	w := &fakeWindow{}
	pushes := 0
	p := &statePush{window: statePushWindow, after: w.after, fire: func() { pushes++ }}
	return p, w, &pushes
}

// A burst of changes collapses into one push at the window's trailing edge,
// and a change after it opens the next window: the final state always goes
// out, a crash loop never floods.
func TestStatePushCoalesces(t *testing.T) {
	p, w, pushes := newTestPush()
	p.start()

	for range 50 {
		p.request()
	}
	if w.count() != 1 || *pushes != 0 {
		t.Fatalf("burst armed %d windows and pushed %d times, want 1 and 0", w.count(), *pushes)
	}
	w.fire(0)
	if *pushes != 1 {
		t.Fatalf("pushes after the window = %d, want 1", *pushes)
	}

	p.request()
	p.request()
	if w.count() != 2 {
		t.Fatalf("a change after the push armed %d windows in all, want 2", w.count())
	}
	w.fire(1)
	if *pushes != 2 {
		t.Fatalf("pushes = %d, want 2", *pushes)
	}
}

// Nothing is pushed before start or after stop, and a window armed before a
// stop never fires for the next start (the updater's rollback re-runs it).
func TestStatePushStopDropsPending(t *testing.T) {
	p, w, pushes := newTestPush()
	p.request()
	if w.count() != 0 {
		t.Fatal("a stopped push armed a window")
	}

	p.start()
	p.request()
	p.stop()
	if !w.armed[0].stopped {
		t.Error("stop left the pending window armed")
	}
	p.start()
	w.fire(0) // the old timer raced the stop
	if *pushes != 0 {
		t.Fatalf("a window from before the stop pushed")
	}
	p.request()
	if w.count() != 2 {
		t.Fatalf("windows = %d, want a fresh one after restart", w.count())
	}
	w.fire(1)
	if *pushes != 1 {
		t.Fatalf("pushes = %d, want 1", *pushes)
	}
}

func newWatchFixture(t *testing.T) (*fixture, *fakeWindow) {
	t.Helper()
	fx := newFixture(t, []any{
		map[string]any{"id": float64(1), "name": "web", "type": "container", "image": "nginx", "active": true},
	})
	w := &fakeWindow{}
	fx.m.push.after = w.after
	return fx, w
}

func (fx *fixture) appListTriggers() int {
	fx.hub.mu.Lock()
	defer fx.hub.mu.Unlock()
	n := 0
	for _, e := range fx.hub.triggers {
		if e == "app.list" {
			n++
		}
	}
	return n
}

// An app container's die/oom/start pushes app.list once per window; other
// containers (build sandboxes, greens, helpers) never do, a resync always
// does, and Stop ends the subscription.
func TestStateWatchPushesOnAppContainerEvents(t *testing.T) {
	fx, w := newWatchFixture(t)
	watch := fx.m.StateWatch()
	watch.Start()
	watch.Start() // idempotent

	fx.dock.emit(t, docker.ContainerEvent{Name: "odac-build-web", Action: "die"})
	fx.dock.emit(t, docker.ContainerEvent{Name: "web-green-1752192000000_abcdef01", Action: "start"})
	if w.count() != 0 {
		t.Fatal("a non-app container armed a push")
	}

	fx.dock.emit(t, docker.ContainerEvent{Name: "web", Action: "die"})
	fx.dock.emit(t, docker.ContainerEvent{Name: "web", Action: "oom"})
	fx.dock.emit(t, docker.ContainerEvent{Name: "web", Action: "start"})
	if w.count() != 1 {
		t.Fatalf("windows = %d, want 1 for the burst", w.count())
	}
	w.fire(0)
	if got := fx.appListTriggers(); got != 1 {
		t.Fatalf("app.list pushes = %d, want 1", got)
	}

	fx.dock.emit(t, docker.ContainerEvent{Action: docker.EventResync})
	if w.count() != 2 {
		t.Fatal("a resync did not arm a push")
	}

	watch.Stop()
	fx.dock.mu.Lock()
	watching, calls := fx.dock.watching, fx.dock.watchCalls
	fx.dock.mu.Unlock()
	if watching != 0 || calls != 1 {
		t.Fatalf("after Stop: %d subscriptions open, %d made; want 0 and 1", watching, calls)
	}
	w.fire(1)
	if got := fx.appListTriggers(); got != 1 {
		t.Fatalf("a push pending at Stop went out (%d pushes)", got)
	}

	watch.Start()
	defer watch.Stop()
	fx.dock.emit(t, docker.ContainerEvent{Name: "web", Action: "die"})
	if w.count() != 3 {
		t.Fatal("Start after Stop does not watch again")
	}
}

// The watchdog's restart is a state change no operator command reports, so
// the pulse pushes app.list for it.
func TestCheckRestartPushesAppList(t *testing.T) {
	fx, w := newWatchFixture(t)
	fx.m.StateWatch().Start()
	defer fx.m.StateWatch().Stop()

	fx.checkAndSettle(t)
	if got := fx.dock.runCallCount(); got != 1 {
		t.Fatalf("runs = %d, want the watchdog restart", got)
	}
	if w.count() != 1 {
		t.Fatalf("windows = %d, want one for the restart", w.count())
	}
	// Port discovery may push on its own; the window adds exactly one.
	before := fx.appListTriggers()
	w.fire(0)
	if got := fx.appListTriggers() - before; got != 1 {
		t.Fatalf("app.list pushes from the window = %d, want 1", got)
	}

	// A running app costs the pulse nothing.
	fx.dock.mu.Lock()
	fx.dock.running["web"] = true
	fx.dock.mu.Unlock()
	fx.checkAndSettle(t)
	if w.count() != 1 {
		t.Fatal("a pulse over a running app armed a push")
	}
}

// app.list carries the container's restart count whenever a container
// answered, and its last exit only while it is down; nothing is invented for
// an app without a container, and stale record values never leak.
func TestListReportsContainerState(t *testing.T) {
	fx := newFixture(t, []any{
		map[string]any{"id": float64(1), "name": "up", "type": "container", "image": "nginx", "active": true},
		map[string]any{"id": float64(2), "name": "crashed", "type": "container", "image": "nginx", "active": true},
		map[string]any{"id": float64(3), "name": "none", "type": "container", "image": "nginx", "active": true,
			"restarts": float64(9), "exitCode": float64(1), "oomKilled": true},
		map[string]any{"id": float64(4), "name": "stopped", "type": "container", "image": "nginx", "active": false},
	})
	code, oom := 137, true
	clean, noOOM := 0, false
	fx.dock.mu.Lock()
	fx.dock.status["up"] = docker.Status{Exists: true, Running: true, Restarts: 0}
	fx.dock.status["crashed"] = docker.Status{Exists: true, Running: true, Restarts: 12, ExitCode: &code, OOMKilled: &oom}
	fx.dock.status["stopped"] = docker.Status{Exists: true, Restarts: 2, ExitCode: &clean, OOMKilled: &noOOM}
	fx.dock.mu.Unlock()

	up := fx.listRow(t, "up")
	if up["restarts"] != 0 {
		t.Errorf("up restarts = %#v, want a real 0", up["restarts"])
	}
	for _, key := range []string{"exitCode", "oomKilled"} {
		if _, ok := up[key]; ok {
			t.Errorf("a running container reports %s = %v", key, up[key])
		}
	}

	crashed := fx.listRow(t, "crashed")
	if crashed["restarts"] != 12 || crashed["exitCode"] != 137 || crashed["oomKilled"] != true {
		t.Errorf("crashed = restarts %v exitCode %v oomKilled %v", crashed["restarts"], crashed["exitCode"], crashed["oomKilled"])
	}
	if crashed["active"] != true {
		t.Errorf("crashed lost its active flag: %v", crashed["active"])
	}

	none := fx.listRow(t, "none")
	for _, key := range []string{"restarts", "exitCode", "oomKilled"} {
		if _, ok := none[key]; ok {
			t.Errorf("no container, yet %s = %v", key, none[key])
		}
	}

	stopped := fx.listRow(t, "stopped")
	if stopped["active"] != false || stopped["status"] != "stopped" || stopped["exitCode"] != 0 || stopped["oomKilled"] != false {
		t.Errorf("stopped = active %v status %v exitCode %v oomKilled %v", stopped["active"], stopped["status"], stopped["exitCode"], stopped["oomKilled"])
	}

	// Nothing changed, nothing differs: the dashboard diffs by serialization.
	again := fx.listRow(t, "crashed")
	for _, key := range []string{"restarts", "exitCode", "oomKilled"} {
		if again[key] != crashed[key] {
			t.Errorf("%s changed between two lists: %v -> %v", key, crashed[key], again[key])
		}
	}
}
