package main

import (
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"

	"odac/internal/apiproto"
)

// reportServer answers like odac-server and records what was asked of it.
func reportServer(t *testing.T, state string, locked bool) (string, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	addr := fakeServer(t, func(req apiproto.Request, conn net.Conn) {
		raw, _ := json.Marshal(req.Data)
		mu.Lock()
		got = append(got, req.Action+string(raw))
		mu.Unlock()
		data, _ := json.Marshal(map[string]any{"errors": state, "locked": locked})
		conn.Write([]byte(`{"id":"r","result":true,"message":"MSG","data":` + string(data) + `}`))
	})
	return addr, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return got
	}
}

func TestAuthAsksForErrorReportsOnce(t *testing.T) {
	const ask, yes, no = `report.config[]`, `report.config[{"errors":true}]`, `report.config[{"errors":false}]`
	for name, tc := range map[string]struct {
		state    string
		locked   bool
		terminal bool
		answer   string
		want     []string
	}{
		"yes":           {"unset", false, true, "y\n", []string{ask, yes}},
		"no":            {"unset", false, true, "n\n", []string{ask, no}},
		"enter is no":   {"unset", false, true, "\n", []string{ask, no}},
		"no terminal":   {"unset", false, false, "y\n", nil},
		"answered no":   {"off", false, true, "y\n", []string{ask}},
		"answered yes":  {"on", false, true, "n\n", []string{ask}},
		"set by server": {"unset", true, true, "y\n", []string{ask}},
	} {
		t.Run(name, func(t *testing.T) {
			addr, got := reportServer(t, tc.state, tc.locked)
			a, out, _ := testApp(t, addr)
			a.in = strings.NewReader(tc.answer)
			a.terminal = func() bool { return tc.terminal }
			if code := a.run([]string{"auth", "KEY"}); code != 0 {
				t.Fatalf("exit %d", code)
			}
			want := append([]string{`auth["KEY"]`}, tc.want...)
			if strings.Join(got(), " ") != strings.Join(want, " ") {
				t.Errorf("sent %v, want %v", got(), want)
			}
			if asked := strings.Contains(out.String(), "[y/N]"); asked != (len(tc.want) == 2) {
				t.Errorf("asked = %v", asked)
			}
		})
	}
}

func TestFailedAuthAsksNothing(t *testing.T) {
	addr := fakeServer(t, func(req apiproto.Request, conn net.Conn) {
		if req.Action != "auth" {
			t.Errorf("sent %s", req.Action)
		}
		conn.Write([]byte(`{"id":"r","result":false,"message":"no"}`))
	})
	a, _, _ := testApp(t, addr)
	a.terminal = func() bool { return true }
	if code := a.run([]string{"auth", "KEY"}); code != 1 {
		t.Fatalf("exit %d", code)
	}
}

func TestReportStatusSaysHowToChangeIt(t *testing.T) {
	for state, want := range map[string]string{"unset": "report on", "off": "report on", "on": "report off", "locked": ""} {
		addr, _ := reportServer(t, state, state == "locked")
		a, out, errOut := testApp(t, addr)
		if code := a.run([]string{"report"}); code != 0 {
			t.Fatalf("%s: exit %d: %s", state, code, errOut)
		}
		if !strings.Contains(out.String(), "MSG") || !strings.Contains(out.String(), want) {
			t.Errorf("%s printed %q", state, out)
		}
		if state == "locked" && strings.Contains(out.String(), "Turn them") {
			t.Errorf("a locked server offers a switch: %q", out)
		}
	}
}
