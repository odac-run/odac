package system

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"odac/internal/config"
)

// recorder logs every Start/Stop/Check call into a shared ordered trace.
type trace struct {
	mu     sync.Mutex
	events []string
}

func (tr *trace) add(e string) {
	tr.mu.Lock()
	tr.events = append(tr.events, e)
	tr.mu.Unlock()
}

func (tr *trace) snapshot() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return append([]string(nil), tr.events...)
}

func (tr *trace) count(e string) int {
	n := 0
	for _, got := range tr.snapshot() {
		if got == e {
			n++
		}
	}
	return n
}

func (tr *trace) waitFor(t *testing.T, e string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for tr.count(e) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("event %q never happened; trace: %v", e, tr.snapshot())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

type fakeService struct {
	name string
	tr   *trace
}

func (f *fakeService) Start() { f.tr.add(f.name + ".start") }
func (f *fakeService) Stop()  { f.tr.add(f.name + ".stop") }
func (f *fakeService) Check() { f.tr.add(f.name + ".check") }

// testGate is a minimal Updater: Init triggers ready synchronously, like the
// real updater's normal-startup path (the handshake paths are exercised in
// internal/updater's own suite).
type testGate struct {
	mu        sync.Mutex
	ready     bool
	callbacks []func()
}

func (g *testGate) Init() error {
	g.mu.Lock()
	g.ready = true
	cbs := g.callbacks
	g.callbacks = nil
	g.mu.Unlock()
	for _, cb := range cbs {
		cb()
	}
	return nil
}

func (g *testGate) OnReady(cb func()) {
	g.mu.Lock()
	if g.ready {
		g.mu.Unlock()
		cb()
		return
	}
	g.callbacks = append(g.callbacks, cb)
	g.mu.Unlock()
}

func newTestSystem(t *testing.T, tr *trace) (*System, Services) {
	t.Helper()
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := Services{
		App:   &fakeService{"app", tr},
		SSL:   &fakeService{"ssl", tr},
		Proxy: &fakeService{"proxy", tr},
		DNS:   &fakeService{"dns", tr},
		Mail:  &fakeService{"mail", tr},
		Api:   &fakeService{"api", tr},
		Hub:   &fakeService{"hub", tr},
	}
	s := New(cfg, svc, &testGate{})
	s.startupDelay = 10 * time.Millisecond
	s.tickDelay = 20 * time.Millisecond
	s.tickEvery = 5 * time.Millisecond
	return s, svc
}

func indexOf(events []string, e string) int {
	for i, got := range events {
		if got == e {
			return i
		}
	}
	return -1
}

func TestInitStartOrderAndTick(t *testing.T) {
	tr := &trace{}
	s, _ := newTestSystem(t, tr)
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(false)

	// Immediate wave (normal startup → gate is ready synchronously).
	ev := tr.snapshot()
	for i, want := range []string{"proxy.start", "dns.start", "hub.start"} {
		if indexOf(ev, want) != i {
			t.Fatalf("immediate start wave = %v, want proxy,dns,hub first", ev)
		}
	}
	if indexOf(ev, "mail.start") != -1 || indexOf(ev, "api.start") != -1 {
		t.Fatalf("mail/api started synchronously: %v", ev)
	}

	// Delayed wave: mail then api.
	tr.waitFor(t, "api.start")
	ev = tr.snapshot()
	if mi, ai := indexOf(ev, "mail.start"), indexOf(ev, "api.start"); mi == -1 || ai != mi+1 {
		t.Fatalf("mail/api order wrong: %v", ev)
	}

	// Tick fires repeatedly with exact per-round order app,ssl,proxy,dns,mail,hub.
	tr.waitFor(t, "hub.check")
	deadline := time.Now().Add(2 * time.Second)
	for tr.count("hub.check") < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	ev = tr.snapshot()
	first := indexOf(ev, "app.check")
	round := ev[first : first+6]
	want := []string{"app.check", "ssl.check", "proxy.check", "dns.check", "mail.check", "hub.check"}
	for i := range want {
		if round[i] != want[i] {
			t.Fatalf("tick round = %v, want %v", round, want)
		}
	}
}

func TestStopSemantics(t *testing.T) {
	for _, tc := range []struct {
		name      string
		exceptWeb bool
		webStops  bool
	}{
		{"full stop", false, true},
		{"update overlap keeps web", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &trace{}
			s, _ := newTestSystem(t, tr)
			if err := s.Init(); err != nil {
				t.Fatal(err)
			}
			tr.waitFor(t, "app.check")

			s.Stop(tc.exceptWeb)
			ev := tr.snapshot()

			mi, ai, hi := indexOf(ev, "mail.stop"), indexOf(ev, "api.stop"), indexOf(ev, "hub.stop")
			if mi == -1 || ai != mi+1 || hi != ai+1 {
				t.Fatalf("stop order mail,api,hub violated: %v", ev)
			}
			gotWeb := indexOf(ev, "dns.stop") != -1 || indexOf(ev, "proxy.stop") != -1
			if gotWeb != tc.webStops {
				t.Fatalf("web stop = %v, want %v (exceptWeb=%v): %v", gotWeb, tc.webStops, tc.exceptWeb, ev)
			}
			if tc.webStops {
				di, pi := indexOf(ev, "dns.stop"), indexOf(ev, "proxy.stop")
				if di == -1 || pi != di+1 {
					t.Fatalf("web stop order dns,proxy violated: %v", ev)
				}
			}

			// Tick must be silent after Stop.
			checks := tr.count("app.check")
			time.Sleep(30 * time.Millisecond)
			if tr.count("app.check") != checks {
				t.Fatal("tick still running after Stop")
			}
		})
	}
}

// gatedChecker parks inside Check until released, holding a tick in flight.
type gatedChecker struct {
	fakeService
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *gatedChecker) Check() {
	g.once.Do(func() {
		close(g.entered)
		<-g.release
	})
	g.fakeService.Check()
}

// Stop must not stop a service while a tick that started before it is still
// running checks: a late Proxy or Mail check would respawn what Stop just
// stopped, and a late Swap check would overlap the incoming instance's.
func TestStopWaitsForInFlightTick(t *testing.T) {
	tr := &trace{}
	s, _ := newTestSystem(t, tr)
	gate := &gatedChecker{
		fakeService: fakeService{"app", tr},
		entered:     make(chan struct{}),
		release:     make(chan struct{}),
	}
	s.svc.App = gate
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	<-gate.entered

	stopped := make(chan struct{})
	go func() {
		s.Stop(false)
		close(stopped)
	}()

	select {
	case <-stopped:
		t.Fatalf("Stop returned while a tick was in flight: %v", tr.snapshot())
	case <-time.After(50 * time.Millisecond):
	}
	if tr.count("mail.stop") != 0 {
		t.Fatalf("services stopped while a tick was in flight: %v", tr.snapshot())
	}

	close(gate.release)
	<-stopped

	ev := tr.snapshot()
	if hc, ms := indexOf(ev, "hub.check"), indexOf(ev, "mail.stop"); hc == -1 || hc > ms {
		t.Fatalf("in-flight tick did not finish before services stopped: %v", ev)
	}
}

func TestStopCancelsPendingStartupTimers(t *testing.T) {
	tr := &trace{}
	s, _ := newTestSystem(t, tr)
	s.startupDelay = 30 * time.Millisecond
	s.tickDelay = 30 * time.Millisecond
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	s.Stop(false) // stop before the delayed wave fires

	time.Sleep(60 * time.Millisecond)
	if tr.count("mail.start") != 0 || tr.count("api.start") != 0 {
		t.Fatalf("delayed startup fired after Stop: %v", tr.snapshot())
	}
	if tr.count("app.check") != 0 {
		t.Fatalf("tick started after Stop: %v", tr.snapshot())
	}
}

func TestRestartAfterStop(t *testing.T) {
	// The updater rollback path re-runs Init on a half-stopped instance.
	tr := &trace{}
	s, _ := newTestSystem(t, tr)
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	tr.waitFor(t, "app.check")
	s.Stop(true)

	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(false)
	if tr.count("proxy.start") != 2 {
		t.Fatalf("proxy not restarted on second Init: %v", tr.snapshot())
	}
	checks := tr.count("app.check")
	tr.waitFor(t, "hub.check")
	deadline := time.Now().Add(2 * time.Second)
	for tr.count("app.check") <= checks {
		if time.Now().After(deadline) {
			t.Fatal("tick did not resume after re-Init")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestNilServicesSkipped(t *testing.T) {
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := New(cfg, Services{}, &testGate{})
	s.startupDelay = 5 * time.Millisecond
	s.tickDelay = 5 * time.Millisecond
	s.tickEvery = 5 * time.Millisecond
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond) // ticks run against all-nil slots
	s.Stop(false)                     // must not panic either
}

// fakeSwap is a Swap slot that traces Restore as well as Check.
type fakeSwap struct {
	name string
	tr   *trace
}

func (f *fakeSwap) Restore() { f.tr.add(f.name + ".restore") }
func (f *fakeSwap) Check()   { f.tr.add(f.name + ".check") }

func TestSwapRestoredBeforeServicesStart(t *testing.T) {
	tr := &trace{}
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := New(cfg, Services{
		Proxy: &fakeService{"proxy", tr},
		Swap:  &fakeSwap{"swap", tr},
	}, &testGate{})
	s.startupDelay = 10 * time.Millisecond
	s.tickDelay = 20 * time.Millisecond
	s.tickEvery = 5 * time.Millisecond
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(false)

	// Restore runs inside the ready callback, ahead of every service: in update
	// mode ready fires only after the outgoing instance stopped its own tick, so
	// two swap managers never overlap.
	ev := tr.snapshot()
	ri, pi := indexOf(ev, "swap.restore"), indexOf(ev, "proxy.start")
	if ri == -1 || pi == -1 || ri > pi {
		t.Fatalf("swap must be restored before services start: %v", ev)
	}
	if tr.count("swap.check") != 0 {
		t.Fatalf("no tick has run yet: %v", ev)
	}
	tr.waitFor(t, "swap.check")
}

func TestRecordServerInfo(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := New(cfg, Services{}, &testGate{})
	before := time.Now().UnixMilli()
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(false)

	srv := cfg.Map("server")
	if srv["pid"] != os.Getpid() {
		t.Errorf("server.pid = %v, want %d", srv["pid"], os.Getpid())
	}
	started, _ := srv["started"].(int64)
	if started < before || started > time.Now().UnixMilli() {
		t.Errorf("server.started = %v, not a current ms epoch", srv["started"])
	}
	if srv["os"] == "windows" || srv["arch"] == "amd64" {
		t.Errorf("server.os/arch use Go vocabulary: %v/%v", srv["os"], srv["arch"])
	}

	// Dirty flag set → SaveDirty persists it, and started serializes as a
	// plain integer (contract 0.6: no exponent/decimal).
	if err := cfg.SaveDirty(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config", "server.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), fmt.Sprintf(`"started": %d`, started)) {
		t.Errorf("server.json started not a plain integer:\n%s", raw)
	}
}

func TestNodeVocabulary(t *testing.T) {
	cases := map[[2]string][2]string{
		{"linux", "arm64"}:   {"linux", "arm64"},
		{"linux", "amd64"}:   {"linux", "x64"},
		{"windows", "amd64"}: {"win32", "x64"},
		{"darwin", "arm64"}:  {"darwin", "arm64"},
		{"linux", "386"}:     {"linux", "ia32"},
	}
	for in, want := range cases {
		if got := nodeOS(in[0]); got != want[0] {
			t.Errorf("nodeOS(%s) = %s, want %s", in[0], got, want[0])
		}
		if got := nodeArch(in[1]); got != want[1] {
			t.Errorf("nodeArch(%s) = %s, want %s", in[1], got, want[1])
		}
	}
}

// The StartupGate tests that lived here moved with the type: task 3.7
// replaced the 3.1 gate with internal/updater, whose suite covers the
// SWITCH_LOGS marker, socket handling and OnReady semantics.

// handoverGate fires ready, then holds Init until the handover completes,
// like the updater in update mode.
type handoverGate struct {
	testGate
	tr       *trace
	complete chan struct{}
}

func (g *handoverGate) Init() error {
	g.testGate.Init()
	g.tr.add("ready")
	<-g.complete
	g.tr.add("handover.complete")
	return nil
}

// Backups adopt the helpers the outgoing server released, so they start
// only once the handover is complete, never at ready, and stop first.
func TestBackupStartsAfterTheHandover(t *testing.T) {
	tr := &trace{}
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gate := &handoverGate{tr: tr, complete: make(chan struct{})}
	s := New(cfg, Services{Proxy: &fakeService{"proxy", tr}, Mail: &fakeService{"mail", tr}, Backup: &fakeService{"backup", tr}}, gate)
	s.startupDelay, s.tickDelay, s.tickEvery = time.Millisecond, time.Millisecond, time.Millisecond
	done := make(chan error, 1)
	go func() { done <- s.Init() }()
	tr.waitFor(t, "proxy.start")
	if tr.count("backup.start") != 0 {
		t.Fatal("backups started before the handover completed")
	}
	close(gate.complete)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	ev := tr.snapshot()
	if hi, bi := indexOf(ev, "handover.complete"), indexOf(ev, "backup.start"); hi == -1 || bi < hi {
		t.Fatalf("start order: %v", ev)
	}
	s.Stop(true)
	ev = tr.snapshot()
	if bi, mi := indexOf(ev, "backup.stop"), indexOf(ev, "mail.stop"); bi == -1 || mi < bi {
		t.Fatalf("stop order: %v", ev)
	}
}

// The app watch reports app state to the Hub, so it runs only while this
// instance owns the apps: started once the updater gate returned, stopped
// first on Stop, and restarted by a second Init (the rollback path).
func TestAppWatchLifecycle(t *testing.T) {
	tr := &trace{}
	s, _ := newTestSystem(t, tr)
	s.svc.AppWatch = &fakeService{"appwatch", tr}
	s.svc.Backup = &fakeService{"backup", tr}
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	ev := tr.snapshot()
	if wi, bi := indexOf(ev, "appwatch.start"), indexOf(ev, "backup.start"); wi == -1 || bi != wi+1 {
		t.Fatalf("app watch must start after the gate, beside backups: %v", ev)
	}

	s.Stop(true)
	ev = tr.snapshot()
	if wi, bi := indexOf(ev, "appwatch.stop"), indexOf(ev, "backup.stop"); wi == -1 || bi != wi+1 {
		t.Fatalf("app watch must stop first, even in update overlap: %v", ev)
	}

	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(false)
	if tr.count("appwatch.start") != 2 {
		t.Fatalf("app watch not restarted on second Init: %v", tr.snapshot())
	}
}
