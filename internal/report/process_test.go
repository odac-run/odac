//go:build unix

package report

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// secretText is a panic message with everything a report must never carry, including lines
// that look like a trace.
const secretText = "alice@example.test password=hunter2 shop.example.test /home/alice/secret.txt\n" +
	"goroutine 1 [running]:\nstolen/hunter2.Leak(0x1)\n\t/home/alice/hunter2.go:1 +0x1\n"

// TestMain doubles as an ODAC process: a test re-runs this binary with a way to die.
func TestMain(m *testing.M) {
	if how := os.Getenv("ODAC_REPORT_TEST_DIE"); how != "" {
		if err := Capture(Proxy); err != nil {
			fmt.Fprintln(os.Stderr, "capture:", err)
			os.Exit(99)
		}
		die(how, secretText)
		os.Exit(98)
	}
	os.Exit(m.Run())
}

type holder struct{ n int }

//go:noinline
func die(how, arg string) {
	switch how {
	case "nil":
		var h *holder
		h.n++
	case "text":
		panic(arg)
	case "error":
		panic(errors.New(arg))
	case "repanic":
		defer func() { panic(fmt.Sprint(recover(), arg)) }()
		panic(arg)
	case "map":
		m := make(map[int]int, 8)
		for i := range 8 {
			m[i] = i // no growth: racing on one can also end in a nil pointer
		}
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range 50_000_000 {
					m[i%8] = i
				}
			}()
		}
		wg.Wait()
	case "stack":
		debug.SetMaxStack(1 << 20)
		die(how, arg)
	case "deadlock":
		select {}
	case "unlock":
		var mu sync.Mutex
		mu.Unlock()
	case "fault":
		data, err := syscall.Mmap(-1, 0, os.Getpagesize(), syscall.PROT_READ, syscall.MAP_ANON|syscall.MAP_PRIVATE)
		if err != nil {
			log.Fatal(err)
		}
		data[0] = 1
	case "memory":
		_ = make([]byte, int64(len(arg))<<40)
	case "fatal":
		log.Fatal(arg)
	case "kill", "term":
		fmt.Println("ready")
		time.Sleep(time.Minute)
	case "clean":
		os.Exit(0)
	}
}

// runDying runs this binary to its death and returns how it ended.
func runDying(t *testing.T, base, how string) (int, *os.ProcessState) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0])
	cmd.Env = append(os.Environ(), "ODAC_REPORT_TEST_DIE="+how, "HOME="+filepath.Dir(base), "GOMAXPROCS=4")
	if how == "kill" || how == "term" {
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		out.Read(make([]byte, 5))
		cmd.Process.Signal(map[string]os.Signal{"kill": syscall.SIGKILL, "term": syscall.SIGTERM}[how])
		cmd.Wait()
	} else {
		out, _ := cmd.CombinedOutput()
		if ctx.Err() != nil {
			if how == "deadlock" {
				t.Skip("a cgo build, such as one with the race detector, reports no deadlock")
			}
			t.Fatalf("%s did not die in time", how)
		}
		if code := cmd.ProcessState.ExitCode(); code == 98 || code == 99 {
			t.Fatalf("%s did not die: %s", how, out)
		}
	}
	return cmd.Process.Pid, cmd.ProcessState
}

func newBase(t *testing.T) string {
	t.Helper()
	base := filepath.Join(t.TempDir(), ".odac")
	if err := os.MkdirAll(crashDir(base), dirMode); err != nil {
		t.Fatal(err)
	}
	return base
}

func newTestCollector(base string, enabled bool) *Collector {
	c := NewCollector(Options{
		BaseDir: base, Enabled: func() bool { return enabled }, OS: "linux", OSVersion: "ubuntu 24.04",
	})
	c.now = func() time.Time { return time.Now().Add(2 * settle) }
	return c
}

func supervisor(t *testing.T, base string) *recorder {
	t.Helper()
	r := newRecorder(crashDir(base), Server)
	active.Store(r)
	t.Cleanup(func() { active.Store(nil) })
	return r
}

func files(t *testing.T, base string) []string {
	t.Helper()
	des, err := os.ReadDir(crashDir(base))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, de := range des {
		if !strings.HasPrefix(de.Name(), tmpPrefix) {
			out = append(out, de.Name())
		}
	}
	return out
}

func waitNotes(t *testing.T, base string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := 0
		for _, f := range files(t, base) {
			if strings.HasSuffix(f, noteExt) {
				got++
			}
		}
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d notes, want %d", got, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func collect(t *testing.T, c *Collector) []Report {
	t.Helper()
	if err := c.Collect(); err != nil {
		t.Fatal(err)
	}
	return c.readQueue().Pending
}

func TestCrashesOfARealProcess(t *testing.T) {
	for how, want := range map[string]string{
		"nil": "nil_pointer", "text": "panic", "error": "panic", "repanic": "panic", "map": "concurrent_map",
		"stack": "stack_overflow", "deadlock": "deadlock", "unlock": "sync_misuse", "fault": "bad_memory_access",
		"memory": "out_of_memory",
	} {
		t.Run(how, func(t *testing.T) {
			base := newBase(t)
			supervisor(t, base)
			pid, st := runDying(t, base, how)
			Exited(Proxy, pid, st)

			got := collect(t, newTestCollector(base, true))
			if len(got) != 1 {
				t.Fatalf("got %d reports: %+v", len(got), got)
			}
			r := got[0]
			if r.Kind != KindCrash || r.Component != Proxy || r.Type != want || r.Count != 1 {
				t.Errorf("got %+v", r)
			}
			if !slices.ContainsFunc(r.Stack, func(f Frame) bool {
				return strings.HasPrefix(f.Func, "odac/internal/report.die") && f.File == "process_test.go" && f.Line > 0
			}) {
				t.Errorf("the crashing function is not in %+v", r.Stack)
			}
			if left := files(t, base); len(left) != 0 {
				t.Errorf("left %v", left)
			}
			raw, _ := os.ReadFile(filepath.Join(reportsDir(base), queueFile))
			for _, s := range []string{"alice", "hunter2", "example.test", "secret", "stolen", "home", "/tmp"} {
				if strings.Contains(string(raw), s) {
					t.Errorf("%q reached the report: %s", s, raw)
				}
			}
		})
	}
}

func TestDeathsWithoutATrace(t *testing.T) {
	for how, want := range map[string]*Report{
		"kill":  {Type: "killed", Code: "SIGKILL"},
		"fatal": {Type: "exit_code", Code: "1"},
		"term":  nil,
		"clean": nil,
	} {
		t.Run(how, func(t *testing.T) {
			base := newBase(t)
			supervisor(t, base)
			pid, st := runDying(t, base, how)
			Exited(Proxy, pid, st)
			if want != nil {
				waitNotes(t, base, 1)
			} else {
				time.Sleep(50 * time.Millisecond)
			}
			got := collect(t, newTestCollector(base, true))
			if want == nil {
				if len(got) != 0 {
					t.Fatalf("an asked-for stop was reported: %+v", got)
				}
				return
			}
			if len(got) != 1 || got[0].Kind != KindExit || got[0].Type != want.Type || got[0].Code != want.Code || got[0].Stack != nil {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestCollectorLeavesALivingProcessAlone(t *testing.T) {
	base := newBase(t)
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "ODAC_REPORT_TEST_DIE=kill", "HOME="+filepath.Dir(base))
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	out.Read(make([]byte, 5))

	for _, enabled := range []bool{true, false} {
		collect(t, newTestCollector(base, enabled))
		if left := files(t, base); len(left) != 1 {
			t.Fatalf("enabled %v: the live process's file is gone: %v", enabled, left)
		}
	}
	cmd.Process.Kill()
	cmd.Wait()
	collect(t, newTestCollector(base, true))
	if left := files(t, base); len(left) != 0 {
		t.Errorf("the dead process's file stayed: %v", left)
	}
}

func TestWithoutConsentNothingIsKept(t *testing.T) {
	base := newBase(t)
	supervisor(t, base)
	runDying(t, base, "text")
	if got := collect(t, newTestCollector(base, true)); len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
	runDying(t, base, "text")
	if got := collect(t, newTestCollector(base, false)); len(got) != 0 {
		t.Errorf("kept %+v", got)
	}
	if left := files(t, base); len(left) != 0 {
		t.Errorf("left %v", left)
	}
	if _, err := os.Stat(filepath.Join(reportsDir(base), queueFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("queue file: %v", err)
	}
}

func TestSameErrorIsCountedOnce(t *testing.T) {
	base := newBase(t)
	c := newTestCollector(base, true)
	runDying(t, base, "nil")
	runDying(t, base, "nil")
	collect(t, c)
	runDying(t, base, "nil")
	got := collect(t, c)
	if len(got) != 1 || got[0].Count != 3 || got[0].First > got[0].Last {
		t.Fatalf("got %+v", got)
	}
}

func TestFreshTraceWaitsForItsSupervisor(t *testing.T) {
	base := newBase(t)
	supervisor(t, base)
	c := newTestCollector(base, true)
	c.now = time.Now
	pid, st := runDying(t, base, "nil")
	if got := collect(t, c); len(got) != 0 {
		t.Fatalf("collected at once: %+v", got)
	}
	Exited(Proxy, pid, st)
	time.Sleep(50 * time.Millisecond)
	c.now = func() time.Time { return time.Now().Add(2 * settle) }
	if got := collect(t, c); len(got) != 1 || got[0].Kind != KindCrash {
		t.Fatalf("got %+v", got)
	}
}

//go:noinline
func recoverFrom(f func()) {
	defer func() {
		if r := recover(); r != nil {
			Recovered(r)
		}
	}()
	f()
}

func TestRecoveredPanics(t *testing.T) {
	base := newBase(t)
	r := supervisor(t, base)
	r.every = 3 * time.Second // longer than the panics take under the race detector
	for range 1000 {
		recoverFrom(func() { die("text", secretText) })
	}
	waitNotes(t, base, 2)
	if n := len(files(t, base)); n != 2 {
		t.Errorf("1000 panics wrote %d files", n)
	}
	recoverFrom(func() { die("nil", "") })
	waitNotes(t, base, 3)

	got := collect(t, newTestCollector(base, true))
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), "hunter2") || strings.Contains(string(raw), "alice") {
		t.Errorf("message reached the report: %s", raw)
	}
	for _, r := range got {
		if len(r.Stack) == 0 || r.Stack[0].Func != "odac/internal/report.die" || r.Component != Server {
			t.Errorf("got %+v", r)
		}
		if want := map[string]int{"panic": 1000, "nil_pointer": 1}[r.Type]; r.Count != want {
			t.Errorf("%s counted %d, want %d", r.Type, r.Count, want)
		}
	}
}

func TestRecoveredWithoutCaptureWritesNothing(t *testing.T) {
	active.Store(nil)
	recoverFrom(func() { die("text", "") })
	Exited(Proxy, 1, nil)
	ContainerExited(Backup, 1, false, "")
	InstallFailed(InstallBuild)
	UpdateFailed(UpdateBuild)
}

func TestContainerExits(t *testing.T) {
	for name, tc := range map[string]struct {
		code   int
		oom    bool
		stderr string
		want   *Report
	}{
		"trace":  {2, false, "some warning\n" + nilTrace, &Report{Kind: KindCrash, Type: "nil_pointer"}},
		"memory": {137, true, "", &Report{Kind: KindExit, Type: "out_of_memory", Code: "137"}},
		"code":   {1, false, secretText, &Report{Kind: KindExit, Type: "exit_code", Code: "1"}},
		"stop":   {143, false, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			base := newBase(t)
			supervisor(t, base)
			ContainerExited(Backup, tc.code, tc.oom, tc.stderr)
			if tc.want == nil {
				time.Sleep(50 * time.Millisecond)
				if left := files(t, base); len(left) != 0 {
					t.Fatalf("reported: %v", left)
				}
				return
			}
			waitNotes(t, base, 1)
			got := collect(t, newTestCollector(base, true))
			if len(got) != 1 || got[0].Kind != tc.want.Kind || got[0].Type != tc.want.Type || got[0].Code != tc.want.Code || got[0].Component != Backup {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

// A note is read back from disk, so what somebody else put there passes the same filter.
func TestForgedNoteIsFiltered(t *testing.T) {
	base := newBase(t)
	dir := crashDir(base)
	os.WriteFile(filepath.Join(dir, "note_1_1_A.json"), []byte(`{"kind":"exit","component":"dns","type":"hunter2","code":"hunter2","version":"2.5.2","message":"hunter2","stack":[{"func":"hunter2 x","file":"a"}]}`), fileMode)
	os.WriteFile(filepath.Join(dir, "note_1_1_B.json"), []byte(`{"kind":"hunter2"}`), fileMode)
	os.WriteFile(filepath.Join(dir, "note_1_1_C.json"), []byte(`not json`), fileMode)
	got := collect(t, newTestCollector(base, true))
	raw, _ := json.Marshal(got)
	if len(got) != 1 || strings.Contains(string(raw), "hunter2") {
		t.Errorf("got %s", raw)
	}
	if left := files(t, base); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

func TestPruneBoundsTheDirectory(t *testing.T) {
	base := newBase(t)
	dir := crashDir(base)
	old := time.Now().Add(-2 * time.Hour)
	for i := range maxFiles + 50 {
		path := filepath.Join(dir, fmt.Sprintf("proxy_%d_1_2.5.2%s", i, crashExt))
		os.WriteFile(path, nil, fileMode)
		os.Chtimes(path, old.Add(time.Duration(i)*time.Second), old.Add(time.Duration(i)*time.Second))
	}
	tmp := filepath.Join(dir, tmpPrefix+"x")
	os.WriteFile(tmp, nil, fileMode)
	os.Chtimes(tmp, old, old)

	prune(dir, time.Now())
	left := files(t, base)
	if len(left) != maxFiles-1 {
		t.Errorf("%d files left", len(left))
	}
	if slices.Contains(left, "proxy_0_1_2.5.2.crash") {
		t.Error("the oldest file stayed")
	}
	if _, err := os.Stat(tmp); err == nil {
		t.Error("the stale temporary file stayed")
	}
}

func TestPendingIsBounded(t *testing.T) {
	base := newBase(t)
	c := newTestCollector(base, true)
	var many []Report
	for i := range maxPending + 20 {
		r := valid()
		r.Stack[0].Func = fmt.Sprintf("odac/internal/x.F%d", i)
		r.First, r.Last = int64(i), int64(i)
		many = append(many, r)
	}
	if err := c.addPending(many); err != nil {
		t.Fatal(err)
	}
	if got := c.readQueue().Pending; len(got) != maxPending || got[0].Last != 20 {
		t.Fatalf("%d reports", len(got))
	}
}

func TestCollectorStartStop(t *testing.T) {
	base := newBase(t)
	runDying(t, base, "text")
	c := newTestCollector(base, false)
	c.Start()
	c.Start()
	deadline := time.Now().Add(5 * time.Second)
	for len(files(t, base)) > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	c.Stop()
	c.Stop()
	if left := files(t, base); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}
