package main

import (
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"odac/internal/api"
	"odac/internal/logx"
)

// TestServerSmoke builds the binary and runs it with an isolated HOME: it
// must write pid/started/os/arch into server.json via autosave, keep
// running, and exit with 143 on SIGTERM.
func TestServerSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("smoke test builds a binary")
	}

	bin := filepath.Join(t.TempDir(), "odac-server")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}

	home := t.TempDir()
	cmd := exec.Command(bin)
	// ODAC_API_ADDR :0 keeps parallel test runs (and a dev machine's real
	// server) off the contract port 1453.
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "ODAC_API_ADDR=127.0.0.1:0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
	}()

	serverJSON := filepath.Join(home, ".odac", "config", "server.json")
	// Generous: under a fully parallel ./odac/... run the binary competes
	// with several concurrent go-build invocations for CPU.
	deadline := time.Now().Add(15 * time.Second)
	var srv map[string]any
	for {
		raw, err := os.ReadFile(serverJSON)
		if err == nil {
			var parsed map[string]map[string]any
			if json.Unmarshal(raw, &parsed) == nil && parsed["server"]["pid"] != nil {
				srv = parsed["server"]
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("server.json never autosaved with a pid (last err: %v)", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if pid, _ := srv["pid"].(float64); int(pid) != cmd.Process.Pid {
		t.Errorf("server.pid = %v, want %d", srv["pid"], cmd.Process.Pid)
	}
	if started, _ := srv["started"].(float64); started <= 0 {
		t.Errorf("server.started = %v, want ms epoch", srv["started"])
	}
	if srv["os"] == "windows" || srv["arch"] == "amd64" {
		t.Errorf("server.os/arch not in Node vocabulary: %v/%v", srv["os"], srv["arch"])
	}

	// Still alive after startup settles (no early exit).
	time.Sleep(300 * time.Millisecond)
	if cmd.ProcessState != nil {
		t.Fatal("server exited prematurely")
	}

	if runtime.GOOS == "windows" {
		return
	}
	cmd.Process.Signal(syscall.SIGTERM)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case <-exited:
		if code := cmd.ProcessState.ExitCode(); code != 143 {
			t.Fatalf("exit code on SIGTERM = %d, want 143", code)
		}
	case <-time.After(hubStopTimeout + 2*time.Second):
		t.Fatal("server did not exit on SIGTERM")
	}
}

// TestServerSpawnsDataPlaneModules verifies the 3.2 wiring end to end: with
// stub module binaries in ODAC_BIN_DIR, the orchestrator must spawn the proxy
// immediately after ready and mail one second later, claiming their PID
// files. DNS is not asserted — its spawn waits for IP detection, whose
// duration depends on the network environment.
func TestServerSpawnsDataPlaneModules(t *testing.T) {
	if testing.Short() {
		t.Skip("smoke test builds a binary")
	}
	if runtime.GOOS == "windows" {
		t.Skip("stub modules are shell scripts")
	}

	bin := filepath.Join(t.TempDir(), "odac-server")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}

	modDir := t.TempDir()
	for _, name := range []string{"odac-proxy", "odac-dns", "odac-mail"} {
		script := []byte("#!/bin/sh\nsleep 300\n")
		if err := os.WriteFile(filepath.Join(modDir, name), script, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	home := t.TempDir()
	runDir := filepath.Join(home, ".odac", "control")
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home,
		"ODAC_BIN_DIR="+modDir, "ODAC_API_ADDR=127.0.0.1:0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		// The modules are detached and survive the server — kill via PID files.
		for _, name := range []string{"proxy", "dns", "mail"} {
			raw, err := os.ReadFile(filepath.Join(runDir, name+"-default.pid"))
			if err != nil {
				continue
			}
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				if p, err := os.FindProcess(pid); err == nil {
					p.Kill()
				}
			}
		}
		cmd.Process.Kill()
		cmd.Wait()
	}()

	for _, name := range []string{"proxy", "mail"} {
		pidFile := filepath.Join(runDir, name+"-default.pid")
		deadline := time.Now().Add(10 * time.Second)
		for {
			if raw, err := os.ReadFile(pidFile); err == nil {
				if pid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && pid > 0 {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s pid file never claimed", name)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	// The run dir is mounted at /odac into apps with an API grant, and a
	// read-only mount does not stop connect(): api.sock is all it may hold.
	entries, err := os.ReadDir(filepath.Join(home, ".odac", "run"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "api.sock" {
			t.Errorf("app-mounted run dir holds %s", e.Name())
		}
	}
}

// TestServerAPIRoundTrip verifies the 3.3 wiring end to end: the real server
// binary answers contract-0.1 requests over its TCP socket — dns.list with
// seeded zones using root auth from the config file, plus the unauthorized
// and unknown_action error paths.
func TestServerAPIRoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("smoke test builds a binary")
	}

	bin := filepath.Join(t.TempDir(), "odac-server")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}

	// Short HOME: api.sock must fit the unix socket path limit.
	home, err := os.MkdirTemp("", "oh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })

	// Seed a DNS zone before start; dns.list must serve it back.
	cfgDir := filepath.Join(home, ".odac", "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	seed := `{"dns":{"seeded.test":{"soa":{"serial":2026010101},"records":[` +
		`{"id":"r1","name":"seeded.test","ttl":3600,"type":"A","value":"9.9.9.9"}]}}}`
	if err := os.WriteFile(filepath.Join(cfgDir, "dns.json"), []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	// A just-freed port for the API listener.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	apiAddr := probe.Addr().String()
	probe.Close()

	cmd := exec.Command(bin)
	// ODAC_HUB_URL points at a dead local port so the auth action answers
	// its deterministic connection-refused failure instead of dialing the
	// real cloud.
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "ODAC_API_ADDR="+apiAddr,
		"ODAC_HUB_URL=http://127.0.0.1:9")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
	}()

	// Root auth lands in api.json via autosave shortly after Init.
	var auth string
	deadline := time.Now().Add(10 * time.Second)
	for auth == "" {
		if raw, err := os.ReadFile(filepath.Join(cfgDir, "api.json")); err == nil {
			var parsed map[string]map[string]any
			if json.Unmarshal(raw, &parsed) == nil {
				auth, _ = parsed["api"]["auth"].(string)
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("api.json never gained an auth token")
		}
		time.Sleep(20 * time.Millisecond)
	}

	call := func(payload string) map[string]json.RawMessage {
		t.Helper()
		var conn net.Conn
		deadline := time.Now().Add(10 * time.Second)
		for {
			var err error
			conn, err = net.DialTimeout("tcp", apiAddr, time.Second)
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("API port never opened: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
		}
		defer conn.Close()
		if _, err := conn.Write([]byte(payload)); err != nil {
			t.Fatal(err)
		}
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 64*1024)
		n, _ := conn.Read(buf)
		var resp map[string]json.RawMessage
		if err := json.Unmarshal(buf[:n], &resp); err != nil {
			t.Fatalf("bad response %q: %v", buf[:n], err)
		}
		return resp
	}

	resp := call(`{"auth":"` + auth + `","action":"dns.list","data":[]}`)
	if string(resp["result"]) != "true" {
		t.Fatalf("dns.list result = %s", resp["result"])
	}
	var zones map[string]map[string]any
	if err := json.Unmarshal(resp["data"], &zones); err != nil || zones["seeded.test"] == nil {
		t.Errorf("dns.list data = %s", resp["data"])
	}

	// app.list is registered since 3.4e; an empty install answers [].
	resp = call(`{"auth":"` + auth + `","action":"app.list","data":[]}`)
	if string(resp["result"]) != "true" || string(resp["data"]) != "[]" {
		t.Errorf("app.list = result %s data %s", resp["result"], resp["data"])
	}

	// domain.list is registered since 3.5; an empty install answers [].
	resp = call(`{"auth":"` + auth + `","action":"domain.list","data":[]}`)
	if string(resp["result"]) != "true" || string(resp["data"]) != "[]" {
		t.Errorf("domain.list = result %s data %s", resp["result"], resp["data"])
	}

	// auth is registered now (3.6): the dead ODAC_HUB_URL answers the
	// Node-parity connection-refused shape {result:false, message:null,
	// data:{}} (the thrown Error instance stringifies to {}).
	resp = call(`{"auth":"` + auth + `","action":"auth","data":["e2ecode123"]}`)
	if string(resp["result"]) != "false" || string(resp["message"]) != "null" || string(resp["data"]) != "{}" {
		t.Errorf("auth = result %s message %s data %s", resp["result"], resp["message"], resp["data"])
	}

	// Every Node action is registered as of 3.7 — a fabricated name is the
	// unknown-action probe now (Node answers the same for any unknown name).
	// `update` itself is NOT probed here: it would docker-pull for real.
	resp = call(`{"auth":"` + auth + `","action":"no.such.action","data":[]}`)
	if string(resp["message"]) != `"unknown_action"` {
		t.Errorf("unregistered action = %s", resp["message"])
	}

	resp = call(`{"auth":"nope","action":"dns.list","data":[]}`)
	if string(resp["message"]) != `"unauthorized"` {
		t.Errorf("bad auth = %s", resp["message"])
	}

	// The unix socket serves the same protocol. It opens right after the TCP
	// listener, so an answering TCP port does not mean it is there yet.
	if runtime.GOOS != "windows" {
		sock := filepath.Join(home, ".odac", "run", "api.sock")
		var conn net.Conn
		deadline := time.Now().Add(10 * time.Second)
		for {
			var err error
			if conn, err = net.Dial("unix", sock); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("unix dial: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
		}
		defer conn.Close()
		conn.Write([]byte(`{"auth":"` + auth + `","action":"dns.list","data":[]}`))
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 64*1024)
		n, _ := conn.Read(buf)
		if !strings.Contains(string(buf[:n]), `"result":true`) {
			t.Errorf("unix socket reply = %s", buf[:n])
		}
	}
}

// TestDocumentedActionsMatchRegistry keeps docs/server/03-app/08-api-access.md
// honest: that table is the contract apps are written against, so it must list
// exactly the grantable actions. A new (or renamed) action must not land
// without a row, and an action closed to apps must not keep one. main.go is
// read as text, which costs nothing and needs no production surface to
// enumerate the registry.
func TestDocumentedActionsMatchRegistry(t *testing.T) {
	registered := map[string]bool{}
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	for _, m := range regexp.MustCompile(`Register\("([a-z.]+)"`).FindAllStringSubmatch(string(src), -1) {
		registered[m[1]] = true
	}
	if len(registered) == 0 {
		t.Fatal("no Register calls found; the pattern no longer matches")
	}

	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "server", "03-app", "08-api-access.md"))
	if err != nil {
		t.Fatalf("read the API access doc: %v", err)
	}
	documented := map[string]bool{}
	for _, m := range regexp.MustCompile("(?m)^\\| `([a-z.]+)` \\|").FindAllStringSubmatch(string(doc), -1) {
		documented[m[1]] = true
	}

	for action := range registered {
		if api.AppMayCall(action) && !documented[action] {
			t.Errorf("action %q is grantable but missing from the API access doc", action)
		}
		if !api.AppMayCall(action) && documented[action] {
			t.Errorf("action %q is closed to apps but still documented as available", action)
		}
	}
	for action := range documented {
		if !registered[action] {
			t.Errorf("action %q is documented but no longer registered", action)
		}
	}
}

func TestAwaitShutdownClosesTheHub(t *testing.T) {
	sig := make(chan os.Signal, 1)
	sig <- syscall.SIGTERM
	stopped := false
	code := awaitShutdown(logx.New("Test"), sig, time.Second, func() { stopped = true })
	if !stopped {
		t.Fatal("the Hub was not stopped")
	}
	if code != 143 {
		t.Fatalf("exit code %d, want 143", code)
	}
}

func TestAwaitShutdownRunsEveryStop(t *testing.T) {
	sig := make(chan os.Signal, 1)
	sig <- syscall.SIGTERM
	var hub, analytics atomic.Bool
	awaitShutdown(logx.New("Test"), sig, time.Second, func() { hub.Store(true) }, func() { analytics.Store(true) })
	if !hub.Load() || !analytics.Load() {
		t.Fatalf("hub stopped %v, analytics stopped %v", hub.Load(), analytics.Load())
	}
}

func TestAwaitShutdownDoesNotWaitPastTimeout(t *testing.T) {
	sig := make(chan os.Signal, 1)
	sig <- os.Interrupt
	block := make(chan struct{})
	defer close(block)
	start := time.Now()
	code := awaitShutdown(logx.New("Test"), sig, 100*time.Millisecond, func() { <-block })
	if took := time.Since(start); took > time.Second {
		t.Fatalf("awaitShutdown took %v", took)
	}
	if code != 130 {
		t.Fatalf("exit code %d, want 130", code)
	}
}
