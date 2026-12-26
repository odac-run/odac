// Package report turns crashes of ODAC's own processes into error reports that hold
// nothing of the user's: each field comes from a closed list or passes a strict pattern,
// and there is no field for a message, a name, a path or an argument.
//
// Every process opens its own crash file at start (Capture), the ones that supervise a
// process record a death that left no trace (Exited), and recovered panics are noted too
// (Recovered). odac-server's Collector reads those files, keeps the allowed fields, counts
// repeats together and deletes the files.
package report

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Kinds of report.
const (
	KindCrash = "crash" // a panic or fatal error, whether or not it ended the process
	KindExit  = "exit"  // a process died without leaving a trace
)

// Components a report can name.
const (
	Server   = "server"
	Watchdog = "watchdog"
	Proxy    = "proxy"
	DNS      = "dns"
	Mail     = "mail"
	Backup   = "backup"
)

// TypeOther stands for every cause the closed lists do not name.
const TypeOther = "other"

const (
	maxFrames   = 20
	maxFuncLen  = 200
	maxCount    = 1_000_000
	maxExitCode = 255
)

var (
	components = []string{Server, Watchdog, Proxy, DNS, Mail, Backup}

	kindTypes = map[string][]string{
		KindCrash: {
			"nil_pointer", "index_range", "slice_bounds", "nil_map", "type_assertion",
			"divide_by_zero", "closed_channel", "sync_misuse", "concurrent_map", "out_of_memory",
			"stack_overflow", "thread_limit", "deadlock", "bad_memory_access", "panic", TypeOther,
		},
		KindExit: {"killed", "out_of_memory", "signal", "exit_code", TypeOther},
	}

	platforms = []string{"linux", "darwin", "windows", "win32", "freebsd"}

	funcRe      = regexp.MustCompile(`^[A-Za-z0-9_./%*()\[\]{}·,~$-]+$`)
	fileRe      = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,80}\.(go|s)$`)
	codeRe      = regexp.MustCompile(`^([0-9]{1,3}|SIG[A-Z0-9]{1,8})$`)
	versionRe   = regexp.MustCompile(`^[0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5}(-[A-Za-z0-9.]{1,32})?$`)
	osVersionRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._+ -]{0,47}$`)
	archRe      = regexp.MustCompile(`^[a-z0-9]{1,16}$`)
)

// Frame is one call of a stack: which function and where in ODAC's or a library's source.
type Frame struct {
	Func string `json:"func"`
	File string `json:"file,omitempty"` // base name only
	Line int    `json:"line,omitempty"`
}

// Report is everything ODAC ever sends about an error. Adding a field here adds it to what
// leaves the server, so it needs a closed list or a pattern in Clean.
type Report struct {
	Kind      string  `json:"kind"`
	Component string  `json:"component"`
	Type      string  `json:"type"`
	Stack     []Frame `json:"stack,omitempty"`
	Code      string  `json:"code,omitempty"` // exit code or signal name
	Count     int     `json:"count"`
	First     int64   `json:"first"` // unix ms
	Last      int64   `json:"last"`
	Version   string  `json:"version"` // of ODAC, when the error happened
	OS        string  `json:"os"`
	OSVersion string  `json:"os_version,omitempty"`
	Arch      string  `json:"arch"`
}

// Clean returns r with only allowed content, or false when r names no known kind,
// component or version. An unknown type becomes TypeOther; any other field that does not
// fit is left out.
func (r Report) Clean() (Report, bool) {
	types, ok := kindTypes[r.Kind]
	if !ok || !slices.Contains(components, r.Component) || !versionRe.MatchString(r.Version) {
		return Report{}, false
	}
	if !slices.Contains(types, r.Type) {
		r.Type = TypeOther
	}
	r.Stack = cleanStack(r.Stack)
	if !codeRe.MatchString(r.Code) {
		r.Code = ""
	}
	if !slices.Contains(platforms, r.OS) {
		r.OS = TypeOther
	}
	if !osVersionRe.MatchString(r.OSVersion) {
		r.OSVersion = ""
	}
	if !archRe.MatchString(r.Arch) {
		r.Arch = TypeOther
	}
	r.Count = min(max(r.Count, 1), maxCount)
	r.Last = max(r.Last, r.First)
	return r, true
}

func cleanStack(in []Frame) []Frame {
	var out []Frame
	for _, f := range in {
		if len(out) == maxFrames {
			break
		}
		if len(f.Func) > maxFuncLen || !funcRe.MatchString(f.Func) || isRuntime(f.Func) {
			continue
		}
		f.File = f.File[strings.LastIndexAny(f.File, `/\`)+1:]
		if !fileRe.MatchString(f.File) || f.Line < 0 {
			f.File, f.Line = "", 0
		}
		out = append(out, f)
	}
	return out
}

// isRuntime reports the Go runtime's own frames, which say how a panic is raised and not
// where the bug is.
func isRuntime(fn string) bool {
	return fn == "panic" || fn == "sync.fatal" || fn == "internal/sync.fatal" || strings.HasPrefix(fn, "runtime.") || strings.HasPrefix(fn, "runtime/") ||
		strings.HasPrefix(fn, "internal/runtime/") || strings.HasPrefix(fn, "internal/abi.")
}

// isOwn reports a function of ODAC itself.
func isOwn(fn string) bool {
	return strings.HasPrefix(fn, "odac/") || strings.HasPrefix(fn, "main.")
}

// Fingerprint names the error: reports of the same error share it across releases. It
// leaves line numbers out, since they move with every edit.
func (r Report) Fingerprint() string {
	parts := []string{r.Kind, r.Component, r.Type, r.Code}
	own := 0
	for _, f := range r.Stack {
		if own < 3 && isOwn(f.Func) {
			parts = append(parts, f.Func)
			own++
		}
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:8])
}

// merge counts o, the same error, into r.
func (r *Report) merge(o Report) {
	r.Count = min(r.Count+o.Count, maxCount)
	r.First = min(r.First, o.First)
	r.Last = max(r.Last, o.Last)
}

func exitCode(code int) string {
	if code < 0 || code > maxExitCode {
		return ""
	}
	return strconv.Itoa(code)
}
