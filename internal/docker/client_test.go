package docker

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/system"
	"github.com/docker/go-connections/nat"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"

	"odac/internal/gpu"
	"odac/internal/kernel"
	"odac/internal/logx"
	"odac/internal/resources"
	"odac/internal/rundir"
)

func newTestClient(t *testing.T, f *fakeAPI) *Client {
	t.Helper()
	return New(f, Options{LogsRoot: t.TempDir()})
}

func TestAvailability(t *testing.T) {
	f := newFakeAPI()
	if !newTestClient(t, f).Available() {
		t.Error("ping ok should mean available")
	}

	f2 := newFakeAPI()
	f2.pingErr = notFoundErr{"down"}
	c := newTestClient(t, f2)
	if c.Available() {
		t.Error("ping failure should mean unavailable")
	}
	// Unavailable clients no-op instead of calling the API (Node: return false).
	if started, err := c.RunApp("x", RunOptions{Image: "img"}, nil, nil); started || err != nil {
		t.Errorf("RunApp while unavailable should be a (false, nil) no-op, got (%v, %v)", started, err)
	}
	if len(f2.created) != 0 {
		t.Error("no container should be created while unavailable")
	}
}

func TestRuntimes(t *testing.T) {
	f := newFakeAPI()
	f.info = system.Info{Runtimes: map[string]system.RuntimeWithStatus{
		"runc":   {},
		"nvidia": {},
	}}
	if got := newTestClient(t, f).Runtimes(); !reflect.DeepEqual(got, []string{"nvidia", "runc"}) {
		t.Errorf("Runtimes() = %v, want sorted [nvidia runc]", got)
	}

	// A failing daemon call degrades to "no evidence", never to a panic:
	// the GPU gate must stay closed rather than guess.
	f2 := newFakeAPI()
	f2.infoErr = notFoundErr{"boom"}
	if got := newTestClient(t, f2).Runtimes(); len(got) != 0 {
		t.Errorf("Runtimes() on error = %v, want empty", got)
	}

	f3 := newFakeAPI()
	f3.pingErr = notFoundErr{"down"}
	if got := newTestClient(t, f3).Runtimes(); got != nil {
		t.Errorf("Runtimes() while unavailable = %v, want nil", got)
	}
}

func TestResolveHostPath(t *testing.T) {
	c := newTestClient(t, newFakeAPI())
	if got := c.ResolveHostPath("/app/x"); got != "/app/x" {
		t.Errorf("no host root: %q", got)
	}
	c.hostRoot = "/var/odac"
	if got := c.ResolveHostPath("/app/apps/site"); got != "/var/odac/apps/site" {
		t.Errorf("host root mapping: %q", got)
	}
	if got := c.ResolveHostPath("/other/path"); got != "/other/path" {
		t.Errorf("non-/app path must pass through: %q", got)
	}
}

func TestRunAppPortAssembly(t *testing.T) {
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	c := newTestClient(t, f)

	started, err := c.RunApp("myapp", RunOptions{
		Image: "img",
		Ports: []map[string]any{
			{"host": "proxy", "container": 3000.0},                 // skipped: proxy-routed
			{"host": 8080.0, "container": 80.0},                    // loopback publish
			{"host": 9090.0, "container": 80.0, "public": true},    // public publish, same container port
			{"host": "7000", "container": 7000.0, "public": false}, // string host port
		},
		Volumes: []Mount{{Host: "/data", Container: "/data"}},
		Devices: []Device{{Host: "/dev/ttyACM0"}},
		Env:     map[string]string{"B": "2", "A": "1"},
		Cmd:     []string{"run", "it"},
		User:    "root",
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !started {
		t.Error("successful RunApp must report started=true")
	}

	if len(f.created) != 1 {
		t.Fatalf("created %d containers", len(f.created))
	}
	call := f.created[0]
	if call.Name != "myapp" {
		t.Errorf("name = %q", call.Name)
	}

	hc := call.HostConfig
	wantBindings := nat.PortMap{
		"80/tcp": {
			{HostIP: "127.0.0.1", HostPort: "8080"},
			{HostIP: "", HostPort: "9090"},
		},
		"7000/tcp": {{HostIP: "127.0.0.1", HostPort: "7000"}},
	}
	if !reflect.DeepEqual(hc.PortBindings, wantBindings) {
		t.Errorf("port bindings = %#v", hc.PortBindings)
	}
	if _, ok := call.Config.ExposedPorts["3000/tcp"]; ok {
		t.Error("proxy-routed port must not be exposed")
	}
	if _, ok := call.Config.ExposedPorts["80/tcp"]; !ok {
		t.Error("published port must be exposed")
	}

	if hc.RestartPolicy.Name != "unless-stopped" {
		t.Errorf("restart policy = %q", hc.RestartPolicy.Name)
	}
	if string(hc.NetworkMode) != "odac-network" {
		t.Errorf("network mode = %q", hc.NetworkMode)
	}
	if len(hc.Binds) != 1 || hc.Binds[0] != "/data:/data" {
		t.Errorf("binds = %v", hc.Binds)
	}
	if len(hc.Resources.Devices) != 1 || hc.Resources.Devices[0].PathInContainer != "/dev/ttyACM0" {
		t.Errorf("devices = %v", hc.Resources.Devices)
	}
	if !reflect.DeepEqual(call.Config.Env, []string{"A=1", "B=2"}) {
		t.Errorf("env = %v (want sorted)", call.Config.Env)
	}
	if call.Config.User != "root" || hc.Privileged {
		t.Errorf("user/privileged = %q/%v", call.Config.User, hc.Privileged)
	}
	if !reflect.DeepEqual([]string(call.Config.Cmd), []string{"run", "it"}) {
		t.Errorf("cmd = %v", call.Config.Cmd)
	}

	// Force-replace: the old name is removed before create, network ensured.
	if len(f.removed) == 0 || f.removed[0] != "myapp" {
		t.Errorf("existing container not removed first: %v", f.removed)
	}
	found := false
	for _, n := range f.networks {
		if n == "odac-network" {
			found = true
		}
	}
	if !found {
		t.Error("odac-network not ensured")
	}
	if len(f.started) != 1 {
		t.Errorf("started = %v", f.started)
	}
}

func TestRunAppPrivileged(t *testing.T) {
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	c := newTestClient(t, f)
	if _, err := c.RunApp("p", RunOptions{Image: "img", Privileged: true}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !f.created[0].HostConfig.Privileged {
		t.Error("privileged flag lost")
	}
}

// Host networking swaps the shared bridge for the host namespace: no bridge
// to ensure, and published mappings are dropped because the daemon discards
// them anyway (the app binds the host port itself).
func TestRunAppHostNetwork(t *testing.T) {
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	c := newTestClient(t, f)
	opts := RunOptions{
		Image:       "img",
		NetworkMode: "host",
		Ports: []map[string]any{
			{"host": 8080.0, "container": 80.0},
			{"host": "proxy", "container": 3000.0},
		},
	}
	if _, err := c.RunApp("h", opts, nil, nil); err != nil {
		t.Fatal(err)
	}
	call := f.created[0]
	if string(call.HostConfig.NetworkMode) != "host" {
		t.Errorf("network mode = %q", call.HostConfig.NetworkMode)
	}
	if len(call.HostConfig.PortBindings) != 0 {
		t.Errorf("port bindings = %#v, want none in host mode", call.HostConfig.PortBindings)
	}
	if len(call.Config.ExposedPorts) != 0 {
		t.Errorf("exposed ports = %#v, want none in host mode", call.Config.ExposedPorts)
	}
	for _, n := range f.networks {
		if n == "odac-network" {
			t.Error("odac-network ensured for a host-network container")
		}
	}
}

// Isolated apps go on their own bridge, and that bridge MUST carry Docker's
// `internal` flag — the flag is the whole guarantee. Without it the app keeps
// full internet access while reporting itself isolated.
func TestRunAppIsolatedNetwork(t *testing.T) {
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	c := newTestClient(t, f)
	if _, err := c.RunApp("i", RunOptions{Image: "img", Isolated: true}, nil, nil); err != nil {
		t.Fatal(err)
	}

	if got := string(f.created[0].HostConfig.NetworkMode); got != IsolatedNetwork {
		t.Errorf("network mode = %q, want %q", got, IsolatedNetwork)
	}
	opts, ok := f.netCreateOpts[IsolatedNetwork]
	if !ok {
		t.Fatalf("%s never created: %v", IsolatedNetwork, f.networks)
	}
	if !opts.Internal {
		t.Error("isolated network created WITHOUT the internal flag: egress is wide open")
	}
	if opts.Driver != "bridge" {
		t.Errorf("driver = %q", opts.Driver)
	}
	// The shared egress-capable bridge must not be touched for an isolated app.
	for _, n := range f.networks {
		if n == "odac-network" {
			t.Error("shared bridge ensured for an isolated app")
		}
	}
}

// An existing network of that name without the flag is a silent hole, so the
// client must not adopt it quietly. It reuses the network (Docker cannot
// retrofit the flag) but says so at Error level.
func TestRunAppIsolatedWarnsOnNonInternalNetwork(t *testing.T) {
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	f.networks = []string{IsolatedNetwork}
	f.preInternal = map[string]bool{IsolatedNetwork: false}

	var logged bytes.Buffer
	old := logx.Stderr
	logx.Stderr = &logged
	t.Cleanup(func() { logx.Stderr = old })

	c := newTestClient(t, f)
	if _, err := c.RunApp("i", RunOptions{Image: "img", Isolated: true}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logged.String(), "NOT internal") {
		t.Errorf("no warning for a non-internal isolated network:\n%s", logged.String())
	}
	if _, created := f.netCreateOpts[IsolatedNetwork]; created {
		t.Error("existing network recreated")
	}
}

// An unset NetworkMode must keep the shared bridge — no config migration.
func TestRunAppDefaultsToBridge(t *testing.T) {
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	c := newTestClient(t, f)
	if _, err := c.RunApp("b", RunOptions{Image: "img"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if string(f.created[0].HostConfig.NetworkMode) != "odac-network" {
		t.Errorf("network mode = %q", f.created[0].HostConfig.NetworkMode)
	}
}

// NVIDIA is passed through DeviceRequests — the wire form of `--gpus`.
func TestRunAppGPUNvidia(t *testing.T) {
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	c := newTestClient(t, f)

	if _, err := c.RunApp("ai", RunOptions{
		Image: "img",
		GPU:   &gpu.Spec{Vendor: gpu.VendorNvidia, Runtime: gpu.RuntimeNvidia, Count: gpu.CountAll},
	}, nil, nil); err != nil {
		t.Fatal(err)
	}

	requests := f.created[0].HostConfig.Resources.DeviceRequests
	if len(requests) != 1 {
		t.Fatalf("DeviceRequests = %+v", requests)
	}
	want := container.DeviceRequest{
		Driver:       "nvidia",
		Count:        -1,
		Capabilities: [][]string{{"gpu"}},
	}
	if !reflect.DeepEqual(requests[0], want) {
		t.Errorf("DeviceRequest = %+v, want %+v", requests[0], want)
	}
	if devices := f.created[0].HostConfig.Resources.Devices; len(devices) != 0 {
		t.Errorf("NVIDIA must not map device nodes: %+v", devices)
	}

	// An explicit count reaches Docker verbatim.
	f2 := newFakeAPI()
	f2.images["img"] = image.InspectResponse{}
	if _, err := newTestClient(t, f2).RunApp("ai2", RunOptions{
		Image: "img",
		GPU:   &gpu.Spec{Vendor: gpu.VendorNvidia, Runtime: gpu.RuntimeNvidia, Count: 2},
	}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := f2.created[0].HostConfig.Resources.DeviceRequests[0].Count; got != 2 {
		t.Errorf("Count = %d, want 2", got)
	}
}

// ROCm and Intel need device nodes, not a device driver: their userspace
// ships inside the image. App-declared devices survive alongside them.
// fakeRenderGroups pins the host's render group ids for a test.
func fakeRenderGroups(t *testing.T, gids ...string) {
	t.Helper()
	previous := renderGroups
	renderGroups = func() []string { return gids }
	t.Cleanup(func() { renderGroups = previous })
}

func TestRunAppGPUDeviceNodes(t *testing.T) {
	for _, tc := range []struct {
		runtime string
		vendor  string
		want    []string
	}{
		{gpu.RuntimeROCm, gpu.VendorAMD, []string{"/dev/ttyACM0", "/dev/kfd", "/dev/dri"}},
		{gpu.RuntimeIntel, gpu.VendorIntel, []string{"/dev/ttyACM0", "/dev/dri"}},
	} {
		t.Run(tc.runtime, func(t *testing.T) {
			fakeRenderGroups(t, "44", "993")
			f := newFakeAPI()
			f.images["img"] = image.InspectResponse{}
			if _, err := newTestClient(t, f).RunApp("ai", RunOptions{
				Image:   "img",
				Devices: []Device{{Host: "/dev/ttyACM0"}},
				GPU:     &gpu.Spec{Vendor: tc.vendor, Runtime: tc.runtime, Count: gpu.CountAll},
			}, nil, nil); err != nil {
				t.Fatal(err)
			}

			resources := f.created[0].HostConfig.Resources
			if len(resources.DeviceRequests) != 0 {
				t.Errorf("%s must not use DeviceRequests: %+v", tc.runtime, resources.DeviceRequests)
			}
			var got []string
			for _, device := range resources.Devices {
				if device.PathOnHost != device.PathInContainer || device.CgroupPermissions != "rwm" {
					t.Errorf("device mapping = %+v", device)
				}
				got = append(got, device.PathOnHost)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("devices = %v, want %v", got, tc.want)
			}
			// A node the container may not open is the same as no node.
			if groups := f.created[0].HostConfig.GroupAdd; !reflect.DeepEqual(groups, []string{"44", "993"}) {
				t.Errorf("GroupAdd = %v", groups)
			}
		})
	}
}

// NVIDIA's runtime handles device access itself; adding host groups there
// would be noise.
func TestRunAppGPUNvidiaTakesNoGroups(t *testing.T) {
	fakeRenderGroups(t, "44")
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	if _, err := newTestClient(t, f).RunApp("ai", RunOptions{
		Image: "img",
		GPU:   &gpu.Spec{Vendor: gpu.VendorNvidia, Runtime: gpu.RuntimeNvidia, Count: gpu.CountAll},
	}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if groups := f.created[0].HostConfig.GroupAdd; len(groups) != 0 {
		t.Errorf("GroupAdd = %v, want none", groups)
	}
}

// A runtime with no passthrough branch must fail the run, not start the app
// on the CPU while the Cloud believes it scheduled a GPU workload.
func TestRunAppGPUUnknownRuntimeFails(t *testing.T) {
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	started, err := newTestClient(t, f).RunApp("ai", RunOptions{
		Image: "img",
		GPU:   &gpu.Spec{Vendor: "xpu", Runtime: "xpu", Count: gpu.CountAll},
	}, nil, nil)
	if err == nil || started {
		t.Fatalf("started = %v, err = %v", started, err)
	}
	if len(f.created) != 0 {
		t.Errorf("a container was created anyway: %+v", f.created)
	}
}

// A CPU app must look exactly like it did before GPUs existed.
func TestRunAppWithoutGPU(t *testing.T) {
	fakeRenderGroups(t, "44")
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	if _, err := newTestClient(t, f).RunApp("cpu", RunOptions{Image: "img"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	resources := f.created[0].HostConfig.Resources
	if len(resources.DeviceRequests) != 0 || len(resources.Devices) != 0 {
		t.Errorf("CPU app got %+v", resources)
	}
	if groups := f.created[0].HostConfig.GroupAdd; len(groups) != 0 {
		t.Errorf("CPU app got GroupAdd %v", groups)
	}
}

// TestRunAppCancellation pins the three isCancelled checkpoints from dev
// 8a399e6 + a4c6285 (no jest coverage there — this is the spec): before the
// image pull, after it, and between create and start, where the created
// container is force-removed.
func TestRunAppCancellation(t *testing.T) {
	runUntil := func(cancelAt int) (*fakeAPI, bool, error) {
		f := newFakeAPI()
		f.images["img"] = image.InspectResponse{}
		c := newTestClient(t, f)
		checks := 0
		started, err := c.RunApp("app", RunOptions{Image: "img"}, nil, func() bool {
			checks++
			return checks >= cancelAt
		})
		return f, started, err
	}

	t.Run("before image pull", func(t *testing.T) {
		f, started, err := runUntil(1)
		if started || err != nil {
			t.Fatalf("got (%v, %v), want (false, nil)", started, err)
		}
		if len(f.created) != 0 || len(f.started) != 0 {
			t.Errorf("created/started after cancel: %v %v", f.created, f.started)
		}
	})

	t.Run("after image pull", func(t *testing.T) {
		f, started, err := runUntil(2)
		if started || err != nil {
			t.Fatalf("got (%v, %v), want (false, nil)", started, err)
		}
		if len(f.created) != 0 || len(f.started) != 0 {
			t.Errorf("created/started after cancel: %v %v", f.created, f.started)
		}
	})

	t.Run("between create and start", func(t *testing.T) {
		f, started, err := runUntil(3)
		if started || err != nil {
			t.Fatalf("got (%v, %v), want (false, nil)", started, err)
		}
		if len(f.created) != 1 {
			t.Fatalf("created = %v", f.created)
		}
		if len(f.started) != 0 {
			t.Errorf("cancelled container was started: %v", f.started)
		}
		// The orphan is force-removed by its fresh ID (the name-keyed remove
		// at the top of RunApp is the force-replace, not this).
		id := f.created[0].ID
		removedByID := false
		for _, rm := range f.removed {
			if rm == id {
				removedByID = true
			}
		}
		if !removedByID {
			t.Errorf("created container %s not removed: %v", id, f.removed)
		}
	})

	t.Run("never cancelled runs to completion", func(t *testing.T) {
		f, started, err := runUntil(99)
		if !started || err != nil {
			t.Fatalf("got (%v, %v), want (true, nil)", started, err)
		}
		if len(f.started) != 1 {
			t.Errorf("started = %v", f.started)
		}
	})
}

func TestEnsureImagePullsOnlyWhenMissing(t *testing.T) {
	f := newFakeAPI()
	f.images["have:latest"] = image.InspectResponse{}
	c := newTestClient(t, f)

	var log bytes.Buffer
	if err := c.EnsureImage("have:latest", &log); err != nil {
		t.Fatal(err)
	}
	if len(f.pulled) != 0 {
		t.Error("existing image must not be pulled")
	}
	if !strings.Contains(log.String(), "already exists locally") {
		t.Errorf("log = %q", log.String())
	}

	log.Reset()
	f.pullBodies["need:1"] = `{"status":"Pulling fs layer","progress":"[==> ]"}` + "\n" +
		`{"stream":"raw line\n"}` + "\n"
	if err := c.EnsureImage("need:1", &log); err != nil {
		t.Fatal(err)
	}
	if len(f.pulled) != 1 || f.pulled[0] != "need:1" {
		t.Errorf("pulled = %v", f.pulled)
	}
	out := log.String()
	if !strings.Contains(out, "Pulling fs layer [==> ]\n") {
		t.Errorf("status+progress rendering missing: %q", out)
	}
	if !strings.Contains(out, "raw line\n") {
		t.Errorf("stream passthrough missing: %q", out)
	}
	if !strings.Contains(out, "pulled successfully") {
		t.Errorf("completion line missing: %q", out)
	}
}

func TestRefreshImage(t *testing.T) {
	f := newFakeAPI()
	f.images["golang:1.26-alpine"] = image.InspectResponse{}
	c := newTestClient(t, f)

	if err := c.RefreshImage("golang:1.26-alpine", nil); err != nil {
		t.Fatal(err)
	}
	if len(f.pulled) != 1 {
		t.Errorf("cached floating tag was not refreshed: pulled = %v", f.pulled)
	}

	f.pullBodies["node:22-alpine"] = `{"error":"toomanyrequests: rate limit"}` + "\n"
	f.images["node:22-alpine"] = image.InspectResponse{}
	var log bytes.Buffer
	if err := c.RefreshImage("node:22-alpine", &log); err != nil {
		t.Errorf("unreachable registry with a local copy must not fail: %v", err)
	}
	if !strings.Contains(log.String(), "using the local copy") || !strings.Contains(log.String(), "rate limit") {
		t.Errorf("log = %q", log.String())
	}

	f.pullBodies["gone:1"] = `{"error":"manifest unknown"}` + "\n"
	if err := c.RefreshImage("gone:1", nil); err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Errorf("no local copy: err = %v", err)
	}
}

func TestEnsureImagePullErrorEvent(t *testing.T) {
	f := newFakeAPI()
	f.pullBodies["bad:1"] = `{"error":"manifest unknown"}` + "\n"
	c := newTestClient(t, f)
	err := c.EnsureImage("bad:1", nil)
	var pull *PullError
	if !errors.As(err, &pull) || pull.Reason != ImageNotFound {
		t.Errorf("err = %#v, want a PullError", err)
	}
	if err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Errorf("err = %v", err)
	}
}

func TestCloneRepoCommandAssembly(t *testing.T) {
	f := newFakeAPI()
	f.images[gitImage] = image.InspectResponse{}
	c := newTestClient(t, f)

	if _, err := c.CloneRepo("https://github.com/u/r.git", "main", "/apps/r", "sekret", nil); err != nil {
		t.Fatal(err)
	}
	call := f.created[0]
	if got := call.Config.Cmd[0]; got != withHead(`git clone --depth 1 --branch "$GIT_BRANCH" -- "$GIT_REMOTE_URL" .`) {
		t.Errorf("cmd = %q", got)
	}
	wantEnv := []string{
		"GIT_REMOTE_URL=https://github.com/u/r.git",
		"GIT_CONFIG_COUNT=3",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0=/dev/null",
		"GIT_CONFIG_KEY_1=core.fsmonitor",
		"GIT_CONFIG_VALUE_1=false",
		"GIT_CONFIG_KEY_2=credential.https://github.com.helper",
		"GIT_CONFIG_VALUE_2=" + credentialHelper,
		"GIT_TOKEN=sekret",
		"GIT_BRANCH=main",
		"GIT_TERMINAL_PROMPT=0",
	}
	if !reflect.DeepEqual(call.Config.Env, wantEnv) {
		t.Errorf("env = %v", call.Config.Env)
	}
	if !reflect.DeepEqual([]string(call.Config.Entrypoint), []string{"sh", "-c"}) {
		t.Errorf("entrypoint = %v", call.Config.Entrypoint)
	}
	if call.Config.WorkingDir != "/git" || call.HostConfig.Binds[0] != "/apps/r:/git" {
		t.Errorf("workdir/binds = %q/%v", call.Config.WorkingDir, call.HostConfig.Binds)
	}
	assertSandboxed(t, f, call.HostConfig)
	// Ephemeral container force-removed afterwards.
	if f.removed[len(f.removed)-1] != call.ID {
		t.Errorf("git container not removed: %v", f.removed)
	}
}

func TestCloneRepoNoBranchNoToken(t *testing.T) {
	f := newFakeAPI()
	f.images[gitImage] = image.InspectResponse{}
	c := newTestClient(t, f)
	if _, err := c.CloneRepo("https://github.com/u/r.git", "", "/apps/r", "", nil); err != nil {
		t.Fatal(err)
	}
	call := f.created[0]
	if got := call.Config.Cmd[0]; got != withHead(`git clone --depth 1 -- "$GIT_REMOTE_URL" .`) {
		t.Errorf("cmd = %q", got)
	}
	wantEnv := []string{
		"GIT_REMOTE_URL=https://github.com/u/r.git",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0=/dev/null",
		"GIT_CONFIG_KEY_1=core.fsmonitor",
		"GIT_CONFIG_VALUE_1=false",
		"GIT_TERMINAL_PROMPT=0",
	}
	if !reflect.DeepEqual(call.Config.Env, wantEnv) {
		t.Errorf("env = %v", call.Config.Env)
	}
}

func TestCloneRepoFailureCode(t *testing.T) {
	f := newFakeAPI()
	f.images[gitImage] = image.InspectResponse{}
	c := newTestClient(t, f)
	// First created container will be ctr1.
	f.waitCodes["ctr1"] = 128
	_, err := c.CloneRepo("https://x/y.git", "", "/apps/y", "", nil)
	if err == nil || err.Error() != "Git clone failed with exit code 128." {
		t.Errorf("err = %v", err)
	}
}

func TestFetchRepoCommandAssembly(t *testing.T) {
	f := newFakeAPI()
	f.images[gitImage] = image.InspectResponse{}
	c := newTestClient(t, f)

	if _, err := c.FetchRepo("https://github.com/u/r.git", "dev", "/apps/r", "tok", "abc123", nil); err != nil {
		t.Fatal(err)
	}
	call := f.created[0]
	want := withHead(resetConfigScript + `git fetch --depth 1 -- origin "$GIT_COMMIT_SHA" && git reset --hard FETCH_HEAD --`)
	if got := call.Config.Cmd[0]; got != want {
		t.Errorf("cmd = %q", got)
	}
	wantEnv := []string{
		"GIT_BRANCH=dev",
		"GIT_COMMIT_SHA=abc123",
		"GIT_CONFIG_COUNT=3",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0=/dev/null",
		"GIT_CONFIG_KEY_1=core.fsmonitor",
		"GIT_CONFIG_VALUE_1=false",
		"GIT_CONFIG_KEY_2=credential.https://github.com.helper",
		"GIT_CONFIG_VALUE_2=" + credentialHelper,
		"GIT_TOKEN=tok",
		"GIT_REMOTE_URL=https://github.com/u/r.git",
		"GIT_TERMINAL_PROMPT=0",
	}
	if !reflect.DeepEqual(call.Config.Env, wantEnv) {
		t.Errorf("env = %v", call.Config.Env)
	}
	assertSandboxed(t, f, call.HostConfig)
}

// TestGitSandboxReportsHead pins how the built commit is learned: rev-parse
// runs in the same sandbox and is the only writer of stdout, everything else
// the step prints going to stderr.
func TestGitSandboxReportsHead(t *testing.T) {
	sha := strings.Repeat("ab", 20)
	f := newFakeAPI()
	f.images[gitImage] = image.InspectResponse{}
	f.logOutputs["ctr1"] = sha + "\n"
	f.logOutputs["ctr2"] = sha + "\n"
	c := newTestClient(t, f)

	head, err := c.CloneRepo("https://github.com/u/r.git", "main", "/apps/r", "", nil)
	if err != nil || head != sha {
		t.Fatalf("clone head = %q, err = %v", head, err)
	}
	head, err = c.FetchRepo("https://github.com/u/r.git", "main", "/apps/r", "", "", nil)
	if err != nil || head != sha {
		t.Fatalf("fetch head = %q, err = %v", head, err)
	}
	cmd := f.created[0].Config.Cmd[0]
	if !strings.HasPrefix(cmd, "{ git clone ") || !strings.HasSuffix(cmd, "; } 1>&2 && { git rev-parse --verify -q HEAD || true; }") {
		t.Errorf("cmd = %q", cmd)
	}
}

func TestGitSandboxHeadNeverFailsTheStep(t *testing.T) {
	f := newFakeAPI()
	f.images[gitImage] = image.InspectResponse{}
	f.logOutputs["ctr1"] = "HEAD\n" // what a bare rev-parse echoes when it cannot resolve
	c := newTestClient(t, f)

	head, err := c.CloneRepo("https://github.com/u/r.git", "", "/apps/r", "", nil)
	if err != nil || head != "" {
		t.Errorf("head = %q, err = %v", head, err)
	}
}

func TestParseHead(t *testing.T) {
	sha := strings.Repeat("0f", 20)
	cases := map[string]string{
		sha + "\n":                      sha,
		"  " + sha + "  ":               sha,
		strings.ToUpper(sha):            "",
		sha[:12]:                        "",
		sha + "\n" + sha:                "",
		strings.Repeat("0f", 32) + "\n": "", // SHA-256 object name
		"":                              "",
	}
	for in, want := range cases {
		if got := parseHead([]byte(in)); got != want {
			t.Errorf("parseHead(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBoundedBufferKeepsPrefix(t *testing.T) {
	b := &boundedBuffer{max: 4}
	if n, _ := b.Write([]byte("abc")); n != 3 {
		t.Errorf("short write reported %d", n)
	}
	if n, _ := b.Write([]byte("defgh")); n != 5 {
		t.Errorf("overflowing write must still report its length, got %d", n)
	}
	if got := string(b.Bytes()); got != "abcd" {
		t.Errorf("kept %q", got)
	}
}

// TestGitTokenNeverReachesTheRemoteURL pins the token to the credential
// helper: the remote URL is what git writes to .git/config, which the compile
// step and a custom Dockerfile's COPY can read. A fetch without a token still
// rebuilds the config, which scrubs a URL an older clone left a token in.
func TestGitTokenNeverReachesTheRemoteURL(t *testing.T) {
	f := newFakeAPI()
	f.images[gitImage] = image.InspectResponse{}
	c := newTestClient(t, f)

	if _, err := c.CloneRepo("https://git.example.com:8443/u/r.git", "", "/apps/r", "sekret", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.FetchRepo("https://git.example.com:8443/u/r.git", "main", "/apps/r", "sekret", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.FetchRepo("https://github.com/u/r.git", "main", "/apps/r", "", "", nil); err != nil {
		t.Fatal(err)
	}
	for i, call := range f.created {
		if strings.Contains(call.Config.Cmd[0], "sekret") {
			t.Errorf("call %d: token in command %q", i, call.Config.Cmd[0])
		}
		for _, kv := range call.Config.Env {
			if strings.Contains(kv, "sekret") && kv != "GIT_TOKEN=sekret" {
				t.Errorf("call %d: token outside GIT_TOKEN: %q", i, kv)
			}
		}
	}
	scoped := "GIT_CONFIG_KEY_2=credential.https://git.example.com:8443.helper"
	if !slices.Contains(f.created[0].Config.Env, scoped) || !slices.Contains(f.created[1].Config.Env, scoped) {
		t.Errorf("helper not scoped to the remote's origin: %v", f.created[0].Config.Env)
	}
	public := f.created[2]
	if !strings.HasPrefix(public.Config.Cmd[0], "{ "+resetConfigScript) {
		t.Errorf("fetch without a token does not rebuild the config: %q", public.Config.Cmd[0])
	}
	if !slices.Contains(public.Config.Env, "GIT_CONFIG_COUNT=2") || slices.ContainsFunc(public.Config.Env, func(kv string) bool {
		return strings.HasPrefix(kv, "GIT_TOKEN=")
	}) {
		t.Errorf("fetch without a token configures a helper: %v", public.Config.Env)
	}
}

func TestMaskingWriter(t *testing.T) {
	var buf bytes.Buffer
	w := &maskingWriter{w: &buf, secret: "tok123"}
	w.Write([]byte("url https://oauth2:tok123@host and tok123 again\n"))
	if strings.Contains(buf.String(), "tok123") {
		t.Errorf("token leaked: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "oauth2:*****@host") {
		t.Errorf("mask missing: %q", buf.String())
	}
}

func TestExecInContainer(t *testing.T) {
	f := newFakeAPI()
	f.inspects["web"] = container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{State: &container.State{Running: true}},
	}
	f.execOutputs["echo hi"] = "hi\n"
	c := newTestClient(t, f)

	out, err := c.ExecInContainer("web", "echo hi")
	if err != nil || out != "hi\n" {
		t.Errorf("out/err = %q/%v", out, err)
	}

	f.execCodes["false"] = 1
	if _, err := c.ExecInContainer("web", "false"); err == nil || !strings.Contains(err.Error(), "Exit Code 1") {
		t.Errorf("err = %v", err)
	}

	if _, err := c.ExecInContainer("gone", "echo"); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Errorf("err = %v", err)
	}
}

func TestParseProcNetTCP(t *testing.T) {
	proc := `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid
   0: 00000000:0BB8 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000
   1: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000
   2: 00000000:01BB 00000000:0000 01 00000000:00000000 00:00000000 00000000  1000
   3: 00000000:F230 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000
   4: 0B00007F:8075 00000000:0000 0A 00000000:00000000 00:00000000 00000000  0
`
	got := parseProcNetTCP(proc)
	// 0BB8=3000 listed; 1F90=8080 loopback skipped; 01BB=443 state 01 skipped;
	// F230=62000 >= 60000 skipped; 8075 on 127.0.0.11 (Docker's embedded
	// DNS) skipped.
	if !reflect.DeepEqual(got, []int{3000}) {
		t.Errorf("ports = %v", got)
	}
}

func TestGetListeningPortsMergesTables(t *testing.T) {
	f := newFakeAPI()
	f.inspects["web"] = container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{State: &container.State{Running: true}},
	}
	f.execOutputs["cat /proc/net/tcp"] = "header\n 0: 00000000:0BB8 00000000:0000 0A x\n"
	f.execOutputs["cat /proc/net/tcp6"] = "header\n 0: 00000000000000000000000000000000:0050 00000000000000000000000000000000:0000 0A x\n 1: 00000000000000000000000000000000:0BB8 00000000000000000000000000000000:0000 0A x\n"
	c := newTestClient(t, f)

	got := c.GetListeningPorts("web")
	if !reflect.DeepEqual(got, []int{3000, 80}) {
		t.Errorf("ports = %v", got)
	}
}

func TestComputeStats(t *testing.T) {
	raw := &container.StatsResponse{}
	raw.CPUStats.CPUUsage.TotalUsage = 200
	raw.PreCPUStats.CPUUsage.TotalUsage = 100
	raw.CPUStats.SystemUsage = 2000
	raw.PreCPUStats.SystemUsage = 1000
	raw.CPUStats.OnlineCPUs = 4
	raw.MemoryStats.Usage = 512
	raw.MemoryStats.Limit = 2048
	raw.Networks = map[string]container.NetworkStats{
		"eth0": {RxBytes: 10, TxBytes: 20},
		"eth1": {RxBytes: 1, TxBytes: 2},
	}
	raw.PidsStats.Current = 7

	s := computeStats(raw, 12345)
	if s.CPUPercent != 40 { // 100/1000 * 4 * 100
		t.Errorf("cpu = %v", s.CPUPercent)
	}
	if s.Memory.Percent != 25 {
		t.Errorf("mem%% = %v", s.Memory.Percent)
	}
	if s.Network.RxBytes != 11 || s.Network.TxBytes != 22 {
		t.Errorf("net = %+v", s.Network)
	}
	if s.Pids != 7 || s.Timestamp != 12345 {
		t.Errorf("pids/ts = %v/%v", s.Pids, s.Timestamp)
	}
}

func TestGetStatsDecodesBody(t *testing.T) {
	f := newFakeAPI()
	body, _ := json.Marshal(map[string]any{
		"cpu_stats":    map[string]any{"cpu_usage": map[string]any{"total_usage": 200}, "system_cpu_usage": 2000, "online_cpus": 1},
		"precpu_stats": map[string]any{"cpu_usage": map[string]any{"total_usage": 100}, "system_cpu_usage": 1000},
		"memory_stats": map[string]any{"usage": 100, "limit": 400},
		"pids_stats":   map[string]any{"current": 3},
	})
	f.statsBody = string(body)
	c := newTestClient(t, f)
	s := c.GetStats("web", 1)
	if s == nil || s.CPUPercent != 10 || s.Memory.Percent != 25 || s.Pids != 3 {
		t.Errorf("stats = %+v", s)
	}
}

// The engine leaves precpu_stats empty on a one-shot read, so the percentage
// must come from ODAC's own previous read and never from the counters alone.
func TestGetStatsCPUFromPreviousRead(t *testing.T) {
	read := func(id string, cpu, system uint64) string {
		body, _ := json.Marshal(map[string]any{
			"id":        id,
			"cpu_stats": map[string]any{"cpu_usage": map[string]any{"total_usage": cpu}, "system_cpu_usage": system, "online_cpus": 4},
		})
		return string(body)
	}
	f := newFakeAPI()
	c := newTestClient(t, f)
	check := func(what string, want float64, reads ...string) {
		t.Helper()
		f.statsQueue = reads
		s := c.GetStats("web", 1)
		if s == nil || s.CPUPercent != want {
			t.Errorf("%s: stats = %+v, want cpu %v", what, s, want)
		}
		if len(f.statsQueue) != 0 {
			t.Errorf("%s: %d reads left over", what, len(f.statsQueue))
		}
	}
	age := func(d time.Duration) {
		s := c.cpuSamples["web"]
		s.at = time.Now().Add(-d)
		c.cpuSamples["web"] = s
	}

	check("first call reads twice", 100, read("a", 5000, 1000000), read("a", 5250, 1001000))
	check("too soon repeats", 100, read("a", 5250, 1001001))
	age(time.Second)
	check("next call reads once", 40, read("a", 5350, 1002000))
	age(time.Second)
	check("idle", 0, read("a", 5350, 1003000))
	age(time.Second)
	check("restarted", 200, read("a", 10, 1004000), read("a", 510, 1005000))
	age(time.Second)
	check("recreated", 20, read("b", 9000, 1006000), read("b", 9050, 1007000))
	age(cpuSampleMax + time.Minute)
	check("stale baseline", 60, read("b", 9900, 2000000), read("b", 10050, 2001000))
}

func TestGetIPPrefersOdacNetwork(t *testing.T) {
	f := newFakeAPI()
	f.inspects["web"] = container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{},
		NetworkSettings: &container.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{
				"bridge":       {IPAddress: "172.17.0.2"},
				"odac-network": {IPAddress: "172.20.0.5"},
			},
		},
	}
	c := newTestClient(t, f)
	if ip, err := c.GetIP("web"); err != nil || ip != "172.20.0.5" {
		t.Errorf("ip = %q err = %v", ip, err)
	}

	f.inspects["other"] = container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{},
		NetworkSettings: &container.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{"bridge": {IPAddress: "172.17.0.9"}},
		},
	}
	if ip, _ := c.GetIP("other"); ip != "172.17.0.9" {
		t.Errorf("fallback ip = %q", ip)
	}
}

func TestGetStatusAndEnvAndExposedPorts(t *testing.T) {
	f := newFakeAPI()
	f.inspects["web"] = container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			State:        &container.State{Running: true, StartedAt: "2026-07-11T00:00:00Z"},
			RestartCount: 3,
			HostConfig:   &container.HostConfig{NetworkMode: "odac-network"},
		},
		Config: &container.Config{Env: []string{"A=1", "B=x=y"}},
		NetworkSettings: &container.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{"odac-network": {}},
		},
	}
	c := newTestClient(t, f)

	st := c.GetStatus("web")
	if !st.Running || st.Restarts != 3 || st.StartTime != "2026-07-11T00:00:00Z" || len(st.Networks) != 1 {
		t.Errorf("status = %+v", st)
	}
	if st := c.GetStatus("missing"); st.Running || st.Restarts != 0 {
		t.Errorf("missing status = %+v", st)
	}

	env := c.GetEnv("web")
	if env["A"] != "1" || env["B"] != "x=y" {
		t.Errorf("env = %v (multi-= value must survive)", env)
	}
}

// exposedConfig builds an image config declaring the given EXPOSE ports.
func exposedConfig(ports ...string) *dockerspec.DockerOCIImageConfig {
	cfg := &dockerspec.DockerOCIImageConfig{}
	cfg.ExposedPorts = map[string]struct{}{}
	for _, p := range ports {
		cfg.ExposedPorts[p] = struct{}{}
	}
	return cfg
}

func TestGetImageExposedPorts(t *testing.T) {
	f := newFakeAPI()
	c := newTestClient(t, f)
	f.images["img"] = image.InspectResponse{
		Config: exposedConfig("9000/tcp", "443/tcp", "3000/tcp", "80/tcp", "53/udp", "bogus/tcp", "0/tcp", "70000/tcp", "1.5/tcp"),
	}
	got := c.GetImageExposedPorts("img")
	if !reflect.DeepEqual(got, []int{80, 3000, 443, 9000}) {
		t.Errorf("exposed = %v", got)
	}
	if got := c.GetImageExposedPorts("none"); len(got) != 0 {
		t.Errorf("missing image should be empty, got %v", got)
	}
}

func TestSetNetworks(t *testing.T) {
	f := newFakeAPI()
	f.networks = []string{"keep", "drop"}
	f.inspects["web"] = container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{},
		NetworkSettings: &container.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{"keep": {}, "drop": {}},
		},
	}
	c := newTestClient(t, f)

	res := c.SetNetworks("web", []string{"keep", "add"})
	if !res.Success {
		t.Fatalf("res = %+v", res)
	}
	if len(f.netDisconnects) != 1 || f.netDisconnects[0][0] != "drop" {
		t.Errorf("disconnects = %v", f.netDisconnects)
	}
	if len(f.netConnects) != 1 || f.netConnects[0][0] != "add" {
		t.Errorf("connects = %v", f.netConnects)
	}
	// "add" network was created on demand.
	found := false
	for _, n := range f.networks {
		if n == "add" {
			found = true
		}
	}
	if !found {
		t.Error("target network not ensured")
	}
}

func TestListProjection(t *testing.T) {
	c := newTestClient(t, newFakeAPI())
	list := c.List()
	if len(list) != 1 || list[0].ID != "abcdef012345" || list[0].Names[0] != "/one" {
		t.Errorf("list = %+v", list)
	}
}

func TestIsRunning(t *testing.T) {
	f := newFakeAPI()
	f.inspects["up"] = container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{State: &container.State{Running: true}},
	}
	c := newTestClient(t, f)
	if !c.IsRunning("up") {
		t.Error("up should be running")
	}
	if c.IsRunning("down") {
		t.Error("missing container should not be running")
	}
}

// recordingBuildLog captures what RunApp streams into an app's build log.
type recordingBuildLog struct {
	bytes.Buffer
	phases []string // "name:started" / "name:ok" / "name:failed"
}

func (r *recordingBuildLog) StartPhase(name string) { r.phases = append(r.phases, name+":started") }

func (r *recordingBuildLog) EndPhase(name string, success bool) {
	result := ":failed"
	if success {
		result = ":ok"
	}
	r.phases = append(r.phases, name+result)
}

// A daemon that cannot provide the GPU must produce an errors.Is-matchable
// failure AND leave its reason in the app's build log — without it the only
// copy lived in the server log and the phase never closed.
func TestRunAppGPURefusalIsClassified(t *testing.T) {
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	f.createErr = errors.New(`Error response from daemon: could not select device driver "nvidia" with capabilities: [[gpu]]`)
	buildLog := &recordingBuildLog{}

	started, err := newTestClient(t, f).RunApp("ai", RunOptions{
		Image: "img",
		GPU:   &gpu.Spec{Vendor: gpu.VendorNvidia, Runtime: gpu.RuntimeNvidia, Count: gpu.CountAll},
	}, buildLog, nil)

	if started {
		t.Error("a refused GPU must not report started")
	}
	if !errors.Is(err, ErrGPUUnavailable) {
		t.Fatalf("err = %v, want ErrGPUUnavailable", err)
	}
	if !strings.Contains(err.Error(), "could not select device driver") {
		t.Errorf("the daemon's own words must survive: %v", err)
	}
	if !strings.Contains(buildLog.String(), "could not select device driver") {
		t.Errorf("build log = %q", buildLog.String())
	}
	if got := buildLog.phases; len(got) == 0 || got[len(got)-1] != "start_new_container:failed" {
		t.Errorf("phases = %v, want the start phase closed as failed", got)
	}
}

// Ordinary failures of a GPU app must NOT be blamed on the GPU.
func TestRunAppNonGPUFailureNotClassified(t *testing.T) {
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	f.createErr = errors.New("Error response from daemon: Conflict. The container name is already in use")

	_, err := newTestClient(t, f).RunApp("ai", RunOptions{
		Image: "img",
		GPU:   &gpu.Spec{Vendor: gpu.VendorNvidia, Runtime: gpu.RuntimeNvidia, Count: gpu.CountAll},
	}, nil, nil)

	if err == nil || errors.Is(err, ErrGPUUnavailable) {
		t.Fatalf("err = %v, want the original unclassified error", err)
	}
}

// A CPU app never gets a GPU verdict, whatever the daemon says.
func TestRunAppRefusalWithoutGPURequest(t *testing.T) {
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	f.createErr = errors.New("could not select device driver")

	_, err := newTestClient(t, f).RunApp("cpu", RunOptions{Image: "img"}, nil, nil)
	if errors.Is(err, ErrGPUUnavailable) {
		t.Fatalf("CPU app classified as a GPU refusal: %v", err)
	}
}

// A UDP entry becomes a udp port key on both the exposed set and the
// bindings, and TCP entries keep the shape they always had. The two may
// share a number: they are different bindings to the kernel.
func TestRunAppUDPPorts(t *testing.T) {
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	c := newTestClient(t, f)

	_, err := c.RunApp("wg", RunOptions{
		Image: "img",
		Ports: []map[string]any{
			{"host": 51820.0, "container": 51820.0, "proto": "udp", "public": true},
			{"host": 51820.0, "container": 51820.0},
			{"host": 8080.0, "container": 80.0, "proto": "tcp"},
		},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	call := f.created[0]
	want := nat.PortMap{
		"51820/udp": {{HostIP: "", HostPort: "51820"}},
		"51820/tcp": {{HostIP: "127.0.0.1", HostPort: "51820"}},
		"80/tcp":    {{HostIP: "127.0.0.1", HostPort: "8080"}},
	}
	if !reflect.DeepEqual(call.HostConfig.PortBindings, want) {
		t.Errorf("port bindings = %#v", call.HostConfig.PortBindings)
	}
	for _, key := range []string{"51820/udp", "51820/tcp", "80/tcp"} {
		if _, ok := call.Config.ExposedPorts[nat.Port(key)]; !ok {
			t.Errorf("exposed ports missing %s: %#v", key, call.Config.ExposedPorts)
		}
	}
}

// Capabilities and sysctls reach HostConfig verbatim, and an app that asked
// for neither must produce the container config it always produced.
// /dev/shm sizing reaches the host config, and an app that asked for none
// keeps the engine default (0 means "unset" on the wire).
func TestRunAppShmSize(t *testing.T) {
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	c := newTestClient(t, f)

	if _, err := c.RunApp("frigate", RunOptions{Image: "img", Resources: &resources.Spec{ShmSize: 512 << 20}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.created[0].HostConfig.ShmSize; got != 512<<20 {
		t.Errorf("shm size = %d, want %d", got, int64(512)<<20)
	}

	if _, err := c.RunApp("plain", RunOptions{Image: "img"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.created[1].HostConfig.ShmSize; got != 0 {
		t.Errorf("an app requesting none must send 0, got %d", got)
	}
}

func TestRunAppKernelSpec(t *testing.T) {
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	c := newTestClient(t, f)

	spec := &kernel.Spec{
		Caps:    []string{kernel.CapNetAdmin},
		Sysctls: map[string]string{"net.ipv4.ip_forward": "1", "kernel.shmmax": "1024"},
	}
	if _, err := c.RunApp("wg", RunOptions{Image: "img", Kernel: spec}, nil, nil); err != nil {
		t.Fatal(err)
	}
	hc := f.created[0].HostConfig
	if !reflect.DeepEqual([]string(hc.CapAdd), []string{kernel.CapNetAdmin}) {
		t.Errorf("cap add = %#v", hc.CapAdd)
	}
	if !reflect.DeepEqual(hc.Sysctls, map[string]string{"net.ipv4.ip_forward": "1", "kernel.shmmax": "1024"}) {
		t.Errorf("sysctls = %#v", hc.Sysctls)
	}

	if _, err := c.RunApp("plain", RunOptions{Image: "img"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	hc = f.created[1].HostConfig
	if hc.CapAdd != nil || hc.Sysctls != nil {
		t.Errorf("an app requesting neither must send neither: caps %#v sysctls %#v", hc.CapAdd, hc.Sysctls)
	}
}

// Host networking shares the host's network namespace, so the daemon refuses
// a create carrying net.* sysctls. They are dropped (the engine would
// otherwise refuse every recreate), while the namespaced IPC ones and the
// capabilities stay.
func TestRunAppHostNetworkDropsNetSysctls(t *testing.T) {
	f := newFakeAPI()
	f.images["img"] = image.InspectResponse{}
	c := newTestClient(t, f)

	spec := &kernel.Spec{
		Caps:    []string{kernel.CapNetAdmin},
		Sysctls: map[string]string{"net.ipv4.ip_forward": "1", "kernel.shmmax": "1024"},
	}
	if _, err := c.RunApp("wg", RunOptions{Image: "img", NetworkMode: "host", Kernel: spec}, nil, nil); err != nil {
		t.Fatal(err)
	}
	hc := f.created[0].HostConfig
	if !reflect.DeepEqual(hc.Sysctls, map[string]string{"kernel.shmmax": "1024"}) {
		t.Errorf("sysctls = %#v, want the net ones dropped", hc.Sysctls)
	}
	if !reflect.DeepEqual([]string(hc.CapAdd), []string{kernel.CapNetAdmin}) {
		t.Errorf("cap add = %#v, capabilities are unaffected by the namespace", hc.CapAdd)
	}
	// The caller's spec must survive: it is the persisted record.
	if len(spec.Sysctls) != 2 {
		t.Errorf("RunApp mutated the caller's spec: %#v", spec.Sysctls)
	}
}

// An optional request that resolved to a runtime is passed through exactly
// like a required one. Optional decides whether the app gets a GPU at all,
// never how the container is built once it does: an app that accelerated
// "when possible" must get the same /dev/dri and the same render groups as
// one that demanded the card.
func TestRunAppGPUOptionalPassthroughIsIdentical(t *testing.T) {
	hostConfigFor := func(t *testing.T, spec *gpu.Spec) *container.HostConfig {
		t.Helper()
		fakeRenderGroups(t, "44", "993")
		f := newFakeAPI()
		f.images["img"] = image.InspectResponse{}
		if _, err := newTestClient(t, f).RunApp("cam", RunOptions{Image: "img", GPU: spec}, nil, nil); err != nil {
			t.Fatal(err)
		}
		return f.created[0].HostConfig
	}

	required := hostConfigFor(t, &gpu.Spec{Vendor: gpu.VendorIntel, Runtime: gpu.RuntimeIntel, Count: gpu.CountAll})
	optional := hostConfigFor(t, &gpu.Spec{Vendor: gpu.VendorIntel, Runtime: gpu.RuntimeIntel, Count: gpu.CountAll, Optional: true})

	if !reflect.DeepEqual(required.Resources.Devices, optional.Resources.Devices) {
		t.Errorf("devices differ: required=%+v optional=%+v", required.Resources.Devices, optional.Resources.Devices)
	}
	if !reflect.DeepEqual(required.GroupAdd, optional.GroupAdd) {
		t.Errorf("GroupAdd differs: required=%v optional=%v", required.GroupAdd, optional.GroupAdd)
	}
	if len(optional.Resources.Devices) == 0 || len(optional.GroupAdd) == 0 {
		t.Fatalf("an optional Intel request reached the engine without DRI access: %+v", optional)
	}
}

// GetStatus answers what a container actually holds, which after an optional
// reservation is no longer derivable from the app's config.
func TestGetStatusGPUAttachment(t *testing.T) {
	dev := func(paths ...string) []container.DeviceMapping {
		out := make([]container.DeviceMapping, 0, len(paths))
		for _, p := range paths {
			out = append(out, container.DeviceMapping{PathOnHost: p, PathInContainer: p, CgroupPermissions: "rwm"})
		}
		return out
	}

	for _, tc := range []struct {
		name      string
		hostCfg   *container.HostConfig
		want      *GPUAttachment
		wantNodes []string
	}{{
		name:    "no host config",
		hostCfg: nil,
	}, {
		name:    "CPU app",
		hostCfg: &container.HostConfig{},
	}, {
		name: "app device that is not a GPU node",
		hostCfg: &container.HostConfig{
			Resources: container.Resources{Devices: dev("/dev/ttyACM0")},
		},
	}, {
		name: "intel",
		hostCfg: &container.HostConfig{
			Resources: container.Resources{Devices: dev("/dev/ttyACM0", "/dev/dri")},
		},
		want:      &GPUAttachment{Vendor: gpu.VendorIntel},
		wantNodes: []string{"/dev/dri"},
	}, {
		name: "rocm is told apart by the compute interface",
		hostCfg: &container.HostConfig{
			Resources: container.Resources{Devices: dev("/dev/kfd", "/dev/dri")},
		},
		want:      &GPUAttachment{Vendor: gpu.VendorAMD},
		wantNodes: []string{"/dev/kfd", "/dev/dri"},
	}, {
		name: "nvidia by driver name",
		hostCfg: &container.HostConfig{
			Resources: container.Resources{DeviceRequests: []container.DeviceRequest{
				{Driver: "nvidia", Count: gpu.CountAll, Capabilities: [][]string{{"gpu"}}},
			}},
		},
		want: &GPUAttachment{Vendor: gpu.VendorNvidia, Count: gpu.CountAll},
	}, {
		// `docker run --gpus 2` names no driver at all.
		name: "nvidia by capability alone",
		hostCfg: &container.HostConfig{
			Resources: container.Resources{DeviceRequests: []container.DeviceRequest{
				{Count: 2, Capabilities: [][]string{{"gpu"}}},
			}},
		},
		want: &GPUAttachment{Vendor: gpu.VendorNvidia, Count: 2},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAPI()
			f.inspects["ai"] = container.InspectResponse{
				ContainerJSONBase: &container.ContainerJSONBase{
					State:      &container.State{Running: true},
					HostConfig: tc.hostCfg,
				},
			}
			got := newTestClient(t, f).GetStatus("ai").GPU

			if tc.want == nil {
				if got != nil {
					t.Fatalf("reported %+v, want no attachment", got)
				}
				return
			}
			if got == nil {
				t.Fatal("attachment lost")
			}
			if got.Vendor != tc.want.Vendor || got.Count != tc.want.Count {
				t.Errorf("attachment = %+v, want %+v", got, tc.want)
			}
			if !reflect.DeepEqual(got.Nodes, tc.wantNodes) {
				t.Errorf("nodes = %v, want %v", got.Nodes, tc.wantNodes)
			}
		})
	}
}

// The node set the reader recognises must stay tied to the one the writer
// passes, or an added runtime would attach devices nothing reports back.
func TestGPUNodePathsCoverEveryRuntime(t *testing.T) {
	for runtime, nodes := range renderDeviceNodes {
		for _, node := range nodes {
			if !gpuNodePaths[node] {
				t.Errorf("%s passes %s but gpuAttachment does not recognise it", runtime, node)
			}
		}
	}
}

func TestGetBackendReadsSocketDirFromTheMount(t *testing.T) {
	f := newFakeAPI()
	nets := &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{"odac-network": {IPAddress: "172.20.0.5"}}}
	mount := func(src, dst string) container.MountPoint { return container.MountPoint{Source: src, Destination: dst} }
	f.inspects["web"] = container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{}, NetworkSettings: nets,
		Mounts: []container.MountPoint{
			mount("/var/odac/.odac/run", "/odac"),
			mount("/var/odac/.odac/sockets/web-green-ab12", rundir.BackendMount),
		},
	}
	f.inspects["elsewhere"] = container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{}, NetworkSettings: nets,
		Mounts: []container.MountPoint{mount("/var/odac/.odac/apps/x/sockets/other", rundir.BackendMount)},
	}
	c := newTestClient(t, f)
	c.hostRoot = "/var/odac"
	root := "/app/.odac/sockets"

	ip, dir, err := c.GetBackend("web", root)
	if err != nil || ip != "172.20.0.5" || dir != root+"/web-green-ab12" {
		t.Fatalf("GetBackend = %q, %q, %v", ip, dir, err)
	}
	if _, dir, _ := c.GetBackend("web", ""); dir != "" {
		t.Errorf("no root still returned %q", dir)
	}
	if _, dir, _ := c.GetBackend("elsewhere", root); dir != "" {
		t.Errorf("a mount outside the root was taken: %q", dir)
	}

	f.list = []container.Summary{
		{Names: []string{"/web"}, Mounts: f.inspects["web"].Mounts},
		{Names: []string{"/elsewhere"}, Mounts: f.inspects["elsewhere"].Mounts},
	}
	used, err := c.ProxySocketDirs()
	if err != nil || len(used) != 2 || !used["web-green-ab12"] || !used["other"] {
		t.Fatalf("ProxySocketDirs = %v, %v", used, err)
	}
}

func TestStreamLogsStartsWhereTheLogLeftOff(t *testing.T) {
	f := newFakeAPI()
	f.logOutputs["web"] = "line\n"
	c := New(f, Options{})
	var out, errOut bytes.Buffer
	stop, _ := c.StreamLogs("web", time.Time{}, &out, &errOut)
	stop()
	stop, _ = c.StreamLogs("web", time.Unix(1700000000, 5), &out, &errOut)
	stop()
	// stop() waits for the copy, so both streams have landed and neither
	// writes into the buffers after it.
	if got := out.String(); got != "line\nline\n" {
		t.Errorf("out = %q", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.logOpts) != 2 || f.logOpts[0].Since != "" || f.logOpts[1].Since != "1700000000.000000005" {
		t.Fatalf("logs asked with %+v", f.logOpts)
	}
}

// TestCheckoutHead pins the HEAD probe to the git sandbox, with no step and
// no pull.
func TestCheckoutHead(t *testing.T) {
	sha := strings.Repeat("cd", 20)
	f := newFakeAPI()
	c := newTestClient(t, f)
	if _, err := c.CheckoutHead("/apps/r"); err == nil {
		t.Fatal("probed without the sandbox image")
	}
	if len(f.created) != 0 || f.pulled != nil {
		t.Fatalf("created %d, pulled %v", len(f.created), f.pulled)
	}

	f.images[gitImage] = image.InspectResponse{}
	f.logOutputs["ctr1"] = sha + "\n"
	head, err := c.CheckoutHead("/apps/r")
	if err != nil || head != sha {
		t.Fatalf("head = %q, err = %v", head, err)
	}
	call := f.created[0]
	if want := "{ true; } 1>&2 && { git rev-parse --verify -q HEAD || true; }"; call.Config.Cmd[0] != want {
		t.Errorf("cmd = %q", call.Config.Cmd[0])
	}
	assertSandboxed(t, f, call.HostConfig)
	for _, want := range []string{"GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0=/dev/null", "GIT_CONFIG_KEY_1=core.fsmonitor", "GIT_CONFIG_VALUE_1=false"} {
		if !slices.Contains(call.Config.Env, want) {
			t.Errorf("env %v lacks %s: the probe runs without the git hardening", call.Config.Env, want)
		}
	}
	for _, e := range call.Config.Env {
		if strings.HasPrefix(e, "GIT_TOKEN=") || strings.Contains(e, "credential.") {
			t.Errorf("the probe offers a credential: %s", e)
		}
	}
	if len(f.removed) != 1 {
		t.Errorf("sandbox not removed: %v", f.removed)
	}
}

// app.list reports a container's last exit only while it is down or waiting
// out a restart backoff: the engine resets ExitCode and OOMKilled on every
// start, so a running container's 0/false say nothing about its last exit.
func TestGetStatusLastExit(t *testing.T) {
	const finished = "2026-07-11T00:00:05.123456789Z"
	cases := []struct {
		name     string
		state    container.State
		wantCode *int
		wantOOM  *bool
	}{
		{"running", container.State{Running: true, FinishedAt: finished}, nil, nil},
		{"never started", container.State{Status: "created", FinishedAt: "0001-01-01T00:00:00Z"}, nil, nil},
		{"unparsable finish", container.State{FinishedAt: ""}, nil, nil},
		{"crashed", container.State{ExitCode: 137, OOMKilled: true, FinishedAt: finished}, ptr(137), ptr(true)},
		{"clean exit", container.State{ExitCode: 0, FinishedAt: finished}, ptr(0), ptr(false)},
		{"restart backoff", container.State{Running: true, Restarting: true, ExitCode: 1, FinishedAt: finished}, ptr(1), ptr(false)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAPI()
			state := tc.state
			f.inspects["web"] = container.InspectResponse{
				ContainerJSONBase: &container.ContainerJSONBase{State: &state, RestartCount: 4},
			}
			st := newTestClient(t, f).GetStatus("web")
			if !st.Exists || st.Restarts != 4 {
				t.Fatalf("exists/restarts = %v/%d", st.Exists, st.Restarts)
			}
			if !reflect.DeepEqual(st.ExitCode, tc.wantCode) || !reflect.DeepEqual(st.OOMKilled, tc.wantOOM) {
				t.Errorf("exit = %v/%v, want %v/%v", deref(st.ExitCode), deref(st.OOMKilled), deref(tc.wantCode), deref(tc.wantOOM))
			}
		})
	}

	if st := newTestClient(t, newFakeAPI()).GetStatus("missing"); st.Exists || st.ExitCode != nil || st.OOMKilled != nil {
		t.Errorf("missing container status = %+v", st)
	}
}

func ptr[T any](v T) *T { return &v }

func deref[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// Container disk I/O is the sum of the read and write ops across devices,
// in either cgroup version's spelling, and absent when the engine sent none.
func TestComputeStatsDisk(t *testing.T) {
	raw := &container.StatsResponse{}
	if s := computeStats(raw, 1); s.Disk != nil {
		t.Errorf("no blkio entries: disk = %+v, want absent", s.Disk)
	}
	raw.BlkioStats.IoServiceBytesRecursive = []container.BlkioStatEntry{{Op: "Total", Value: 99}}
	if s := computeStats(raw, 1); s.Disk != nil {
		t.Errorf("no read/write op: disk = %+v, want absent", s.Disk)
	}

	raw.BlkioStats.IoServiceBytesRecursive = []container.BlkioStatEntry{
		{Major: 8, Minor: 0, Op: "Read", Value: 100},
		{Major: 8, Minor: 0, Op: "Write", Value: 40},
		{Major: 8, Minor: 0, Op: "Sync", Value: 140},
		{Major: 8, Minor: 0, Op: "Total", Value: 140},
		{Major: 259, Minor: 0, Op: "read", Value: 5},
		{Major: 259, Minor: 0, Op: "write", Value: 7},
	}
	s := computeStats(raw, 1)
	if s.Disk == nil || s.Disk.Read != 105 || s.Disk.Write != 47 {
		t.Fatalf("disk = %+v, want read 105 write 47", s.Disk)
	}
	out, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if want := `"cpu_percent":0,"disk":{"read":105,"write":47},"memory"`; !strings.Contains(string(out), want) {
		t.Errorf("json = %s, want it to contain %s", out, want)
	}

	raw.BlkioStats.IoServiceBytesRecursive = []container.BlkioStatEntry{{Op: "read", Value: 0}, {Op: "write", Value: 0}}
	if s := computeStats(raw, 1); s.Disk == nil || s.Disk.Read != 0 || s.Disk.Write != 0 {
		t.Errorf("real zero counters must be reported: %+v", s.Disk)
	}
}
