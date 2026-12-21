package appmgr

import (
	"context"
	"sync"
	"time"

	"odac/internal/docker"
)

// statePushWindow is the coalescing window of autonomous app.list pushes:
// at most one per window, sent at its trailing edge so the last state of a
// burst is the one the Cloud keeps.
const statePushWindow = 5 * time.Second

// stopTimer is the slice of *time.Timer statePush needs, a seam so tests
// fire the window by hand instead of sleeping through it.
type stopTimer interface{ Stop() bool }

func realAfter(d time.Duration, fn func()) stopTimer { return time.AfterFunc(d, fn) }

// statePush coalesces "an app's real state changed" into app.list pushes.
// The first request of a quiet period arms one timer; every request until it
// fires rides along, and the fire sends whatever app.list reads then. A crash
// loop therefore costs one push per window however fast it restarts, and the
// state after the last event is always sent, because a request after a fire
// arms the next window. Requests are dropped while stopped (an outgoing
// server in an update handover must not report apps it no longer owns), and
// gen keeps a timer that fired as stop ran from pushing for the next start.
type statePush struct {
	window time.Duration
	after  func(time.Duration, func()) stopTimer
	fire   func()

	mu      sync.Mutex
	running bool
	timer   stopTimer
	gen     uint64
}

func (p *statePush) start() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.running = true
}

func (p *statePush) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.running = false
	p.gen++
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
}

// request asks for a push within the window. It never blocks: the 1s pulse
// and the Docker event reader both call it.
func (p *statePush) request() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.running || p.timer != nil {
		return
	}
	gen := p.gen
	p.timer = p.after(p.window, func() { p.flush(gen) })
}

func (p *statePush) flush(gen uint64) {
	p.mu.Lock()
	if !p.running || gen != p.gen || p.timer == nil {
		p.mu.Unlock()
		return
	}
	p.timer = nil
	p.mu.Unlock()
	p.fire()
}

// StateWatch pushes app.list to the Hub when an app's real state changes
// without an operator command: a container dies, is OOM-killed, is restarted
// by Docker's own restart policy, or the watchdog pulse (re)starts an app.
// Operator commands already re-send app.list as their trigger; without this
// the Cloud, which polls app.list every two hours when nobody watches, learned
// of a crash hours late, and never of a crash loop, since `unless-stopped`
// restarts a container before the pulse sees it down.
//
// It is its own service rather than methods on Manager because Manager's
// Start and Stop are the app.start and app.stop actions. System starts it
// once the update handover is complete and stops it with the tick.
type StateWatch struct {
	m *Manager

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// StateWatch returns the Manager's state push service (one per Manager).
func (m *Manager) StateWatch() *StateWatch { return m.watch }

// Start subscribes to the engine's container events and opens the push
// window. The reader is one tracked goroutine whatever the app count;
// docker.Client.WatchContainers reconnects it with backoff. Calling Start
// twice is a no-op, and Start after Stop works (the updater's rollback re-runs
// System.Init).
func (w *StateWatch) Start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancel != nil {
		return
	}
	w.m.push.start()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	w.cancel, w.done = cancel, done
	go func() {
		defer close(done)
		w.m.deps.Docker.WatchContainers(ctx, w.m.containerEvent)
	}()
}

// Stop ends the event subscription, waits for its reader and drops a pending
// push: the incoming server sends app.list itself when its Hub connects.
// The push is closed under w.mu, as Start opens it, so a Start that runs
// while this Stop waits for the reader keeps its window open.
func (w *StateWatch) Stop() {
	w.mu.Lock()
	cancel, done := w.cancel, w.done
	w.cancel, w.done = nil, nil
	w.m.push.stop()
	w.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// containerEvent requests a push for an event of one of the apps' own
// containers. Build sandboxes, backup helpers and Blue-Green greens are not
// app names and are ignored; the operations that run them send app.list
// themselves. A resync (the stream came back after a gap) always pushes,
// since whatever happened in the gap was never seen.
func (m *Manager) containerEvent(ev docker.ContainerEvent) {
	if ev.Action == docker.EventResync || m.isAppName(ev.Name) {
		m.push.request()
	}
}

// isAppName reports whether name is an app in the working set.
func (m *Manager) isAppName(name string) bool {
	if name == "" {
		return false
	}
	found := false
	m.cfg.View(func() {
		for _, app := range m.apps {
			if app["name"] == name {
				found = true
				return
			}
		}
	})
	return found
}

// requestStatePush is the pulse's and the script reaper's way in: a status
// they write without an operator command behind it.
func (m *Manager) requestStatePush() { m.push.request() }
