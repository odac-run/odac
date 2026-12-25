package docker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/image"
)

func wantRemovedWithVolumes(t *testing.T, f *fakeAPI) {
	t.Helper()
	if len(f.created) == 0 {
		t.Fatal("no container was created")
	}
	for _, call := range f.created {
		if !slices.Contains(f.removedWithVolumes, call.ID) {
			t.Errorf("container %s left its anonymous volumes behind (removed %v, with volumes %v)", call.ID, f.removed, f.removedWithVolumes)
		}
	}
}

// A backup container's image may declare volumes (ODAC's and most database
// images do), and the engine creates an anonymous one for each run.
func TestBackupContainersTakeTheirAnonymousVolumes(t *testing.T) {
	dump := DumpSpec{Image: "p", App: "db", Cmd: []string{"x"}, Limits: helperLimits()}

	t.Run("helper", func(t *testing.T) {
		f := newFakeAPI()
		h, err := New(f, Options{}).StartHelper(context.Background(), validHelper())
		if err != nil {
			t.Fatal(err)
		}
		h.Remove()
		wantRemovedWithVolumes(t, f)
	})
	t.Run("dump", func(t *testing.T) {
		f := newFakeAPI()
		d, err := New(f, Options{}).StartDump(context.Background(), dump)
		if err != nil {
			t.Fatal(err)
		}
		d.Close()
		wantRemovedWithVolumes(t, f)
	})
	t.Run("failed start", func(t *testing.T) {
		f := newFakeAPI()
		f.startErrs = []error{errors.New("no")}
		if _, err := New(f, Options{}).StartDump(context.Background(), dump); err == nil {
			t.Fatal("started")
		}
		wantRemovedWithVolumes(t, f)
	})
	t.Run("left by another server", func(t *testing.T) {
		f := newFakeAPI()
		New(f, Options{}).RemoveBackupContainer(BackupContainer{ID: "old"})
		if !slices.Contains(f.removedWithVolumes, "old") {
			t.Errorf("removed with volumes: %v", f.removedWithVolumes)
		}
	})
}

// Only an app container that never ran loses its anonymous volumes: once
// it ran they may hold the app's data.
func TestAppContainerVolumesGoOnlyBeforeItRan(t *testing.T) {
	run := func(t *testing.T, prepare func(*fakeAPI), opts RunOptions, cancelAt int) *fakeAPI {
		f := newFakeAPI()
		f.images["img"] = image.InspectResponse{}
		prepare(f)
		opts.Image = "img"
		checks := 0
		started, _ := newTestClient(t, f).RunApp("app", opts, nil, func() bool {
			checks++
			return cancelAt > 0 && checks >= cancelAt
		})
		if started {
			t.Fatal("started")
		}
		return f
	}
	t.Run("start fails", func(t *testing.T) {
		wantRemovedWithVolumes(t, run(t, func(f *fakeAPI) { f.startErrs = []error{errors.New("no")} }, RunOptions{}, 0))
	})
	t.Run("cancelled", func(t *testing.T) {
		wantRemovedWithVolumes(t, run(t, func(*fakeAPI) {}, RunOptions{}, 3))
	})
	t.Run("network refused", func(t *testing.T) {
		wantRemovedWithVolumes(t, run(t, func(f *fakeAPI) { f.netConnectErr = errors.New("no") }, RunOptions{Networks: []string{"n1", "n2"}}, 0))
	})
	t.Run("an app that ran", func(t *testing.T) {
		f := newFakeAPI()
		newTestClient(t, f).Remove("app")
		if len(f.removed) != 1 || len(f.removedWithVolumes) != 0 {
			t.Errorf("removed %v, with volumes %v", f.removed, f.removedWithVolumes)
		}
	})
}

// The engine's side of the rule, against a real daemon.
func TestBackupVolumesDocker(t *testing.T) {
	if os.Getenv("ODAC_DOCKER_TESTS") != "1" {
		t.Skip("set ODAC_DOCKER_TESTS=1 to run against a Docker daemon")
	}
	c, err := Connect(Options{})
	if err != nil || !c.Available() {
		t.Fatalf("Docker: %v", err)
	}
	stamp := time.Now().UnixNano()
	tag := fmt.Sprintf("odac-volume-test:%d", stamp)
	build := exec.Command("docker", "build", "-q", "-t", tag, "-")
	build.Stdin = strings.NewReader("FROM alpine:3.22\nRUN mkdir -p /app/.odac\nVOLUME [\"/app/.odac\", \"/data\"]\n")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("docker build: %v\n%s", err, out)
	}
	t.Cleanup(func() { exec.Command("docker", "rmi", "-f", tag).Run() })
	app := fmt.Sprintf("odac-volume-test-%d", stamp)
	if out, err := exec.Command("docker", "run", "-d", "--name", app, "alpine:3.22", "sleep", "600").CombinedOutput(); err != nil {
		t.Fatalf("start app: %v\n%s", err, out)
	}
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", "-v", app).Run() })

	check := func(t *testing.T, id string, remove func()) {
		t.Helper()
		out, err := exec.Command("docker", "inspect", "-f", "{{range .Mounts}}{{if eq .Type \"volume\"}}{{.Name}} {{end}}{{end}}", id).Output()
		vols := strings.Fields(string(out))
		if err != nil || len(vols) != 2 {
			remove()
			t.Fatalf("the image's volumes: %v, %v", vols, err)
		}
		remove()
		for _, v := range vols {
			if exec.Command("docker", "volume", "inspect", v).Run() == nil {
				t.Errorf("volume %s was left behind", v)
				exec.Command("docker", "volume", "rm", v).Run()
			}
		}
	}
	limits := Limits{Memory: 64 << 20, PidsLimit: 16}
	t.Run("helper", func(t *testing.T) {
		h, err := c.StartHelper(context.Background(), HelperSpec{Image: tag, Entrypoint: []string{"sleep", "60"}, Limits: limits})
		if err != nil {
			t.Fatal(err)
		}
		check(t, h.ID(), h.Remove)
	})
	t.Run("dump", func(t *testing.T) {
		d, err := c.StartDump(context.Background(), DumpSpec{Image: tag, App: app, Cmd: []string{"sleep", "60"}, Limits: limits})
		if err != nil {
			t.Fatal(err)
		}
		check(t, d.ID(), func() { d.Close() })
	})
}
