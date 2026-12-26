package report

import (
	"regexp"
	"strconv"
	"strings"
)

// maxTrace bounds how much of a crash file is read. The crashing goroutine comes first, so
// only a huge panic message can push it past this, and then the type is still known.
const maxTrace = 1 << 20

var (
	goroutineRe = regexp.MustCompile(`^goroutine [0-9]+ [^\[]*\[([^\]]+)\].*:$`)
	locationRe  = regexp.MustCompile(`^\t(.+):([0-9]{1,7})( \+0x[0-9a-f]+)?( .*)?$`)
)

// parseTrace reads what the Go runtime prints when a process dies: the cause and the frames
// of the goroutine that crashed. It reports false when text holds no crash, such as the
// dump a SIGQUIT asks for.
//
// A panic names its cause in the first line. For a fatal error the runtime prints that line
// to stderr only and the crash file starts at the trace, so its cause is read from the
// runtime functions that raised it.
//
// The message is used to pick a type and never copied. It cannot forge a frame: the runtime
// indents every line of it after the first, and a goroutine header counts only at the start
// of a line.
func parseTrace(text string) (typ string, stack []Frame, ok bool) {
	lines := strings.Split(text, "\n")
	i := 0
	var raisedBy []string
	state := ""
	for ; i < len(lines) && state == ""; i++ {
		line := lines[i]
		if cause, found := strings.CutPrefix(line, "panic: "); found && typ == "" {
			typ = panicType(cause)
		} else if cause, found := strings.CutPrefix(line, "fatal error: "); found && typ == "" {
			typ = fatalType(cause)
		} else if strings.HasPrefix(line, "SIG") && typ == "" {
			return "", nil, false
		} else if line == "runtime stack:" {
			var frames []Frame
			frames, i = parseFrames(lines, i+1)
			raisedBy = funcs(frames)
		} else if m := goroutineRe.FindStringSubmatch(line); m != nil {
			state = m[1]
		}
	}
	if state != "" {
		stack, _ = parseFrames(lines, i)
	}
	if typ == "" {
		if typ = raisedType(append(raisedBy, funcs(stack)...), state); typ == "" {
			return "", nil, false
		}
	}
	return typ, cleanStack(stack), true
}

// parseFrames reads the frames from line i up to the end of their goroutine and returns
// the line it stopped at.
func parseFrames(lines []string, i int) ([]Frame, int) {
	var out []Frame
	for ; i+1 < len(lines) && lines[i] != ""; i++ {
		if strings.HasPrefix(lines[i], "created by ") {
			break
		}
		fn := lines[i]
		args := strings.LastIndexByte(fn, '(')
		loc := locationRe.FindStringSubmatch(lines[i+1])
		if args <= 0 || !strings.HasSuffix(fn, ")") || loc == nil {
			continue // "...N frames elided..."
		}
		line, _ := strconv.Atoi(loc[2])
		out = append(out, Frame{Func: fn[:args], File: loc[1], Line: line})
		i++
	}
	return out, i
}

func funcs(frames []Frame) []string {
	out := make([]string, len(frames))
	for i, f := range frames {
		out[i] = f.Func
	}
	return out
}

// raisers are the runtime functions that end a process, or call the one that does.
var raisers = []cause{
	{"internal/runtime/maps.fatal", "concurrent_map"},
	{"sync.fatal", "sync_misuse"},
	{"internal/sync.fatal", "sync_misuse"},
	{"runtime.newstack", "stack_overflow"},
	{"runtime.checkmcount", "thread_limit"},
	{"runtime.sigpanic", "bad_memory_access"},
	{"runtime.(*mcache).allocLarge", "out_of_memory"},
	{"runtime.(*mcache).refill", "out_of_memory"},
	{"runtime.(*mheap).grow", "out_of_memory"},
	{"runtime.persistentalloc", "out_of_memory"},
	{"runtime.sysMap", "out_of_memory"},
	{"runtime.sysUsed", "out_of_memory"},
}

// raisedType names a fatal error by the functions that raised it, or "" when nothing says
// there was one.
func raisedType(fns []string, state string) string {
	for _, fn := range fns {
		if typ := match(raisers, fn, ""); typ != "" {
			return typ
		}
	}
	if len(fns) > 0 && fns[0] == "runtime.throw" {
		return TypeOther
	}
	if state != "" && !strings.HasPrefix(state, "running") {
		return "deadlock" // the only error raised by no goroutine: the first one is shown waiting
	}
	return ""
}

type cause struct {
	text string
	typ  string
}

// panicCauses are the runtime's own messages, matched at the start of the text after
// "runtime error: " is taken off.
var panicCauses = []cause{
	{"invalid memory address or nil pointer dereference", "nil_pointer"},
	{"index out of range", "index_range"},
	{"slice bounds out of range", "slice_bounds"},
	{"cannot convert slice", "slice_bounds"},
	{"makeslice: ", "slice_bounds"},
	{"assignment to entry in nil map", "nil_map"},
	{"interface conversion: ", "type_assertion"},
	{"integer divide by zero", "divide_by_zero"},
	{"send on closed channel", "closed_channel"},
	{"close of closed channel", "closed_channel"},
	{"close of nil channel", "closed_channel"},
	{"sync: ", "sync_misuse"},
}

var fatalCauses = []cause{
	{"concurrent map ", "concurrent_map"},
	{"runtime: out of memory", "out_of_memory"},
	{"runtime: cannot allocate memory", "out_of_memory"},
	{"out of memory", "out_of_memory"},
	{"stack overflow", "stack_overflow"},
	{"thread exhaustion", "thread_limit"},
	{"all goroutines are asleep", "deadlock"},
	{"no goroutines", "deadlock"},
	{"sync: ", "sync_misuse"},
	{"unexpected signal", "bad_memory_access"},
	{"fault", "bad_memory_access"},
}

func panicType(text string) string {
	text = strings.TrimPrefix(text, "runtime error: ")
	return match(panicCauses, text, "panic")
}

func fatalType(text string) string { return match(fatalCauses, text, TypeOther) }

func match(causes []cause, text, fallback string) string {
	for _, c := range causes {
		if strings.HasPrefix(text, c.text) {
			return c.typ
		}
	}
	return fallback
}
