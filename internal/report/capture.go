package report

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"odac/internal/config"
	"odac/internal/filelock"
	"odac/internal/sysinfo"
)

const (
	dirMode  = 0o700
	fileMode = 0o600

	crashExt  = ".crash"
	noteExt   = ".json"
	tmpPrefix = ".tmp-"

	// maxFiles bounds the crash directory. A server that dies before its collector runs
	// is restarted for ever, and each start leaves a file.
	maxFiles = 200

	// staleTemp is when a temporary file is a leftover and not a write in progress.
	staleTemp = time.Hour

	// noteEvery is how often one process writes about the same error: a panic a visitor
	// can trigger must not become a disk write per request.
	noteEvery = time.Minute

	// maxNoted bounds the different errors a process tracks at once.
	maxNoted = 64

	// tracedWithin is how fresh a trace must be to belong to a process that just ended.
	tracedWithin = time.Minute
)

func reportsDir(baseDir string) string { return filepath.Join(baseDir, "reports") }
func crashDir(baseDir string) string   { return filepath.Join(reportsDir(baseDir), "crash") }

// active is the process's recorder, nil until Capture: a binary or test that never calls
// it writes nothing.
var active atomic.Pointer[recorder]

// Capture makes a crash of this process leave its trace in the crash directory, and turns
// on Recovered and Exited. Every main calls it first. An error means crashes stay
// unreported and is never a reason to stop.
func Capture(component string) error {
	dir := crashDir(config.DefaultBaseDir())
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	active.Store(newRecorder(dir, component))
	prune(dir, time.Now())
	return openCrashFile(dir, component)
}

// openCrashFile points the runtime's crash output at a locked file. The lock tells the
// collector the process lives; the runtime's duplicate of the descriptor keeps it until
// the process ends. The file gets its name only once it is locked, so nobody ever sees it
// unlocked and takes it for a dead process's.
func openCrashFile(dir, component string) error {
	name := fmt.Sprintf("%s_%d_%d_%s%s", component, os.Getpid(), time.Now().UnixMilli(), sysinfo.Version, crashExt)
	tmp := filepath.Join(dir, tmpPrefix+name)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return err
	}
	defer f.Close()
	if ok, err := filelock.Try(f); !ok {
		os.Remove(tmp)
		return fmt.Errorf("lock the crash file: %w", err)
	}
	path := filepath.Join(dir, name)
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}

// crashFile is what a crash file's name says.
type crashFile struct {
	component string
	pid       int
	version   string
}

func parseCrashName(name string) (crashFile, bool) {
	base, ok := strings.CutSuffix(name, crashExt)
	f := strings.Split(base, "_")
	if !ok || len(f) != 4 {
		return crashFile{}, false
	}
	pid, err := strconv.Atoi(f[1])
	return crashFile{component: f[0], pid: pid, version: f[3]}, err == nil
}

// Recovered records a panic that a deferred function recovered from; call it there, with
// recover's value. The value only picks the type.
func Recovered(v any) {
	r := active.Load()
	if r == nil {
		return
	}
	typ := "panic"
	if re, ok := v.(runtime.Error); ok {
		typ = panicType(re.Error())
	}
	r.add(Report{Kind: KindCrash, Component: r.component, Type: typ, Stack: panicStack()})
}

// InstallFailed records that a new app could not be installed. typ is one of the Install
// constants. It takes no error on purpose: an error's text can name the app, its image or
// its repository.
func InstallFailed(typ string) { failed(KindInstall, typ) }

// UpdateFailed records that ODAC could not update itself. typ is one of the Update constants.
func UpdateFailed(typ string) { failed(KindUpdate, typ) }

// failed reports the place its caller was called from as the only frame.
func failed(kind, typ string) {
	r := active.Load()
	if r == nil {
		return
	}
	var pc [1]uintptr
	runtime.Callers(3, pc[:])
	f, _ := runtime.CallersFrames(pc[:]).Next()
	r.add(Report{
		Kind: kind, Component: r.component, Type: typ,
		Stack: cleanStack([]Frame{{Func: f.Function, File: f.File, Line: f.Line}}),
	})
}

// panicStack returns the frames below the panic being recovered.
func panicStack() []Frame {
	pcs := make([]uintptr, 128)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	var out []Frame
	panicked := false
	for {
		f, more := frames.Next()
		if panicked {
			out = append(out, Frame{Func: f.Function, File: f.File, Line: f.Line})
		}
		panicked = panicked || f.Function == "runtime.gopanic"
		if !more {
			return cleanStack(out)
		}
	}
}

// Exited records the death of a supervised process nobody asked to stop, unless it left a
// trace, which says more. A clean exit and the signals that ask for one are no error.
func Exited(component string, pid int, st *os.ProcessState) {
	r := active.Load()
	if r == nil || st == nil {
		return
	}
	if traced(r.dir, component, pid) {
		return
	}
	if typ, code, ok := exitCause(st); ok {
		r.add(Report{Kind: KindExit, Component: component, Type: typ, Code: code})
	}
}

// ContainerExited is Exited for a process in a container of its own, which cannot reach
// the crash directory: its trace is on the stderr the caller kept.
func ContainerExited(component string, code int, oomKilled bool, stderr string) {
	r := active.Load()
	if r == nil {
		return
	}
	if typ, stack, ok := parseTrace(stderr); ok {
		r.add(Report{Kind: KindCrash, Component: component, Type: typ, Stack: stack})
		return
	}
	switch {
	case oomKilled:
		r.add(Report{Kind: KindExit, Component: component, Type: "out_of_memory", Code: exitCode(code)})
	case !deliberateCode(code):
		r.add(Report{Kind: KindExit, Component: component, Type: "exit_code", Code: exitCode(code)})
	}
}

// deliberateCode reports a clean exit or a shell-style code of a signal that asks a
// process to stop.
func deliberateCode(code int) bool {
	return code == 0 || code > 128 && deliberate(syscall.Signal(code-128))
}

func deliberate(s syscall.Signal) bool {
	return s == syscall.SIGTERM || s == syscall.SIGINT || s == syscall.SIGHUP || s == syscall.SIGQUIT
}

func exitCause(st *os.ProcessState) (typ, code string, ok bool) {
	ws, isWait := st.Sys().(syscall.WaitStatus)
	if !isWait || !ws.Signaled() {
		if deliberateCode(st.ExitCode()) {
			return "", "", false
		}
		return "exit_code", exitCode(st.ExitCode()), true
	}
	switch s := ws.Signal(); {
	case deliberate(s):
		return "", "", false
	case s == syscall.SIGKILL:
		return "killed", "SIGKILL", true // the kernel's out-of-memory killer, or an operator
	default:
		return "signal", signalName(s), true
	}
}

func signalName(s syscall.Signal) string {
	switch s {
	case syscall.SIGSEGV:
		return "SIGSEGV"
	case syscall.SIGBUS:
		return "SIGBUS"
	case syscall.SIGABRT:
		return "SIGABRT"
	case syscall.SIGILL:
		return "SIGILL"
	case syscall.SIGFPE:
		return "SIGFPE"
	}
	return "SIG" + strconv.Itoa(int(s))
}

// traced reports whether the process that just ended left a trace, and removes the empty
// crash file of one that did not.
func traced(dir, component string, pid int) bool {
	des, _ := os.ReadDir(dir)
	found := false
	for _, de := range des {
		cf, ok := parseCrashName(de.Name())
		if !ok || cf.component != component || cf.pid != pid {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		if info.Size() > 0 {
			found = found || time.Since(info.ModTime()) < tracedWithin
			continue
		}
		if path := filepath.Join(dir, de.Name()); dead(path) {
			os.Remove(path)
		}
	}
	return found
}

// dead reports whether the process that opened a crash file is gone. A file whose lock
// cannot be tried counts as alive.
func dead(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	ok, _ := filelock.Try(f)
	return ok
}

// recorder writes notes: reports a living process makes about itself or a child. Repeats
// of an error are counted in memory and written at most once per noteEvery.
type recorder struct {
	dir       string
	component string
	every     time.Duration

	mu    sync.Mutex
	noted map[string]*noted
}

type noted struct {
	rep     Report // Count is what no note holds yet
	written time.Time
	armed   bool
}

func newRecorder(dir, component string) *recorder {
	return &recorder{dir: dir, component: component, every: noteEvery, noted: map[string]*noted{}}
}

// add never touches the disk on the caller's goroutine: a proxy worker recovers here.
func (r *recorder) add(rep Report) {
	now := time.Now()
	rep.Version = sysinfo.Version
	key := rep.Fingerprint()

	r.mu.Lock()
	defer r.mu.Unlock()
	n := r.noted[key]
	if n == nil {
		if len(r.noted) >= maxNoted {
			for k, o := range r.noted {
				if !o.armed && now.Sub(o.written) >= r.every {
					delete(r.noted, k)
				}
			}
			if len(r.noted) >= maxNoted {
				return
			}
		}
		n = &noted{rep: rep}
		r.noted[key] = n
	}
	if n.rep.Count == 0 {
		n.rep.First = now.UnixMilli()
	}
	n.rep.Count++
	n.rep.Last = now.UnixMilli()
	if !n.armed {
		n.armed = true
		time.AfterFunc(max(0, r.every-now.Sub(n.written)), func() { r.flush(n) })
	}
}

func (r *recorder) flush(n *noted) {
	r.mu.Lock()
	rep := n.rep
	n.rep.Count = 0
	n.written = time.Now()
	n.armed = false
	r.mu.Unlock()
	writeNote(r.dir, rep)
}

// writeNote is best effort: losing a report must never disturb the process it is about.
func writeNote(dir string, rep Report) {
	raw, err := json.Marshal(rep)
	if err != nil {
		return
	}
	now := time.Now()
	prune(dir, now)
	name := fmt.Sprintf("note_%d_%d_%s%s", os.Getpid(), now.UnixMilli(), rand.Text(), noteExt)
	writeFile(filepath.Join(dir, name), raw)
}

// writeFile replaces path in one step, so a reader sees the old content or the new.
func writeFile(path string, data []byte) error {
	tmp := filepath.Join(filepath.Dir(path), tmpPrefix+filepath.Base(path))
	if err := os.WriteFile(tmp, data, fileMode); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// prune removes stale temporary files and then the oldest files of dead processes until
// the directory has room for one more.
func prune(dir string, now time.Time) {
	des, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type entry struct {
		path string
		at   time.Time
	}
	var files []entry
	for _, de := range des {
		info, err := de.Info()
		if err != nil {
			continue
		}
		e := entry{filepath.Join(dir, de.Name()), info.ModTime()}
		if strings.HasPrefix(de.Name(), tmpPrefix) {
			if now.Sub(e.at) > staleTemp {
				os.Remove(e.path)
			}
			continue
		}
		files = append(files, e)
	}
	over := len(files) - maxFiles + 1
	if over <= 0 {
		return
	}
	slices.SortFunc(files, func(a, b entry) int { return a.at.Compare(b.at) })
	for _, e := range files {
		if over <= 0 {
			return
		}
		if strings.HasSuffix(e.path, crashExt) && !dead(e.path) {
			continue
		}
		if os.Remove(e.path) == nil {
			over--
		}
	}
}
