package appmgr

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"odac/internal/api"
	"odac/internal/docker"
	"odac/internal/report"
	"odac/internal/report/reporttest"
	"odac/internal/source"
)

// secretErr stands for an error whose text names what must stay on the server.
var secretErr = errors.New("secretapp: secretimage at secret.example.test/repo refused")

// checkInstallReport wants one report of typ, made in fn and naming nothing of the app.
func checkInstallReport(t *testing.T, log *reporttest.Log, typ, fn string) {
	t.Helper()
	r := log.One("secret", "example.test")
	if r.Kind != report.KindInstall || r.Component != report.Server || r.Type != typ {
		t.Errorf("report = %+v, want type %s", r, typ)
	}
	if len(r.Stack) != 1 || r.Stack[0].Func != "odac/internal/appmgr.(*Manager)."+fn || r.Stack[0].Line == 0 {
		t.Errorf("stack = %+v, want one frame in %s", r.Stack, fn)
	}
}

func TestFailedInstallsAreReported(t *testing.T) {
	pullErr := func(reason string) error { return &docker.PullError{Reason: reason, Err: secretErr} }
	starts := func(err error) func(*fixture) {
		return func(fx *fixture) { fx.dock.runErr = func(string) error { return err } }
	}
	// A file where the apps' directory should be: nothing can be written.
	noDir := func(fx *fixture) {
		os.RemoveAll(fx.m.appsPath())
		os.MkdirAll(filepath.Dir(fx.m.appsPath()), 0o755)
		os.WriteFile(fx.m.appsPath(), nil, 0o600)
	}
	git := map[string]any{"type": "git", "url": "https://secret.example.test/a/b.git", "name": "secretapp"}
	recipe := map[string]any{"type": "app", "app": "secretimage", "name": "secretapp"}
	template := map[string]any{"type": "template", "name": "secretapp", "apps": map[string]any{
		"web": map[string]any{"image": "secretimage"},
	}}
	image := imagePayload("secretimage", "secretapp")

	for name, tc := range map[string]struct {
		cfg  map[string]any
		prep func(*fixture)
		typ  string // "" for no report
		fn   string
	}{
		"recipe/catalog unreachable": {recipe, func(fx *fixture) {
			fx.hub.getErr = &url.Error{Op: "Post", URL: "https://secret.example.test", Err: syscall.ECONNREFUSED}
		}, report.InstallRecipe, "createFromRecipe"},
		"recipe/unknown name": {recipe, func(fx *fixture) { fx.hub.getErr = secretErr }, "", ""},
		"recipe/bad name":     {map[string]any{"type": "app", "app": "secretimage", "name": "../secret"}, nil, "", ""},
		"recipe/pull":         {recipe, starts(pullErr(docker.ImageRegistry)), report.InstallRegistry, "createFromRecipe"},
		"recipe/start":        {recipe, starts(secretErr), report.InstallStart, "createFromRecipe"},
		"recipe/gpu":          {recipe, starts(fmt.Errorf("%w: secret", docker.ErrGPUUnavailable)), report.InstallGPU, "createFromRecipe"},
		"recipe/storage":      {recipe, noDir, report.InstallStorage, "createFromRecipe"},

		"template/pull":    {template, starts(pullErr(docker.ImageNotFound)), report.InstallNotFound, "createFromTemplate"},
		"template/start":   {template, starts(secretErr), report.InstallStart, "createFromTemplate"},
		"template/storage": {template, noDir, report.InstallStorage, "createFromTemplate"},
		"template/empty":   {map[string]any{"type": "template", "name": "secretapp"}, nil, "", ""},

		"git/clone":      {git, func(fx *fixture) { fx.dock.cloneErr = secretErr }, report.InstallClone, "createBuilt"},
		"git/clone pull": {git, func(fx *fixture) { fx.dock.cloneErr = pullErr(docker.ImageRateLimited) }, report.InstallRateLimited, "createBuilt"},
		"git/build":      {git, func(fx *fixture) { fx.dock.buildErr = secretErr }, report.InstallBuild, "createBuilt"},
		"git/build exit": {git, func(fx *fixture) {
			fx.dock.buildErr = &docker.BuildExitError{Step: "Compilation", Code: 2}
		}, report.InstallBuildExit, "createBuilt"},
		"git/start":           {git, starts(secretErr), report.InstallStart, "createBuilt"},
		"git/unknown project": {git, func(fx *fixture) { fx.dock.buildErr = docker.ErrUnknownProject }, "", ""},
		"git/bad URL":         {map[string]any{"type": "git", "url": "file:///secret", "name": "secretapp"}, nil, "", ""},

		"image/registry": {image, func(fx *fixture) {
			fx.dock.installErr = &docker.ImageError{Reason: docker.ImageRegistry, Err: secretErr}
		}, report.InstallRegistry, "createFromImage"},
		"image/disk": {image, func(fx *fixture) {
			fx.dock.installErr = &docker.ImageError{Reason: docker.ImageDisk, Err: secretErr}
		}, report.InstallDiskSpace, "createFromImage"},
		"image/start": {image, starts(secretErr), report.InstallStart, "createFromImage"},
		"image/wrong name": {image, func(fx *fixture) {
			fx.dock.installErr = &docker.ImageError{Reason: docker.ImageNotFound, Err: secretErr}
		}, "", ""},
		"image/not a name": {imagePayload("$(secret)", "secretapp"), nil, "", ""},
		"image/works":      {image, nil, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			log := reporttest.Capture(t)
			fx := newFixture(t, []any{})
			fx.setRecipe(map[string]any{"name": "secretimage", "image": "secretimage"})
			if tc.prep != nil {
				tc.prep(fx)
			}
			r := fx.m.Create(api.Operator, tc.cfg)
			fx.waitIdle(t)
			if r.Status != (name == "image/works") {
				t.Fatalf("r = %+v", r)
			}
			if tc.typ == "" {
				log.None()
				return
			}
			checkInstallReport(t, log, tc.typ, tc.fn)
		})
	}
}

func TestFailedUploadsAreReported(t *testing.T) {
	site := map[string]string{"index.html": "secret"}
	for name, tc := range map[string]struct {
		files map[string]string
		err   error
		typ   string
	}{
		"broke off":    {site, &source.TransferError{Err: secretErr}, report.InstallTransfer},
		"storage":      {site, secretErr, report.InstallStorage},
		"disk":         {site, &os.PathError{Op: "write", Path: "/secret", Err: syscall.ENOSPC}, report.InstallDiskSpace},
		"browser left": {site, &source.TransferError{Code: "no_peer", Err: secretErr}, ""},
		"unrecognized": {map[string]string{"secret.txt": "x"}, nil, ""},
		"hostile":      {map[string]string{"index.html": "x", "../secret": "x"}, nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			log := reporttest.Capture(t)
			fx := newUploadFixture(t, nil)
			fx.src.err = tc.err
			if r := fx.fetch(t, "up1", tc.files); r.Status {
				t.Fatal("expected failure")
			}
			if tc.typ == "" {
				log.None()
				return
			}
			checkInstallReport(t, log, tc.typ, "FetchSource")
		})
	}

	t.Run("unpack", func(t *testing.T) {
		log := reporttest.Capture(t)
		fx := newUploadFixture(t, nil)
		fx.mustFetch(t, "up1", site)
		if err := os.WriteFile(filepath.Join(fx.apps, uploadsDir, "up1", stagedFile), []byte("damaged"), 0o600); err != nil {
			t.Fatal(err)
		}
		if r := fx.m.Create(api.Operator, map[string]any{"type": "upload", "name": "secretapp", "source": "up1"}); r.Status {
			t.Fatal("expected failure")
		}
		checkInstallReport(t, log, report.InstallUnpack, "createBuilt")
	})
}

// A user who deletes an app while it is installed asked for the failure.
func TestInstallDeletedMeanwhileIsNoError(t *testing.T) {
	for _, cfg := range []map[string]any{
		{"type": "app", "app": "x", "name": "web"},
		{"type": "git", "url": "https://git.example.test/a/b.git", "name": "web"},
	} {
		log := reporttest.Capture(t)
		fx := newFixture(t, []any{})
		fx.setRecipe(map[string]any{"name": "x", "image": "x"})
		fx.dock.runErr = func(string) error {
			fx.m.set(fx.findApp("web")["id"], map[string]any{"_deleted": true})
			return errTest
		}
		if r := fx.m.Create(api.Operator, cfg); r.Status {
			t.Fatal("expected failure")
		}
		log.None()
	}
}

func TestEngineThatIsGoneIsTheReason(t *testing.T) {
	fx := newFixture(t, []any{})
	fx.dock.available = false
	for step, got := range map[string]string{
		"start": fx.m.startFailure(errTest), "build": fx.m.buildFailure(errTest), "clone": fx.m.prepareFailure(typeGit, errTest),
	} {
		if got != report.InstallEngine {
			t.Errorf("%s: %s", step, got)
		}
	}
}
