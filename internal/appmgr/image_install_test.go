package appmgr

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"odac/internal/api"
	"odac/internal/docker"
)

type installCall struct {
	ref           string
	fresh, shared bool
}

func imagePayload(image, name string) map[string]any {
	return map[string]any{"type": "image", "image": image, "name": name}
}

func resultReason(r *api.Result) string {
	data, _ := r.Data.(map[string]any)
	reason, _ := data["reason"].(string)
	return reason
}

func TestCreateFromImage(t *testing.T) {
	fx := newFixture(t, []any{})
	fx.dock.installed = docker.InstalledImage{Volumes: []string{"/data", "/var/lib/app.d"}, RefusedVolumes: 1}
	fx.dock.exposed["ghcr.io/org/app:v1"] = []int{8080, 9000}

	cfg := imagePayload("https://ghcr.io/Org/App:v1", "")
	cfg["env"] = map[string]any{"KEY": "v"}
	// Only image, name and env are read.
	cfg["volumes"] = []any{map[string]any{"host": "/", "container": "/host"}}
	cfg["ports"] = []any{map[string]any{"host": float64(22), "container": float64(22), "public": true}}
	r := fx.m.Create(api.Operator, cfg)
	if !r.Status {
		t.Fatalf("create failed: %v", r.Message)
	}
	fx.waitIdle(t)

	app := fx.findApp("app")
	if app["type"] != "container" || app["origin"] != "image" || app["image"] != "ghcr.io/org/app:v1" {
		t.Fatalf("record = %v", app)
	}
	// EXPOSE is a hint for PORT, never a mapping.
	if ports, _ := app["ports"].([]any); len(ports) != 0 {
		t.Fatalf("ports = %v", ports)
	}
	opts := fx.dock.runCallAt(0).options
	if opts.Env["PORT"] != "8080" || opts.Env["KEY"] != "v" || len(opts.Ports) != 0 {
		t.Fatalf("env = %v, ports = %v", opts.Env, opts.Ports)
	}
	if len(opts.Volumes) < 2 || opts.Volumes[0].Container != "/data" || opts.Volumes[1].Container != "/var/lib/app.d" {
		t.Fatalf("volumes = %v", opts.Volumes)
	}
	appDir := filepath.Join(fx.m.appsPath(), "app")
	for _, v := range opts.Volumes[:2] {
		if filepath.Dir(v.Host) != appDir || !strings.HasPrefix(filepath.Base(v.Host), "data-") {
			t.Errorf("host directory %s", v.Host)
		}
		// app.d looks like a file name, but a VOLUME is a directory.
		if fi, err := os.Stat(v.Host); err != nil || !fi.IsDir() {
			t.Errorf("%s is not a directory: %v", v.Host, err)
		}
	}
	if len(fx.dock.seeded) != 1 {
		t.Fatalf("seeded %d times", len(fx.dock.seeded))
	}

	// A restart checks the image again but installs nothing.
	fx.m.Restart(app["id"])
	fx.waitIdle(t)
	want := []installCall{{"ghcr.io/org/app:v1", true, false}, {"ghcr.io/org/app:v1", false, false}}
	if !reflect.DeepEqual(fx.dock.installs, want) || len(fx.dock.seeded) != 1 {
		t.Fatalf("installs = %v, seeded = %d", fx.dock.installs, len(fx.dock.seeded))
	}
}

func TestCreateFromImageRefusals(t *testing.T) {
	fx := newFixture(t, []any{})
	for _, image := range []string{"", "localhost:5000/x", "odac-app-shop", "nginx@sha256:" + strings.Repeat("a", 64), "$(id)"} {
		if r := fx.m.Create(api.Operator, imagePayload(image, "web")); r.Status || resultReason(r) != docker.ImageInvalid {
			t.Errorf("%q: %+v", image, r)
		}
	}
	if len(fx.dock.installs) != 0 || fx.appCount() != 0 {
		t.Fatalf("a refused name reached the engine: %v", fx.dock.installs)
	}
}

func TestCreateFromImageFailureLeavesNothing(t *testing.T) {
	for want, setup := range map[string]func(*fakeDocker){
		docker.ImageNotFound: func(d *fakeDocker) {
			d.installErr = &docker.ImageError{Reason: docker.ImageNotFound, Err: errors.New("secret registry text")}
		},
		reasonStart: func(d *fakeDocker) { d.runErr = func(string) error { return errors.New("secret engine text") } },
	} {
		fx := newFixture(t, []any{})
		fx.dock.installed = docker.InstalledImage{Volumes: []string{"/data"}}
		setup(fx.dock)
		r := fx.m.Create(api.Operator, imagePayload("nginx", "web"))
		if r.Status || resultReason(r) != want || strings.Contains(jsString(r.Message), "secret") {
			t.Fatalf("%s: %+v", want, r)
		}
		if fx.appCount() != 0 {
			t.Fatalf("%s: the record stayed", want)
		}
		if _, err := os.Stat(filepath.Join(fx.m.appsPath(), "web")); !os.IsNotExist(err) {
			t.Fatalf("%s: the directory stayed: %v", want, err)
		}
	}
}

func TestCreateFromImageKeepsAnEarlierDirectory(t *testing.T) {
	fx := newFixture(t, []any{})
	kept := filepath.Join(fx.m.appsPath(), "web", "data")
	if err := os.MkdirAll(kept, 0o755); err != nil {
		t.Fatal(err)
	}
	if r := fx.m.Create(api.Caller{}, imagePayload("nginx", "web")); r.Status {
		t.Fatal("an app took over an earlier app's directory")
	}
	fx.dock.installErr = errors.New("down")
	if r := fx.m.Create(api.Operator, imagePayload("nginx", "web")); r.Status {
		t.Fatal("create succeeded")
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("earlier data is gone: %v", err)
	}
}

func TestCreateFromImageRefusesLinksFromAnApp(t *testing.T) {
	fx := newFixture(t, []any{})
	cfg := imagePayload("nginx", "web")
	cfg["env"] = map[string]any{"manual": map[string]any{}, "linked": []any{"db"}}
	if r := fx.m.Create(api.Caller{}, cfg); r.Status || len(fx.dock.installs) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestCreateFromImageSeedFailureMountsNothing(t *testing.T) {
	fx := newFixture(t, []any{})
	fx.dock.installed = docker.InstalledImage{Volumes: []string{"/data"}}
	fx.dock.seedErr = errors.New("no")
	if r := fx.m.Create(api.Operator, imagePayload("nginx", "web")); !r.Status {
		t.Fatalf("%v", r.Message)
	}
	fx.waitIdle(t)
	for _, v := range fx.dock.runCallAt(0).options.Volumes {
		if v.Container == "/data" {
			t.Fatal("an unseeded directory hides the image's files")
		}
	}
	if vols, ok := fx.findApp("web")["volumes"].([]any); !ok || len(vols) != 0 {
		t.Fatalf("volumes = %v", vols)
	}
}

func TestCreateFromImageDeletedMeanwhile(t *testing.T) {
	fx := newFixture(t, []any{})
	fx.dock.installHook = func() { fx.m.Delete(api.Operator, "web", true) }
	r := fx.m.Create(api.Operator, imagePayload("nginx", "web"))
	if r.Status || fx.appCount() != 0 || fx.dock.runCallCount() != 0 {
		t.Fatalf("%+v, apps %d, runs %d", r, fx.appCount(), fx.dock.runCallCount())
	}
}

// A crash leaves a record without volumes: the pulse resumes the install,
// and a refusal turns the app off instead of downloading it every second.
func TestInterruptedImageInstallResumes(t *testing.T) {
	record := func() []any {
		return []any{map[string]any{
			"id": float64(1), "name": "web", "type": "container", "origin": "image",
			"image": "nginx:latest", "ports": []any{}, "env": map[string]any{}, "active": true,
		}}
	}
	fx := newFixture(t, record())
	fx.dock.installed = docker.InstalledImage{Volumes: []string{"/data"}}
	fx.m.Check()
	fx.waitIdle(t)
	if len(fx.dock.installs) != 1 || !fx.dock.installs[0].fresh || len(fx.dock.seeded) != 1 {
		t.Fatalf("installs = %v, seeded = %v", fx.dock.installs, fx.dock.seeded)
	}

	fx = newFixture(t, record())
	fx.dock.installErr = &docker.ImageError{Reason: docker.ImageRateLimited}
	for range 3 {
		fx.m.Check()
		fx.waitIdle(t)
	}
	if len(fx.dock.installs) != 1 || fx.findApp("web")["active"] != false {
		t.Fatalf("installs = %v, app = %v", fx.dock.installs, fx.findApp("web"))
	}
	if fx.proxy.syncs == 0 {
		t.Error("the proxy still takes the stopped app for running")
	}
}

// The pulse runs every second, and each try can be a full download.
func TestInstalledAppBacksOffWhenItsImageIsGone(t *testing.T) {
	fx := newFixture(t, []any{map[string]any{
		"id": float64(1), "name": "web", "type": "container", "origin": "image", "volumes": []any{},
		"image": "nginx:latest", "ports": []any{}, "env": map[string]any{}, "active": true,
	}})
	pulse := func() {
		for range 3 {
			fx.m.Check()
			fx.waitIdle(t)
		}
	}
	fx.dock.installErr = &docker.ImageError{Reason: docker.ImageRateLimited}
	pulse()
	if len(fx.dock.installs) != 1 || fx.findApp("web")["active"] != true {
		t.Fatalf("installs = %v, app = %v", fx.dock.installs, fx.findApp("web"))
	}
	elapse := func() {
		fx.m.mu.Lock()
		retry := fx.m.imageRetries[1]
		retry.at = time.Now()
		fx.m.imageRetries[1] = retry
		fx.m.mu.Unlock()
	}
	elapse()
	pulse()
	if retry := fx.m.imageRetries[1]; len(fx.dock.installs) != 2 || time.Until(retry.at) < 30*time.Second {
		t.Fatalf("installs = %v, retry = %+v", fx.dock.installs, retry)
	}
	elapse()
	fx.dock.installErr = nil
	pulse()
	if len(fx.dock.installs) != 3 || len(fx.m.imageRetries) != 0 || fx.dock.runCallCount() != 1 {
		t.Fatalf("installs = %v, retries = %v", fx.dock.installs, fx.m.imageRetries)
	}
}

func TestImageInstallSeesOtherUsersOfTheTag(t *testing.T) {
	fx := newFixture(t, []any{map[string]any{
		"id": float64(1), "name": "db", "type": "container", "image": "docker.io/library/nginx", "ports": []any{}, "active": false,
	}})
	fx.m.Create(api.Operator, imagePayload("nginx", "web"))
	fx.waitIdle(t)
	if len(fx.dock.installs) != 1 || !fx.dock.installs[0].shared {
		t.Fatalf("installs = %v", fx.dock.installs)
	}
}

func TestHTTPProbeStaysOnItsPort(t *testing.T) {
	reached := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	huge := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if huge {
			w.Header().Set("X-Big", strings.Repeat("a", 1<<20))
			return
		}
		http.Redirect(w, r, other.URL, http.StatusFound)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())

	if !realHTTPProbe(u.Hostname(), port, 5*time.Second, http.MethodGet) || reached {
		t.Fatalf("a redirect must count as an answer and stay unfollowed (reached = %v)", reached)
	}
	huge = true
	if realHTTPProbe(u.Hostname(), port, 5*time.Second, http.MethodGet) {
		t.Fatal("an oversized header was accepted")
	}
}

func TestProbeCandidates(t *testing.T) {
	var list []int
	for p := 1; p <= 9000; p++ {
		list = append(list, p)
	}
	got := probeCandidates(list)
	if len(got) != maxProbePorts || got[0] != 80 || got[5] != 8080 {
		t.Fatalf("candidates = %v", got)
	}
	if got := probeCandidates([]int{9, 80}); !reflect.DeepEqual(got, []int{9, 80}) {
		t.Fatalf("a short list changed: %v", got)
	}
}

func TestImageInstallKeepsVolumesSetMeanwhile(t *testing.T) {
	fx := newFixture(t, []any{})
	fx.dock.installed = docker.InstalledImage{Volumes: []string{"/data", "/logs"}}
	fx.dock.installHook = func() {
		fx.m.set("web", map[string]any{"volumes": []any{map[string]any{"host": "/mnt/own", "container": "/data"}}})
	}
	if r := fx.m.Create(api.Operator, imagePayload("nginx", "web")); !r.Status {
		t.Fatalf("%v", r.Message)
	}
	fx.waitIdle(t)
	vols := toMounts(fx.findApp("web")["volumes"])
	if len(vols) != 2 || vols[0].Host != "/mnt/own" || vols[1].Container != "/logs" {
		t.Fatalf("volumes = %v", vols)
	}
}
