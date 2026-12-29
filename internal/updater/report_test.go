package updater

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"odac/internal/report"
	"odac/internal/report/reporttest"
)

var secretErr = errors.New("secret.example.test refused")

// failingDocker fails one call of the fake daemon.
type failingDocker struct {
	*fakeWorld
	create, start string // the image or container it fails for
}

func (d failingDocker) Create(opts CreateOptions) (string, error) {
	if d.create != "" && d.create == opts.Image {
		return "", secretErr
	}
	return d.fakeWorld.Create(opts)
}

func (d failingDocker) Start(name string) error {
	if d.start != "" && d.start == name {
		return secretErr
	}
	return d.fakeWorld.Start(name)
}

func TestFailedUpdatesAreReported(t *testing.T) {
	image := defaultImage
	cloned := func(fx *fixture) {
		fx.w.onCreate = func(_ string, opts CreateOptions) {
			if opts.Image == "alpine/git" {
				os.MkdirAll(fx.u.downloadPath(), 0o755)
				os.WriteFile(filepath.Join(fx.u.downloadPath(), "Dockerfile"), nil, 0o600)
			}
		}
	}
	execute := func(fx *fixture) error { return fx.u.execute() }
	download := func(fx *fixture) error { return fx.u.download() }

	for name, tc := range map[string]struct {
		channel string
		prep    func(*fixture)
		run     func(*fixture) error
		typ, fn string
	}{
		"download": {"stable", func(fx *fixture) { fx.w.pullErr[image] = secretErr },
			func(fx *fixture) error { _, err := fx.u.Start(); return err }, report.UpdateDownload, "checkForUpdates"},
		"clone": {"beta", func(fx *fixture) { fx.u.deps.Docker = failingDocker{fakeWorld: fx.w, create: "alpine/git"} },
			download, report.UpdateDownload, "buildFromSource.func1"},
		"build": {"beta", func(fx *fixture) { cloned(fx); fx.w.waitCode["anon2"] = 1 },
			download, report.UpdateBuild, "buildFromSource.func1"},
		"create": {"stable", func(fx *fixture) { fx.u.deps.Docker = failingDocker{fakeWorld: fx.w, create: image} },
			execute, report.UpdateCreate, "executeInner"},
		"start": {"stable", func(fx *fixture) { fx.u.deps.Docker = failingDocker{fakeWorld: fx.w, start: updateContainerName} },
			execute, report.UpdateStart, "executeInner"},
		"timeout": {"stable", func(fx *fixture) { fx.u.globalTimeout = 50 * time.Millisecond },
			execute, report.UpdateTimeout, "executeInner"},
		"handover elsewhere": {"stable", func(fx *fixture) {
			fx.u.platform = "darwin"
			fx.u.deps.Docker = failingDocker{fakeWorld: fx.w, create: runnerImage}
		}, execute, report.UpdateHandover, "executeInner"},
	} {
		t.Run(name, func(t *testing.T) {
			log := reporttest.Capture(t)
			fx := newFixture(t)
			t.Setenv("ODAC_CHANNEL", tc.channel)
			fx.w.world["odac"] = &fakeContainer{
				policy: "unless-stopped", running: true, binds: []string{"/host/secret:" + fx.u.baseDir},
			}
			tc.prep(fx)
			if err := tc.run(fx); err == nil {
				t.Fatal("expected failure")
			}
			checkUpdateReport(t, log, tc.typ, tc.fn)
		})
	}
}

// The new server dies during the handover: the old one reports how it went on, once.
func TestRollbackIsReported(t *testing.T) {
	for typ, initErr := range map[string]error{report.UpdateRolledBack: nil, report.UpdateRollbackFailed: secretErr} {
		t.Run(typ, func(t *testing.T) {
			log := reporttest.Capture(t)
			fx := newFixture(t)
			fx.w.world["odac"] = &fakeContainer{policy: "unless-stopped", running: true}
			done := startExecute(t, fx)
			fx.sys.mu.Lock()
			fx.sys.initFn = func() error { return initErr }
			fx.sys.mu.Unlock()
			dialHandshake(t, fx, func(conn net.Conn) { conn.Close() })
			if err := <-done; err == nil {
				t.Fatal("expected failure")
			}
			checkUpdateReport(t, log, typ, "executeInner")
		})
	}
}

func checkUpdateReport(t *testing.T, log *reporttest.Log, typ, fn string) {
	t.Helper()
	r := log.One("secret", "example.test")
	if r.Kind != report.KindUpdate || r.Component != report.Server || r.Type != typ {
		t.Errorf("report = %+v, want type %s", r, typ)
	}
	if len(r.Stack) != 1 || r.Stack[0].Func != "odac/internal/updater.(*Updater)."+fn || r.Stack[0].Line == 0 {
		t.Errorf("stack = %+v, want one frame in %s", r.Stack, fn)
	}
}
