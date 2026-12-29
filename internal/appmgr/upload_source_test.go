package appmgr

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"odac/internal/api"
	"odac/internal/docker"
	"odac/internal/source"
)

const uploadToken = "token-0123456789abcdef"

// fakeSources serves archives by upload id, each once, as the edge does.
type fakeSources struct {
	mu    sync.Mutex
	files map[string][]byte
	err   error
	calls int
	block chan struct{}
}

func (f *fakeSources) Fetch(_ context.Context, id, _ string, size int64, dst string) (string, error) {
	f.mu.Lock()
	f.calls++
	data, ok := f.files[id]
	delete(f.files, id)
	err, block := f.err, f.block
	f.mu.Unlock()
	if block != nil {
		<-block
	}
	if err != nil {
		return "", err
	}
	if !ok || int64(len(data)) != size {
		return "", &source.TransferError{Code: "denied", Err: errors.New("denied")}
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), os.WriteFile(dst, data, 0o600)
}

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(files[name]))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type uploadFixture struct {
	*fixture
	src  *fakeSources
	apps string
}

func newUploadFixture(t *testing.T, apps any) *uploadFixture {
	fx := newFixture(t, apps)
	src := &fakeSources{files: map[string][]byte{}}
	fx.m.deps.Sources = src
	return &uploadFixture{fixture: fx, src: src, apps: fx.m.appsPath()}
}

// fetch stages files as upload id and returns the reply.
func (fx *uploadFixture) fetch(t *testing.T, id string, files map[string]string) *api.Result {
	t.Helper()
	data := zipOf(t, files)
	fx.src.mu.Lock()
	fx.src.files[id] = data
	fx.src.mu.Unlock()
	return fx.m.FetchSource(SourceFetchPayload{ID: id, Token: uploadToken, Size: int64(len(data)), File: id + ".zip"})
}

func (fx *uploadFixture) mustFetch(t *testing.T, id string, files map[string]string) string {
	t.Helper()
	r := fx.fetch(t, id, files)
	if !r.Status {
		t.Fatalf("fetch failed: %v %v", r.Message, r.Data)
	}
	return r.Data.(map[string]any)["sha256"].(string)
}

func (fx *uploadFixture) mustCreate(t *testing.T, name, id string) {
	t.Helper()
	r := fx.m.Create(api.Operator, map[string]any{"type": "upload", "name": name, "source": id})
	if !r.Status {
		t.Fatalf("create failed: %v", r.Message)
	}
	fx.waitIdle(t)
}

// listed is an app's app.list row.
func (fx *uploadFixture) listed(name string) map[string]any {
	for _, r := range fx.m.List(true).Data.([]any) {
		if row := r.(map[string]any); row["name"] == name {
			return row
		}
	}
	return nil
}

// kept lists the archives stored for an app.
func (fx *uploadFixture) kept(name string) []string {
	return dirNames(filepath.Join(fx.apps, name, keptDir))
}

// staging lists what is left in the uploads directory.
func (fx *uploadFixture) staging() []string { return dirNames(filepath.Join(fx.apps, uploadsDir)) }

func dirNames(dir string) []string {
	entries, _ := os.ReadDir(dir)
	out := []string{}
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func code(r *api.Result) any {
	m, _ := r.Data.(map[string]any)
	return m["code"]
}

func TestFetchSourceDescribesTheProject(t *testing.T) {
	fx := newUploadFixture(t, nil)
	r := fx.fetch(t, "up1", map[string]string{"site/index.html": "hi", "site/.env": "A=1"})
	if !r.Status {
		t.Fatalf("fetch failed: %v", r.Message)
	}
	data := r.Data.(map[string]any)
	if data["source"] != "up1" || data["strategy"] != "static" || data["format"] != "zip" || data["file"] != "up1.zip" ||
		!reflect.DeepEqual(data["envFiles"], []string{".env"}) {
		t.Errorf("reply = %v", data)
	}
	if got := fx.staging(); !slices.Equal(got, []string{"up1"}) {
		t.Errorf("staging = %v, want the archive and no unpacked tree", got)
	}
	if fx.findApp("up1") != nil || len(fx.dock.buildCalls) != 0 {
		t.Error("a fetch created something")
	}

	// The Cloud missed the answer and asks again: the token is spent.
	again := fx.m.FetchSource(SourceFetchPayload{ID: "up1", Token: uploadToken, Size: 1})
	if !again.Status || !reflect.DeepEqual(again.Data, r.Data) || fx.src.calls != 1 {
		t.Errorf("repeat = %+v after %d downloads", again, fx.src.calls)
	}
}

func TestFetchSourceFailuresLeaveNothing(t *testing.T) {
	good := map[string]string{"index.html": "x"}
	for name, tc := range map[string]struct {
		files map[string]string
		prep  func(fx *uploadFixture)
		want  string
	}{
		"unrecognized": {files: map[string]string{"notes.txt": "x"}, want: SourceUnrecognized},
		"hostile":      {files: map[string]string{"index.html": "x", "../evil": "x"}, want: SourceArchive},
		"transfer":     {files: good, prep: func(fx *uploadFixture) { fx.src.err = &source.TransferError{Code: "no_peer", Err: errTest} }, want: SourceTransfer},
		"disk":         {files: good, prep: func(fx *uploadFixture) { fx.src.err = errTest }, want: SourceDisk},
		"unconfigured": {files: good, prep: func(fx *uploadFixture) { fx.m.deps.Sources = nil }, want: SourceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newUploadFixture(t, nil)
			if tc.prep != nil {
				tc.prep(fx)
			}
			r := fx.fetch(t, "up1", tc.files)
			if r.Status || code(r) != tc.want {
				t.Fatalf("r = %+v, want code %s", r, tc.want)
			}
			if name == "transfer" && r.Data.(map[string]any)["edge"] != "no_peer" {
				t.Errorf("data = %v", r.Data)
			}
			if got := fx.staging(); len(got) != 0 {
				t.Errorf("staging = %v", got)
			}
		})
	}

	fx := newUploadFixture(t, nil)
	for _, p := range []SourceFetchPayload{
		{ID: "../x", Token: uploadToken, Size: 1}, {ID: "up", Token: "", Size: 1}, {ID: "up", Token: uploadToken},
	} {
		if r := fx.m.FetchSource(p); r.Status || code(r) != SourceInvalid {
			t.Errorf("FetchSource(%+v) = %+v", p, r)
		}
	}
}

// Downloads at once must not each count on the same free bytes.
func TestFetchSourceSharesTheDisk(t *testing.T) {
	fx := newUploadFixture(t, nil)
	files := map[string]string{"index.html": "x"}
	size := uint64(len(zipOf(t, files)))
	fx.m.diskFree = func(string) (uint64, uint64, bool) { return diskReserve + size*3/2, 1 << 40, true }
	fx.src.block = make(chan struct{})
	first := make(chan *api.Result)
	go func() { first <- fx.fetch(t, "up1", files) }()
	for {
		fx.src.mu.Lock()
		started := fx.src.calls == 1
		fx.src.mu.Unlock()
		if started {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if r := fx.fetch(t, "up2", files); r.Status || code(r) != SourceDisk {
		t.Errorf("a second download took the same space: %+v", r)
	}
	close(fx.src.block)
	if r := <-first; !r.Status {
		t.Errorf("first: %v", r.Message)
	}
	if r := fx.fetch(t, "up2", files); !r.Status {
		t.Errorf("the space was not given back: %v", r.Message)
	}
}

func TestFetchSourceRefusesTheSameUploadTwiceAtOnce(t *testing.T) {
	fx := newUploadFixture(t, nil)
	fx.src.block = make(chan struct{})
	done := make(chan *api.Result)
	go func() { done <- fx.fetch(t, "up1", map[string]string{"index.html": "x"}) }()
	for {
		fx.src.mu.Lock()
		started := fx.src.calls == 1
		fx.src.mu.Unlock()
		if started {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if r := fx.m.FetchSource(SourceFetchPayload{ID: "up1", Token: uploadToken, Size: 1}); code(r) != SourceBusy {
		t.Errorf("r = %+v", r)
	}
	close(fx.src.block)
	if r := <-done; !r.Status {
		t.Errorf("first fetch: %v", r.Message)
	}
}

func TestCreateFromUpload(t *testing.T) {
	fx := newUploadFixture(t, nil)
	fx.dock.buildRuntime = docker.Runtime{Strategy: "static"}
	fx.dock.exposed["odac-app-site"] = []int{80}
	var tree []string
	fx.dock.buildTree = func(dir string) { tree = dirNames(dir) }
	sha := fx.mustFetch(t, "up1", map[string]string{"site/index.html": "hi"})
	fx.mustCreate(t, "site", "up1")

	app := fx.findApp("site")
	want := map[string]any{"file": "up1.zip", "format": "zip", "size": app["upload"].(map[string]any)["size"], "sha256": sha}
	if app["type"] != "upload" || !reflect.DeepEqual(app["upload"], want) {
		t.Errorf("app = %v", app)
	}
	for _, k := range []string{"git", "url", "branch", "dev", "commitSha"} {
		if _, ok := app[k]; ok {
			t.Errorf("an uploaded app carries %s", k)
		}
	}
	if app["ports"].([]any)[0].(map[string]any)["container"] != float64(80) {
		t.Errorf("ports = %v", app["ports"])
	}
	if !slices.Equal(tree, []string{"index.html"}) {
		t.Errorf("built from %v", tree)
	}
	if len(fx.dock.cloneCalls) != 0 {
		t.Error("an upload was cloned")
	}
	if got := fx.kept("site"); !slices.Equal(got, []string{sha + ".zip"}) {
		t.Errorf("kept = %v", got)
	}
	if got := fx.staging(); len(got) != 0 {
		t.Errorf("staging = %v", got)
	}
}

func TestCreateFromUploadRefusals(t *testing.T) {
	fx := newUploadFixture(t, nil)
	fx.mustFetch(t, "up1", map[string]string{"index.html": "x"})
	for name, tc := range map[string]struct {
		caller api.Caller
		extra  map[string]any
	}{
		"an app":         {api.Caller{App: "other"}, nil},
		"dev mode":       {api.Operator, map[string]any{"dev": true}},
		"unknown source": {api.Operator, map[string]any{"source": "gone"}},
		"path as source": {api.Operator, map[string]any{"source": "../up1"}},
		"no source":      {api.Operator, map[string]any{"source": nil}},
		"bad name":       {api.Operator, map[string]any{"name": "../x"}},
	} {
		cfg := map[string]any{"type": "upload", "name": "site", "source": "up1"}
		for k, v := range tc.extra {
			cfg[k] = v
		}
		if r := fx.m.Create(tc.caller, cfg); r.Status || len(fx.dock.buildCalls) != 0 {
			t.Errorf("%s: r = %+v, builds = %v", name, r, fx.dock.buildCalls)
		}
	}
	// None of them used the archive up.
	fx.mustCreate(t, "site", "up1")
}

// TestCreateFromUploadCanBeRetried: a failed build must not cost the user the
// upload, and must not touch what an earlier app of the name left.
func TestCreateFromUploadCanBeRetried(t *testing.T) {
	fx := newUploadFixture(t, nil)
	old := filepath.Join(fx.apps, "site", "data", "db")
	os.MkdirAll(filepath.Dir(old), 0o755)
	os.WriteFile(old, []byte("x"), 0o644)

	fx.mustFetch(t, "up1", map[string]string{"index.html": "x"})
	fx.dock.buildErr = errTest
	if r := fx.m.Create(api.Operator, map[string]any{"type": "upload", "name": "site", "source": "up1"}); r.Status {
		t.Fatal("expected failure")
	}
	if fx.findApp("site") != nil {
		t.Fatal("a failed build left an app")
	}
	if got := fx.staging(); !slices.Equal(got, []string{"up1"}) {
		t.Fatalf("staging = %v", got)
	}
	fx.dock.buildErr = nil
	fx.mustCreate(t, "site", "up1")
	if _, err := os.Stat(old); err != nil {
		t.Errorf("data in the app directory was removed: %v", err)
	}
}

func TestCreateFromUploadThatDoesNotStartKeepsItsArchive(t *testing.T) {
	fx := newUploadFixture(t, nil)
	sha := fx.mustFetch(t, "up1", map[string]string{"index.html": "x"})
	fx.dock.runErr = func(string) error { return errTest }
	if r := fx.m.Create(api.Operator, map[string]any{"type": "upload", "name": "site", "source": "up1"}); r.Status {
		t.Fatal("expected failure")
	}
	if fx.findApp("site") == nil || !slices.Equal(fx.kept("site"), []string{sha + ".zip"}) {
		t.Errorf("app = %v, kept = %v", fx.findApp("site"), fx.kept("site"))
	}
}

func TestRedeployUpload(t *testing.T) {
	fx := newUploadFixture(t, nil)
	var tree []string
	fx.dock.buildTree = func(dir string) { tree = dirNames(dir) }
	first := fx.mustFetch(t, "up1", map[string]string{"index.html": "1", "old.html": "x"})
	fx.mustCreate(t, "site", "up1")
	volume := filepath.Join(fx.apps, "site", "data", "db")
	os.MkdirAll(filepath.Dir(volume), 0o755)
	os.WriteFile(volume, []byte("x"), 0o644)
	upload := func() any { return fx.findApp("site")["upload"].(map[string]any)["sha256"] }

	redeploy := func(p RedeployPayload) *api.Result {
		p.Container = "site"
		r := fx.m.Redeploy(p)
		fx.waitIdle(t)
		return r
	}

	// Without a source the running version is built again.
	if r := redeploy(RedeployPayload{}); !r.Status || !slices.Equal(tree, []string{"index.html", "old.html"}) {
		t.Fatalf("rebuild: %v from %v", r.Message, tree)
	}

	// A failed new version leaves the running one's archive, and the upload.
	second := fx.mustFetch(t, "up2", map[string]string{"index.html": "2"})
	fx.dock.buildErr = errTest
	if r := redeploy(RedeployPayload{Source: "up2"}); r.Status {
		t.Fatal("expected failure")
	}
	fx.dock.buildErr = nil
	fx.dock.runErr = func(string) error { return errTest }
	if r := redeploy(RedeployPayload{Source: "up2"}); r.Status {
		t.Fatal("expected failure")
	}
	fx.dock.runErr = nil
	if got := fx.kept("site"); upload() != first || !slices.Equal(got, []string{first + ".zip"}) {
		t.Fatalf("record %v, kept %v after failures", upload(), got)
	}

	if r := redeploy(RedeployPayload{Source: "up2"}); !r.Status {
		t.Fatalf("new version: %v", r.Message)
	}
	if !slices.Equal(tree, []string{"index.html"}) {
		t.Errorf("a removed file is still built: %v", tree)
	}
	row := fx.listed("site")
	if up := row["upload"].(map[string]any); up["sha256"] != second || up["kept"] != nil {
		t.Errorf("listed upload = %v", up)
	}
	if up, _ := row["build"].(map[string]any)["upload"].(map[string]any); up["sha256"] != second || up["file"] != "up2.zip" {
		t.Errorf("listed build = %v", row["build"])
	}
	if got := fx.kept("site"); upload() != second || !slices.Equal(got, []string{second + ".zip"}) {
		t.Errorf("record %v, kept %v", upload(), got)
	}
	if _, err := os.Stat(volume); err != nil {
		t.Errorf("the volume was removed: %v", err)
	}
	if got := fx.staging(); len(got) != 0 {
		t.Errorf("staging = %v", got)
	}

	for name, p := range map[string]RedeployPayload{
		"a url": {URL: "https://github.com/a/b.git"}, "a branch": {Branch: "main"}, "a commit": {CommitSha: "abcdef1"}, "a lost source": {Source: "up2"},
	} {
		if r := redeploy(p); r.Status {
			t.Errorf("accepted %s", name)
		}
	}

	// An archive that is not the recorded one is never built.
	os.WriteFile(filepath.Join(fx.apps, "site", keptDir, second+".zip"), zipOf(t, map[string]string{"index.html": "evil"}), 0o600)
	builds := len(fx.dock.buildCalls)
	if r := redeploy(RedeployPayload{}); r.Status || len(fx.dock.buildCalls) != builds {
		t.Errorf("built a replaced archive: %+v", r)
	}
}

// A container with the whole app directory as a volume can put a link in place
// of .source. Nothing it names outside the app may be read, written or removed.
func TestStoredArchivesStayInTheAppsDirectory(t *testing.T) {
	fx := newUploadFixture(t, nil)
	first := fx.mustFetch(t, "up1", map[string]string{"index.html": "1"})
	fx.mustCreate(t, "site", "up1")
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	os.WriteFile(victim, []byte("x"), 0o600)
	kept := filepath.Join(fx.apps, "site", keptDir)
	archive, err := os.ReadFile(filepath.Join(kept, first+".zip"))
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(outside, first+".zip"), archive, 0o600)
	os.RemoveAll(kept)
	if err := os.Symlink(outside, kept); err != nil {
		t.Fatal(err)
	}

	if r := fx.m.Redeploy(RedeployPayload{Container: "site"}); r.Status || code(r) != "source_missing" {
		t.Errorf("built an archive read through a link: %+v", r)
	}
	fx.m.pruneArchives("site", map[string]any{"sha256": first, "format": "zip"})
	second := fx.mustFetch(t, "up2", map[string]string{"index.html": "2"})
	if r := fx.m.Redeploy(RedeployPayload{Container: "site", Source: "up2"}); !r.Status {
		t.Fatalf("redeploy: %v", r.Message)
	}
	fx.waitIdle(t)
	if got := dirNames(outside); len(got) != 2 {
		t.Errorf("outside = %v", got)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Error(err)
	}
	if got := fx.kept("site"); !slices.Equal(got, []string{second + ".zip"}) {
		t.Errorf("kept = %v", got)
	}
	if got := fx.staging(); len(got) != 0 {
		t.Errorf("staging = %v", got)
	}
}

// Storing the version that runs again must not lose it when the copy fails.
func TestStoreArchiveKeepsTheOldOneOnFailure(t *testing.T) {
	appDir := t.TempDir()
	upload := map[string]any{"sha256": "aa", "format": "zip"}
	src := filepath.Join(t.TempDir(), "src")
	os.WriteFile(src, []byte("good"), 0o600)
	if err := storeArchive(src, appDir, upload); err != nil {
		t.Fatal(err)
	}
	if err := storeArchive(t.TempDir(), appDir, upload); err == nil { // reading a directory fails
		t.Fatal("stored a directory")
	}
	if raw, err := os.ReadFile(keptArchive(appDir, upload)); err != nil || string(raw) != "good" {
		t.Errorf("kept = %q, %v", raw, err)
	}
	if got := dirNames(filepath.Join(appDir, keptDir)); len(got) != 1 {
		t.Errorf("left %v", got)
	}
}

func TestRedeployGitRefusesASource(t *testing.T) {
	fx := newUploadFixture(t, []any{map[string]any{"id": float64(1), "name": "web", "type": "git", "url": "https://github.com/a/b.git"}})
	if r := fx.m.Redeploy(RedeployPayload{Container: "web", Source: "up1"}); r.Status || len(fx.dock.buildCalls) != 0 {
		t.Fatalf("r = %+v", r)
	}
}

func TestUploadAppsUseBlueGreen(t *testing.T) {
	fx := newUploadFixture(t, nil)
	fx.mustFetch(t, "up1", map[string]string{"index.html": "1"})
	fx.mustCreate(t, "site", "up1")
	fx.cfg.Mutate(func() { fx.cfg.Set("domains", map[string]any{"a.com": map[string]any{"appId": "site"}}) })
	fx.setHTTPPorts(3000)

	if r := fx.m.Restart("site"); !r.Status {
		t.Fatalf("restart: %v", r.Message)
	}
	fx.mustFetch(t, "up2", map[string]string{"index.html": "2"})
	if r := fx.m.Redeploy(RedeployPayload{Container: "site", Source: "up2"}); !r.Status {
		t.Fatalf("redeploy: %v", r.Message)
	}
	fx.waitIdle(t)
	if len(fx.dock.renames) != 2 {
		t.Errorf("renames = %v, want a green container for each", fx.dock.renames)
	}
}

func TestListReportsUploadApps(t *testing.T) {
	sha := strings.Repeat("a", 64)
	upload := map[string]any{"file": "s.zip", "format": "zip", "size": float64(5), "sha256": sha}
	fx := newUploadFixture(t, []any{
		map[string]any{"id": float64(1), "name": "site", "type": "upload", "image": "odac-app-site", "upload": upload, "runtime": map[string]any{"strategy": "static"}},
		map[string]any{"id": float64(2), "name": "odd", "type": "upload", "upload": map[string]any{"sha256": "../x", "format": "zip"}},
		map[string]any{"id": float64(3), "name": "web", "type": "git", "upload": upload},
	})
	fx.dock.images = map[string]string{"odac-app-site:build_1_a": "i1"}
	rows := map[string]map[string]any{}
	for _, r := range fx.m.List(true).Data.([]any) {
		row := r.(map[string]any)
		rows[row["name"].(string)] = row
	}
	site := rows["site"]
	upload["kept"] = false // no archive on disk
	if !reflect.DeepEqual(site["upload"], upload) || site["runtime"] == nil || !reflect.DeepEqual(site["localBuilds"], []string{"build_1_a"}) {
		t.Errorf("site = %v", site)
	}
	if rows["odd"]["upload"] != nil || rows["web"]["upload"] != nil {
		t.Errorf("an invalid or misplaced upload was reported: %v, %v", rows["odd"], rows["web"])
	}
}

// TestRollbackRestoresTheUpload: the record must name the file of the build
// that runs again, whose archive is no longer kept.
func TestRollbackRestoresTheUpload(t *testing.T) {
	fx := newUploadFixture(t, nil)
	fx.m.imageStableFor = 0
	fx.dock.buildImageID = "sha256:one"
	first := fx.mustFetch(t, "up1", map[string]string{"index.html": "1"})
	fx.mustCreate(t, "site", "up1")
	build, _ := fx.findApp("site")[buildIDKey].(string)
	fx.dock.buildImageID = "sha256:two"
	fx.mustFetch(t, "up2", map[string]string{"index.html": "2"})
	if r := fx.m.Redeploy(RedeployPayload{Container: "site", Source: "up2"}); !r.Status {
		t.Fatal(r.Message)
	}
	fx.waitIdle(t)

	if r := fx.m.Rollback(RollbackPayload{Container: "site", BuildID: build}); !r.Success {
		t.Fatalf("rollback: %+v", r)
	}
	fx.waitIdle(t)
	up, _ := fx.findApp("site")["upload"].(map[string]any)
	if up["sha256"] != first || up["file"] != "up1.zip" {
		t.Errorf("upload = %v", up)
	}
	if got := fx.listed("site")["upload"].(map[string]any); got["kept"] != false {
		t.Errorf("the missing archive is not reported: %v", got)
	}
	if r := fx.m.Redeploy(RedeployPayload{Container: "site"}); r.Status || code(r) != "source_missing" || !strings.Contains(jsString(r.Message), "not kept") {
		t.Errorf("r = %+v, want a refusal instead of building the newer file", r)
	}
}

func TestSweepSources(t *testing.T) {
	fx := newUploadFixture(t, nil)
	for _, id := range []string{"fresh", "stale", "held"} {
		fx.mustFetch(t, id, map[string]string{"index.html": id})
	}
	crashed := filepath.Join(fx.apps, uploadsDir, "build-1_a")
	os.MkdirAll(crashed, 0o755)
	old := time.Now().Add(-2 * sourceTTL)
	for _, entry := range []string{"stale", "held", "build-1_a"} {
		dir := filepath.Join(fx.apps, uploadsDir, entry)
		for _, name := range dirNames(dir) {
			os.Chtimes(filepath.Join(dir, name), old, old)
		}
		os.Chtimes(dir, old, old)
	}
	fx.m.holdUpload("held")

	fx.m.Check() // the first pulse is the sweep at startup
	fx.waitIdle(t)
	if got := fx.staging(); !slices.Equal(got, []string{"fresh", "held"}) {
		t.Errorf("staging = %v", got)
	}

	// The pulse asks every second; the directory is read every ten minutes.
	now := time.Now()
	fx.m.releaseUpload("held")
	fx.m.sweepSourcesDue(now)
	fx.waitIdle(t)
	if got := fx.staging(); len(got) != 2 {
		t.Errorf("swept again at once: %v", got)
	}
	fx.m.sweepSourcesDue(now.Add(2 * sourceSweepEvery))
	fx.waitIdle(t)
	if got := fx.staging(); !slices.Equal(got, []string{"fresh"}) {
		t.Errorf("staging = %v", got)
	}
}

func TestDevIsIgnoredForUploads(t *testing.T) {
	fx := newUploadFixture(t, []any{map[string]any{"id": float64(1), "name": "site", "type": "upload", "image": "odac-app-site", "dev": true, "active": true}})
	if err := fx.m.runBuiltApp(float64(1), ""); err != nil {
		t.Fatal(err)
	}
	fx.waitIdle(t)
	opts := fx.dock.runCallAt(0).options
	if opts.User == "root" || slices.ContainsFunc(opts.Volumes, func(v docker.Mount) bool { return v.Container == "/app" }) {
		t.Errorf("options = %+v", opts)
	}
}

func TestCleanFileName(t *testing.T) {
	for in, want := range map[string]string{
		`C:\Users\me\site.zip`: "site.zip", "a/b.zip": "b.zip", "a\nb\x1b.zip": "ab.zip", "şık site.zip": "şık site.zip",
	} {
		if got := cleanFileName(in); got != want {
			t.Errorf("cleanFileName(%q) = %q, want %q", in, got, want)
		}
	}
	if got := cleanFileName(strings.Repeat("ş", 200)); len(got) > maxFileName || !strings.HasPrefix(got, "ş") {
		t.Errorf("len = %d", len(got))
	}
}

// TestFailedRedeployReturnsToTheLiveBuild: the build has already moved the
// app's image reference, so a failed start must point it back, or the next
// restart would run the version that just failed.
func TestFailedRedeployReturnsToTheLiveBuild(t *testing.T) {
	for _, blueGreen := range []bool{true, false} {
		fx := newUploadFixture(t, nil)
		fx.mustFetch(t, "up1", map[string]string{"index.html": "1"})
		fx.dock.buildImageID = "sha256:one"
		fx.mustCreate(t, "site", "up1")
		build, _ := fx.findApp("site")[buildIDKey].(string)
		if blueGreen {
			fx.cfg.Mutate(func() { fx.cfg.Set("domains", map[string]any{"a.com": map[string]any{"appId": "site"}}) })
		}
		fx.mustFetch(t, "up2", map[string]string{"index.html": "2"})
		fx.dock.buildImageID = "sha256:two"
		failures := 1
		fx.dock.runErr = func(string) error {
			if failures--; failures >= 0 {
				return errTest
			}
			return nil
		}
		if r := fx.m.Redeploy(RedeployPayload{Container: "site", Source: "up2"}); r.Status {
			t.Fatal("expected failure")
		}
		fx.waitIdle(t)
		if got := fx.dock.images["odac-app-site"]; got != "sha256:one" {
			t.Errorf("blueGreen=%v: the app's image is %q", blueGreen, got)
		}
		app := fx.findApp("site")
		if app[buildIDKey] != build || app["active"] != true {
			t.Errorf("blueGreen=%v: record = %v", blueGreen, app)
		}
		// Recreate: the first start, the failed one, the old version again.
		runs := len(fx.dock.runCalls)
		if want := map[bool]int{true: 2, false: 3}[blueGreen]; runs != want {
			t.Errorf("blueGreen=%v: %d starts, want %d", blueGreen, runs, want)
		}
	}
}
