package report

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func valid() Report {
	return Report{
		Kind: KindCrash, Component: Proxy, Type: "nil_pointer", Count: 1, First: 1, Last: 2,
		Stack:   []Frame{{Func: "odac/internal/proxy/proxy.(*Proxy).ServeHTTP", File: "proxy.go", Line: 12}},
		Version: "2.5.2", OS: "linux", OSVersion: "ubuntu 24.04", Arch: "arm64",
	}
}

func TestCleanKeepsAValidReport(t *testing.T) {
	got, ok := valid().Clean()
	if !ok || !reflect.DeepEqual(got, valid()) {
		t.Fatalf("Clean changed a valid report: %+v, %v", got, ok)
	}
}

func TestCleanRefusesWhatItCannotName(t *testing.T) {
	for name, change := range map[string]func(*Report){
		"kind":      func(r *Report) { r.Kind = "message" },
		"component": func(r *Report) { r.Component = "my-app" },
		"version":   func(r *Report) { r.Version = "2.5.2 of shop.example.test" },
	} {
		r := valid()
		change(&r)
		if got, ok := r.Clean(); ok {
			t.Errorf("%s: accepted %+v", name, got)
		}
	}
}

func TestCleanDropsForeignContentFromEveryField(t *testing.T) {
	const secret = "alice@example.test hunter2"
	r := valid()
	r.Type, r.Code, r.OS, r.OSVersion, r.Arch = secret, secret, secret, secret, secret
	r.Stack = append(r.Stack,
		Frame{Func: secret},
		Frame{Func: "odac/internal/api.F", File: "/home/alice/" + secret, Line: 3},
		Frame{Func: "runtime.gopanic", File: "panic.go", Line: 1},
		Frame{Func: strings.Repeat("a", maxFuncLen+1)},
	)
	got, ok := r.Clean()
	if !ok {
		t.Fatal("refused")
	}
	raw, _ := json.Marshal(got)
	for _, s := range []string{"alice", "hunter2", "home"} {
		if strings.Contains(string(raw), s) {
			t.Errorf("%q passed: %s", s, raw)
		}
	}
	if got.Type != TypeOther || len(got.Stack) != 2 || got.Stack[1] != (Frame{Func: "odac/internal/api.F"}) {
		t.Errorf("got %+v", got)
	}
}

func TestCleanBoundsTheStack(t *testing.T) {
	r := valid()
	for range 100 {
		r.Stack = append(r.Stack, r.Stack[0])
	}
	if got, _ := r.Clean(); len(got.Stack) != maxFrames {
		t.Errorf("%d frames", len(got.Stack))
	}
}

func TestFingerprint(t *testing.T) {
	base := valid().Fingerprint()
	same := valid()
	same.Stack[0].Line, same.Version, same.Count = 999, "2.6.0", 7
	same.Stack = append(same.Stack, Frame{Func: "net/http.HandlerFunc.ServeHTTP"})
	if same.Fingerprint() != base {
		t.Error("a line, release, count or library frame changed the fingerprint")
	}
	for name, change := range map[string]func(*Report){
		"component": func(r *Report) { r.Component = Mail },
		"type":      func(r *Report) { r.Type = "panic" },
		"function":  func(r *Report) { r.Stack[0].Func = "odac/internal/proxy/proxy.other" },
	} {
		r := valid()
		change(&r)
		if r.Fingerprint() == base {
			t.Errorf("another %s has the same fingerprint", name)
		}
	}
}
