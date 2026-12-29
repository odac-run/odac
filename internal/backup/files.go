package backup

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"odac/internal/backup/consistency"
	"odac/internal/backup/plainfile"
)

// A volume can be one file (a config file mounted over the image's own).
// The helper mounts and stores directories, so such a file is copied into
// a directory of its own in the run's work directory and stored from
// there, under a source name that tells a restore it is a file.

// maxMountedFile bounds the copy: it lies on ODAC's disk for as long as
// the run takes.
const maxMountedFile = 64 << 20

// warnFile is a mounted file that is not in the backup.
const warnFile = "file_not_stored"

// runDir holds what a run writes for its helpers to read: the apps'
// definitions, and under filesDir the files mounted into them.
func (m *Manager) runDir(run string) string {
	return filepath.Join(m.cfg.BaseDir, "backup", "definitions", run)
}

// dropWork removes a run's work directory. A helper handed over still reads
// it; the server that follows it removes the directory after its result.
func (m *Manager) dropWork(run string) {
	if !m.isReleased() {
		os.RemoveAll(m.runDir(run))
	}
}

// filesDir cannot be an app's name, which starts with a letter or digit.
const filesDir = ".files"

// mountedFile reports whether host is a regular file this server sees as
// its engine does.
func (m *Manager) mountedFile(host string) bool {
	if m.cfg.Sees != nil && !m.cfg.Sees(host) {
		return false
	}
	st, err := os.Lstat(host)
	return err == nil && st.Mode().IsRegular()
}

// splitFiles takes the volumes that are single files out of app, so its
// plan is made of directories alone.
func (m *Manager) splitFiles(app *consistency.App) []consistency.Volume {
	var files, rest []consistency.Volume
	for _, v := range app.Volumes {
		if m.mountedFile(v.Host) {
			files = append(files, v)
		} else {
			rest = append(rest, v)
		}
	}
	app.Volumes = rest
	return files
}

// outsideDirs drops the files that lie in a directory the plan stores: its
// snapshot has them. Being inside a volume is not enough, since a volume a dump
// stands in for is not read.
func outsideDirs(files []consistency.Volume, dirs []consistency.Dir) []consistency.Volume {
	return slices.DeleteFunc(files, func(f consistency.Volume) bool {
		return slices.ContainsFunc(dirs, func(d consistency.Dir) bool {
			return within(filepath.Clean(f.Host), filepath.Clean(d.Path))
		})
	})
}

// planFiles copies an app's mounted files and adds them to its plan.
func (m *Manager) planFiles(run string, plan *consistency.Plan, files []consistency.Volume) {
	for _, v := range files {
		name := consistency.FileName(v.Container)
		dir := filepath.Join(m.runDir(run), filesDir, plan.App, name)
		level, err := copyMounted(m.appsDir(), v.Host, dir)
		if err != nil {
			plan.Warnings = append(plan.Warnings, consistency.Warning{Code: warnFile,
				Message: fmt.Sprintf("%s is not in the backup: %s", strings.TrimSuffix(v.Container, ":ro"), err.Error())})
			continue
		}
		plan.Dirs = append(plan.Dirs, consistency.Dir{Name: name, Path: dir, Container: v.Container, Consistency: level})
	}
}

func (m *Manager) appsDir() string {
	if m.cfg.Control == nil {
		return ""
	}
	return m.cfg.Control.AppsDir()
}

// openMounted opens the regular file at p. Below apps every directory on the way
// may be one an app can write, so none is followed as a symlink: it would send
// this root process to a file of the server. Elsewhere the operator chose the
// path, and only the file itself is checked.
func openMounted(apps, p string) (*os.File, error) {
	p = filepath.Clean(p)
	if apps != "" {
		if apps = filepath.Clean(apps); within(p, apps) && p != apps {
			rel, err := filepath.Rel(apps, p)
			if err != nil {
				return nil, err
			}
			return plainfile.OpenBelow(apps, rel)
		}
	}
	f, err := plainfile.Open(p)
	if err != nil {
		return nil, err
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, errors.Join(err, plainfile.ErrNotRegular)
	}
	return f, nil
}

// copyMounted copies the file at src into dir, which it makes, with its
// owner, mode and time. The level says whether the file stayed the same
// while it was read; one that never does is stored as it was read. apps is
// the apps directory, see openMounted.
func copyMounted(apps, src, dir string) (string, error) {
	// A run that continues after a deploy uses its directory again.
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, filepath.Base(src))
	for range 3 {
		same, err := copyOnce(apps, src, dst)
		if err != nil {
			os.RemoveAll(dir)
			return "", err
		}
		if same {
			return consistency.Consistent, nil
		}
	}
	return consistency.Live, nil
}

func copyOnce(apps, src, dst string) (same bool, err error) {
	in, err := openMounted(apps, src)
	if err != nil {
		return false, err
	}
	defer in.Close()
	before, err := in.Stat()
	if err != nil {
		return false, err
	}
	if before.Size() > maxMountedFile {
		return false, fmt.Errorf("it is larger than %d MiB; mount its directory instead", maxMountedFile>>20)
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return false, err
	}
	n, err := io.Copy(out, io.LimitReader(in, maxMountedFile+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return false, err
	}
	if n > maxMountedFile {
		return false, fmt.Errorf("it is larger than %d MiB; mount its directory instead", maxMountedFile>>20)
	}
	after, err := in.Stat()
	if err != nil {
		return false, err
	}
	// The owner first: a change of owner clears setuid bits.
	if uid, gid, ok := ownerOf(before); ok && os.Geteuid() == 0 {
		if err := os.Lchown(dst, uid, gid); err != nil {
			return false, err
		}
	}
	if err := os.Chmod(dst, before.Mode()); err != nil {
		return false, err
	}
	if err := os.Chtimes(dst, before.ModTime(), before.ModTime()); err != nil {
		return false, err
	}
	return n == before.Size() && after.Size() == before.Size() && after.ModTime().Equal(before.ModTime()), nil
}

// The file side of a volumeJob: Path is the file, and what the restore
// stages and keeps lies next to it, so the swap is a rename.

// checkFile refuses a destination reached through a symlink or that is
// anything but a regular file; one that is missing is fine.
func (v *volumeJob) checkFile() error {
	if err := checkPath(v.Root, filepath.Dir(v.Path)); err != nil {
		return err
	}
	st, err := os.Lstat(v.Path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	case st.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("%w: %s", ErrUnsafePath, v.Path)
	case !st.Mode().IsRegular():
		return fmt.Errorf("backup: restore destination %s is not a regular file", v.Path)
	}
	return nil
}

func (v *volumeJob) prepareFile() error {
	if err := ensureDir(v.Root, filepath.Dir(v.Path), 0o755); err != nil {
		return err
	}
	if err := v.checkFile(); err != nil {
		return err
	}
	return os.Mkdir(v.staging(), 0o700)
}

// moveOutFile sets the original aside; there may be none.
func (v *volumeJob) moveOutFile() error {
	if err := v.checkFile(); err != nil {
		return err
	}
	if err := os.Rename(v.Path, v.keep()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// moveInFile puts the one file the snapshot holds in place. The name it
// was stored under is the original host file's, not always this one's.
func (v *volumeJob) moveInFile() error {
	if err := v.checkFile(); err != nil {
		return err
	}
	names, err := entries(v.staging())
	if err != nil {
		return err
	}
	if len(names) != 1 {
		return fmt.Errorf("backup: the snapshot of %s holds %d files", v.Path, len(names))
	}
	src := filepath.Join(v.staging(), names[0])
	if st, err := os.Lstat(src); err != nil {
		return err
	} else if !st.Mode().IsRegular() {
		return fmt.Errorf("backup: the snapshot of %s does not hold a regular file", v.Path)
	}
	if err := os.Rename(src, v.Path); err != nil {
		return err
	}
	return os.Remove(v.staging())
}

// rollbackFile is rollback for a file, in the same recorded steps: once
// the original is back, a second rollback must not take it for the
// restore's file.
func (v *volumeJob) rollbackFile(save func() error) error {
	if err := v.checkFile(); err != nil {
		return err
	}
	if v.Phase == volIn {
		if err := os.Remove(v.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		v.Phase = volOut
		if err := save(); err != nil {
			return err
		}
	}
	if v.Phase == volOut {
		if v.Keep == "" {
			return fmt.Errorf("backup: the journal does not say where the original of %s is", v.Path)
		}
		if err := os.Rename(v.keep(), v.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		v.Phase = ""
		if err := save(); err != nil {
			return err
		}
	}
	return v.dropFileWork(false)
}

func (v *volumeJob) commitFile() error {
	if err := v.checkFile(); err != nil {
		return err
	}
	return v.dropFileWork(true)
}

// dropFileWork removes the staging directory, and with keep the original set
// aside. Without its name in the journal either path is the directory the file
// lies in, which is the app's.
func (v *volumeJob) dropFileWork(keep bool) error {
	var err error
	if keep && v.Keep != "" {
		err = os.RemoveAll(v.keep())
	}
	if v.Staging != "" {
		err = errors.Join(err, os.RemoveAll(v.staging()))
	}
	return err
}
