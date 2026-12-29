package report

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const nilTrace = `panic: runtime error: invalid memory address or nil pointer dereference
[signal SIGSEGV: segmentation violation code=0x1 addr=0x0 pc=0x1000]

goroutine 7 gp=0x4000003c0 m=0 mp=0x5b [running]:
panic({0x1, 0x2})
	/usr/local/go/src/runtime/panic.go:860 +0x12c
odac/internal/proxy/proxy.(*Proxy).ServeHTTP(0x4000112000, {0x7f, 0x40}, 0x4000)
	/home/alice/odac/internal/proxy/proxy/proxy.go:321 +0x1c
gopkg.in/yaml%2ev3.Unmarshal(...)
	/root/go/pkg/mod/gopkg.in/yaml.v3@v3.0.1/yaml.go:88
...12 frames elided...
main.main.func1()
	/build/cmd/odac-proxy/main.go:44 +0x20 fp=0x1 sp=0x2 pc=0x3
created by main.main in goroutine 1
	/build/cmd/odac-proxy/main.go:40 +0x90

goroutine 1 [select]:
main.main()
	/build/cmd/odac-proxy/main.go:99 +0x20
exit status 2
`

func TestParseTrace(t *testing.T) {
	typ, stack, ok := parseTrace(nilTrace)
	want := []Frame{
		{"odac/internal/proxy/proxy.(*Proxy).ServeHTTP", "proxy.go", 321},
		{"gopkg.in/yaml%2ev3.Unmarshal", "yaml.go", 88},
		{"main.main.func1", "main.go", 44},
	}
	if !ok || typ != "nil_pointer" || !reflect.DeepEqual(stack, want) {
		t.Fatalf("got %q %+v %v", typ, stack, ok)
	}
}

func TestParseTraceTypes(t *testing.T) {
	for line, want := range map[string]string{
		"panic: runtime error: index out of range [5] with length 3":                          "index_range",
		"panic: runtime error: slice bounds out of range [:9] with capacity 3":                "slice_bounds",
		"panic: assignment to entry in nil map":                                               "nil_map",
		"panic: interface conversion: interface {} is string, not int":                        "type_assertion",
		"panic: runtime error: integer divide by zero":                                        "divide_by_zero",
		"panic: close of closed channel":                                                      "closed_channel",
		"panic: sync: negative WaitGroup counter":                                             "sync_misuse",
		"panic: login of alice failed":                                                        "panic",
		"fatal error: concurrent map writes":                                                  "concurrent_map",
		"fatal error: runtime: out of memory":                                                 "out_of_memory",
		"runtime: goroutine stack exceeds 1000000000-byte limit\nfatal error: stack overflow": "stack_overflow",
		"fatal error: all goroutines are asleep - deadlock!":                                  "deadlock",
		"fatal error: sync: unlock of unlocked mutex":                                         "sync_misuse",
		"fatal error: something new":                                                          TypeOther,
	} {
		if typ, _, ok := parseTrace(line + "\n"); !ok || typ != want {
			t.Errorf("%q: %q, %v; want %q", line, typ, ok, want)
		}
	}
}

func TestParseTraceIgnoresAnAskedForDump(t *testing.T) {
	if _, _, ok := parseTrace("SIGQUIT: quit\nPC=0x1 m=0 sigcode=0\n\ngoroutine 1 [running]:\nmain.main()\n\t/a/main.go:1 +0x1\n"); ok {
		t.Error("a SIGQUIT dump was taken for a crash")
	}
}

func TestParseTraceWithoutItsFirstLine(t *testing.T) {
	const frame = "\n\t/usr/local/go/src/runtime/x.go:1 +0x1 fp=0x1 sp=0x1 pc=0x1\n"
	const end = "main.main()\n\t/build/main.go:9 +0x1\n"
	for text, want := range map[string]string{
		"\nruntime stack:\nruntime.throw({0x1, 0x2})" + frame + "runtime.checkmcount()" + frame + "\ngoroutine 1 [running]:\n" + end:    "thread_limit",
		"\ngoroutine 1 gp=0x1 m=3 mp=0x2 [running]:\nruntime.throw({0x1, 0x2})" + frame + "runtime.(*mcache).refill(0x1)" + frame + end: "out_of_memory",
		"\ngoroutine 1 [running]:\nruntime.throw({0x1, 0x2})" + frame + "runtime.unheardOf()" + frame + end:                             TypeOther,
	} {
		typ, stack, ok := parseTrace(text)
		if !ok || typ != want || !reflect.DeepEqual(stack, []Frame{{"main.main", "main.go", 9}}) {
			t.Errorf("%q %+v %v, want %q from %q", typ, stack, ok, want, text)
		}
	}
	for _, text := range []string{"", "\n", "goroutine 1 [running]:\n" + end, "some text\n"} {
		if typ, _, ok := parseTrace(text); ok {
			t.Errorf("%q was taken for a crash (%s)", text, typ)
		}
	}
}

// FuzzParseTrace checks that whatever a crash file holds, a report passes Clean unchanged
// and carries no character outside the patterns.
func FuzzParseTrace(f *testing.F) {
	f.Add(nilTrace)
	f.Add("panic: a\n\tgoroutine 1 [running]:\n\tx.y(0x1)\n\t\t/a b/c.go:1\n")
	f.Add("\nruntime stack:\nruntime.throw({0x1})\n\t/a/b.go:1 +0x1\n\ngoroutine 1 gp=0x1 [running]:\nmain.main()\n\t/a/b.go:1 +0x1\n")
	f.Add("fatal error: concurrent map writes\n\ngoroutine 1 [running]:\na(\n)\n\t:1\n")
	f.Fuzz(func(t *testing.T, text string) {
		typ, stack, ok := parseTrace(text)
		if !ok {
			return
		}
		r := valid()
		r.Type, r.Stack = typ, stack
		got, ok := r.Clean()
		if !ok || got.Type != typ || len(got.Stack) != len(stack) {
			t.Fatalf("Clean changed %+v to %+v", r, got)
		}
		for _, fr := range got.Stack {
			if strings.ContainsAny(fr.Func+fr.File, "@ \t\n\"'=:?&") || strings.ContainsAny(fr.File, `/\`) {
				raw, _ := json.Marshal(fr)
				t.Fatalf("frame %s", raw)
			}
		}
	})
}
