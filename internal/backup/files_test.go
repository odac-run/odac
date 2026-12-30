package backup

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"odac/internal/backup/consistency"
	"odac/internal/backup/proto"
)

// mount adds a volume to an app of the harness.
func (h *harness) mount(app, host, container string) {
	h.apps.mu.Lock()
	defer h.apps.mu.Unlock()
	a := h.apps.apps[app]
	a.Volumes = append(slices.Clone(a.Volumes), consistency.Volume{Host: host, Container: container})
	h.apps.apps[app] = a
}

func writeFile(t *testing.T, p, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func stored(h *harness, target, run, name string) map[string][]byte {
	h.run.mu.Lock()
	defer h.run.mu.Unlock()
	rp := h.run.repo(target)
	for _, s := range rp.snaps {
		if s.Run == run && s.Source.Name == name {
			return rp.files[s.ID]
		}
	}
	return nil
}

func TestAMountedFileIsBackedUp(t *testing.T) {
	h := newHarness(t)
	h.app("db")
	conf := filepath.Join(h.base, "apps", "db", "config", "log.xml")
	writeFile(t, conf, "<log/>", 0o640)
	h.mount("db", conf, "/etc/db/log.xml:ro")
	rec := h.runNow(h.job("j1", "t1", 60, "db"))
	if rec.Status != StatusOK || len(rec.Apps[0].Warnings) != 0 {
		t.Fatalf("record %+v", rec)
	}
	if got := stored(h, "t1", rec.Run, "file-etc-db-log.xml"); len(got) != 1 || string(got["log.xml"]) != "<log/>" {
		t.Fatalf("stored %v", got)
	}
	if left, _ := os.ReadDir(filepath.Join(h.base, "backup", "definitions")); len(left) != 0 {
		t.Fatalf("the run left %v", left)
	}
}

func TestAMountedFileThatCannotBeStoredIsNamed(t *testing.T) {
	h := newHarness(t)
	h.app("db")
	dir := filepath.Join(h.base, "apps", "db", "config")
	big, link, foreign := filepath.Join(dir, "big"), filepath.Join(dir, "link"), filepath.Join(dir, "foreign")
	writeFile(t, big, "", 0o600)
	os.Truncate(big, maxMountedFile+1)
	writeFile(t, foreign, "ODAC's own", 0o600)
	os.Symlink(foreign, link)
	h.m.cfg.Sees = func(p string) bool { return p != foreign }
	// A file inside a volume is in that volume's snapshot already.
	inner := filepath.Join(h.base, "apps", "db", "data", "inner.conf")
	writeFile(t, inner, "x", 0o600)
	for _, p := range []string{big, link, foreign, inner} {
		h.mount("db", p, "/etc/"+filepath.Base(p))
	}
	rec := h.runNow(h.job("j1", "t1", 60, "db"))
	var codes []string
	for _, w := range rec.Apps[0].Warnings {
		codes = append(codes, w.Code)
	}
	slices.Sort(codes)
	if rec.Status != StatusOK || !slices.Equal(codes, []string{"file_not_stored", "missing_directory", "missing_directory"}) {
		t.Fatalf("record %+v", rec)
	}
	for _, s := range h.run.repo("t1").snaps {
		if strings.HasPrefix(s.Source.Name, "file-") {
			t.Fatalf("stored %s", s.Source.Name)
		}
	}
}

func TestCopyMountedKeepsModeAndTime(t *testing.T) {
	src := filepath.Join(t.TempDir(), "a.conf")
	writeFile(t, src, "a", 0o600)
	os.Chmod(src, 0o604)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	os.Chtimes(src, at, at)
	dir := filepath.Join(t.TempDir(), "x")
	if level, err := copyMounted("", src, dir); err != nil || level != consistency.Consistent {
		t.Fatal(level, err)
	}
	st, err := os.Stat(filepath.Join(dir, "a.conf"))
	if err != nil || st.Mode().Perm() != 0o604 || !st.ModTime().Equal(at) {
		t.Fatalf("%v %v", st, err)
	}
}

// An app can swap a directory on the way to its file, or the file itself, while
// the backup runs. The copy must neither leave the app nor wait for a writer.
func TestCopyMountedFollowsNoLink(t *testing.T) {
	apps, outside := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(outside, "secret.json"), "secret", 0o600)
	writeFile(t, filepath.Join(apps, "db", "real", "a.conf"), "a", 0o600)
	os.Symlink(outside, filepath.Join(apps, "db", "config"))
	os.Symlink(filepath.Join(outside, "secret.json"), filepath.Join(apps, "db", "link.conf"))
	fifo := filepath.Join(apps, "db", "fifo.conf")
	if err := exec.Command("mkfifo", fifo).Run(); err != nil {
		t.Skip(err)
	}
	for _, c := range []struct{ apps, src string }{
		{apps, filepath.Join(apps, "db", "config", "secret.json")},
		{apps, filepath.Join(apps, "db", "link.conf")},
		{"", filepath.Join(apps, "db", "link.conf")},
		{apps, fifo},
		{"", fifo},
	} {
		if _, err := copyMounted(c.apps, c.src, filepath.Join(t.TempDir(), "x")); err == nil {
			t.Errorf("%s was copied", c.src)
		}
	}
	if _, err := copyMounted(apps, filepath.Join(apps, "db", "real", "a.conf"), filepath.Join(t.TempDir(), "x")); err != nil {
		t.Error(err)
	}
}

// fileRestore is a restoreSetup whose database mounts a config file, even
// below its data directory, where the emptied volume must not take it.
func fileRestore(t *testing.T) (*restoreSetup, string, string) {
	s := newRestoreSetup(t)
	conf := filepath.Join(s.base, "apps", "db", "config", "pg.conf")
	writeFile(t, conf, "v1", 0o644)
	s.mount("db", conf, "/var/lib/postgresql/data/pg.conf")
	s.clock.Add(time.Hour)
	rec := s.runNow(s.job("j2", "t1", 60, "db"))
	s.set.mu.Lock()
	s.set.jobs = nil
	s.set.mu.Unlock()
	if rec.Status != StatusOK {
		t.Fatalf("backup %+v", rec)
	}
	writeFile(t, conf, "v2", 0o644)
	s.clock.Add(time.Hour)
	return s, conf, rec.Run
}

func TestRestorePutsAMountedFileBack(t *testing.T) {
	s, conf, run := fileRestore(t)
	if _, err := s.m.StartRestore(context.Background(), RestoreRequest{Target: "t1", Run: run, Apps: []string{"db"}, Mode: RestoreInPlace}); err != nil {
		t.Fatal(err)
	}
	res := s.wait()
	if res.Status != StatusOK || read(t, conf) != "v1" {
		t.Fatalf("%q after %+v", read(t, conf), res)
	}
	noLeftovers(t, filepath.Dir(conf), s.pg)
}

func TestRestoreLeavesAFileThisServerCannotSee(t *testing.T) {
	s, conf, run := fileRestore(t)
	s.m.cfg.Sees = func(p string) bool { return p != conf }
	if _, err := s.m.StartRestore(context.Background(), RestoreRequest{Target: "t1", Run: run, Apps: []string{"db"}, Mode: RestoreInPlace}); err != nil {
		t.Fatal(err)
	}
	res := s.wait()
	if res.Status != StatusOK || read(t, conf) != "v2" || !strings.Contains(strings.Join(res.Apps[0].Warnings, "\n"), "pg.conf is outside") {
		t.Fatalf("%q after %+v", read(t, conf), res)
	}
}

func TestAFailedRestoreKeepsTheMountedFile(t *testing.T) {
	s, conf, run := fileRestore(t)
	s.run.loadErr = &proto.Error{Code: proto.CodeStream, Message: "bad dump"}
	if _, err := s.m.StartRestore(context.Background(), RestoreRequest{Target: "t1", Run: run, Apps: []string{"db"}, Mode: RestoreInPlace}); err != nil {
		t.Fatal(err)
	}
	res := s.wait()
	if res.Status == StatusOK || read(t, conf) != "v2" {
		t.Fatalf("%q after %+v", read(t, conf), res)
	}
	noLeftovers(t, filepath.Dir(conf), s.pg)
}

// A file inside a volume that only a dump stands in for is in no directory's
// snapshot, so it needs its own, and a restore must say it stays out.
func TestAFileInsideADumpedVolumeIsStored(t *testing.T) {
	s := newRestoreSetup(t)
	conf := filepath.Join(s.pg, "pg.conf")
	writeFile(t, conf, "v1", 0o644)
	s.mount("db", conf, "/etc/pg.conf")
	s.clock.Add(time.Hour)
	rec := s.runNow(s.job("j2", "t1", 60, "db"))
	s.set.mu.Lock()
	s.set.jobs = nil
	s.set.mu.Unlock()
	if got := stored(s.harness, "t1", rec.Run, "file-etc-pg.conf"); rec.Status != StatusOK || string(got["pg.conf"]) != "v1" {
		t.Fatalf("stored %v in %+v", got, rec)
	}
	s.clock.Add(time.Hour)
	if _, err := s.m.StartRestore(context.Background(), RestoreRequest{Target: "t1", Run: rec.Run, Apps: []string{"db"}, Mode: RestoreInPlace}); err != nil {
		t.Fatal(err)
	}
	res := s.wait()
	if res.Status != StatusOK || !strings.Contains(strings.Join(res.Apps[0].Warnings, "\n"), "/etc/pg.conf lies in the directory") {
		t.Fatalf("%+v", res)
	}
	noLeftovers(t, s.pg, filepath.Dir(s.pg))
}

func TestANewAppGetsTheMountedFile(t *testing.T) {
	s, conf, run := fileRestore(t)
	if _, err := s.m.StartRestore(context.Background(), RestoreRequest{Target: "t1", Run: run, Apps: []string{"db"}, Mode: RestoreNewApp}); err != nil {
		t.Fatal(err)
	}
	res := s.wait()
	dir := filepath.Join(s.base, "apps", "db-restored")
	if res.Status != StatusOK || read(t, filepath.Join(dir, "pg.conf")) != "v1" || read(t, conf) != "v2" {
		t.Fatalf("%q after %+v", read(t, filepath.Join(dir, "pg.conf")), res)
	}
	noLeftovers(t, dir)
}

// A run from before mounted files were stored leaves the file alone.
func TestRestoreOfAnOlderRunLeavesAMountedFile(t *testing.T) {
	s, conf, _ := fileRestore(t)
	if _, err := s.m.StartRestore(context.Background(), RestoreRequest{Target: "t1", Run: s.runID, Apps: []string{"db"}, Mode: RestoreInPlace}); err != nil {
		t.Fatal(err)
	}
	res := s.wait()
	if res.Status != StatusOK || read(t, conf) != "v2" || !strings.Contains(strings.Join(res.Apps[0].Warnings, "\n"), "pg.conf is not in the backup") {
		t.Fatalf("%q after %+v", read(t, conf), res)
	}
}

// A crash between two steps of a rollback runs it again from the phase
// last saved: the original must survive each of them.
func TestAFileRollbackCanRunAgain(t *testing.T) {
	for _, existed := range []bool{true, false} {
		dir := t.TempDir()
		p := filepath.Join(dir, "a.conf")
		if existed {
			writeFile(t, p, "original", 0o600)
		}
		v := &volumeJob{Path: p, Root: dir, Mode: modeReplace, File: true, Staging: ".odac-restore-x", Keep: ".odac-restore-x-keep"}
		if err := v.prepare(); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(v.staging(), "stored-name"), "restored", 0o600)
		if err := v.moveOut(); err != nil {
			t.Fatal(err)
		}
		if err := v.moveIn(); err != nil || read(t, p) != "restored" {
			t.Fatal(err, read(t, p))
		}
		v.Phase = volIn
		var saved []string
		save := func() error { saved = append(saved, v.Phase); return nil }
		if err := v.rollback(save); err != nil {
			t.Fatal(err)
		}
		for _, phase := range saved {
			again := *v
			again.Phase = phase
			if err := again.rollback(func() error { return nil }); err != nil {
				t.Fatal(err)
			}
		}
		if existed && read(t, p) != "original" {
			t.Fatalf("got %q", read(t, p))
		}
		if _, err := os.Lstat(p); !existed && !os.IsNotExist(err) {
			t.Fatal("a file that was not there is left")
		}
		noLeftovers(t, dir)
	}
}

// The names come from a journal on disk. Without them the paths they make are
// the app's own directory.
func TestAFileJobWithoutNamesRemovesNothing(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.conf")
	writeFile(t, p, "x", 0o600)
	v := &volumeJob{Path: p, Root: dir, Mode: modeReplace, File: true}
	if err := v.rollback(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := v.commit(); err != nil {
		t.Fatal(err)
	}
	if read(t, p) != "x" {
		t.Fatal("the app's directory was removed")
	}
}

// A run asked for right after an app started used to leave that app to a
// follow-up and was recorded as partial.
func TestARunWaitsForAStartedAppToSettle(t *testing.T) {
	h := newHarness(t)
	h.app("db")
	h.job("j1", "t1", 24*60, "db")
	h.m.state.update(func(d *stateData) {
		js := d.job("j1")
		js.Next, js.Manual = ms(h.clock.Now().Add(time.Hour)), ms(h.clock.Now())
	})
	h.m.DeployStarted("db")
	h.m.DeployEnded("db")
	h.clock.Add(20 * time.Second)
	next := h.m.schedule(context.Background())
	h.m.workers.Wait()
	if n := len(h.run.ops(proto.OpBackup)); n != 0 {
		t.Fatalf("%d backups before the app settled", n)
	}
	if want := h.clock.Now().Add(h.m.t.poll); next.After(want) {
		t.Fatalf("looks again at %s", next)
	}
	h.clock.Add(101 * time.Second)
	h.m.schedule(context.Background())
	h.m.workers.Wait()
	if rec := h.record(); rec.Status != StatusOK || rec.Trigger != triggerManual {
		t.Fatalf("record %+v", rec)
	}
}

// A run that settled but was postponed waits again for the next deploy.
func TestSettlingStartsOverAfterItEnded(t *testing.T) {
	h := newHarness(t)
	h.app("db")
	j := h.job("j1", "t1", 24*60, "db")
	h.m.DeployStarted("db")
	h.m.DeployEnded("db")
	if h.m.settleWait(j, h.clock.Now()).IsZero() {
		t.Fatal("did not wait for the first deploy")
	}
	h.clock.Add(10 * time.Minute)
	if u := h.m.settleWait(j, h.clock.Now()); !u.IsZero() {
		t.Fatalf("still waits until %s", u)
	}
	h.m.DeployStarted("db")
	h.m.DeployEnded("db")
	if h.m.settleWait(j, h.clock.Now()).IsZero() {
		t.Fatal("did not wait for the second deploy")
	}
}

// An app deployed over and over, or for long, does not hold the job back.
func TestSettlingDoesNotPostponeForever(t *testing.T) {
	h := newHarness(t)
	h.app("db")
	j := h.job("j1", "t1", 24*60, "db")
	h.m.DeployStarted("db")
	if u := h.m.settleWait(j, h.clock.Now()); !u.IsZero() {
		t.Fatal("a running deploy held the job back")
	}
	waited := 0
	for range 10 {
		h.m.DeployEnded("db")
		if h.m.settleWait(j, h.clock.Now()).IsZero() {
			break
		}
		waited++
		h.clock.Add(time.Minute)
		h.m.DeployStarted("db")
	}
	if waited != 4 {
		t.Fatalf("waited %d minutes", waited)
	}
	h.m.deployEnded["db"] = h.clock.Now().Add(-20 * time.Second)
	rec := h.runNow(j)
	if rec.Status != StatusDeferred || rec.Apps[0].Error != reasonDeployed {
		t.Fatalf("record %+v", rec)
	}
}

// A run from before the read-only mark left the names has it in the source's
// name. The volume is the same one, so its data must still find its way back.
func TestRestoreFindsAReadOnlyVolumeOfAnOlderRun(t *testing.T) {
	s := newRestoreSetup(t)
	dir := filepath.Join(s.base, "apps", "db", "assets")
	writeFile(t, filepath.Join(dir, "a.txt"), "v1", 0o644)
	s.mount("db", dir, "/srv/assets:ro")
	s.clock.Add(time.Hour)
	rec := s.runNow(s.job("j2", "t1", 60, "db"))
	s.set.mu.Lock()
	s.set.jobs = nil
	s.set.mu.Unlock()
	if rec.Status != StatusOK {
		t.Fatalf("backup %+v", rec)
	}
	writeFile(t, filepath.Join(dir, "a.txt"), "v2", 0o644)
	s.apps.mu.Lock()
	vols := s.apps.apps["db"].Volumes
	vols[len(vols)-1].Container = "/srv/assets"
	s.apps.mu.Unlock()
	s.clock.Add(time.Hour)
	if _, err := s.m.StartRestore(context.Background(), RestoreRequest{Target: "t1", Run: rec.Run, Apps: []string{"db"}, Mode: RestoreInPlace}); err != nil {
		t.Fatal(err)
	}
	res := s.wait()
	if res.Status != StatusOK || read(t, filepath.Join(dir, "a.txt")) != "v1" {
		t.Fatalf("%q after %+v", read(t, filepath.Join(dir, "a.txt")), res)
	}
	noLeftovers(t, dir)
}
