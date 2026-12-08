//go:build unix

package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// pinnedDir is a directory held open, reached from a trusted root without
// following a symlink at any step. Moves inside a volume a running
// container can write go through it, since that container can swap any
// element for a symlink between a path check and the move.
type pinnedDir struct{ f *os.File }

const pinnedFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// openPinned opens p, which must be trusted itself or below trusted.
func openPinned(trusted, p string) (*pinnedDir, error) { return walkPinned(trusted, p, 0) }

// makePinned is openPinned that makes each missing directory on the way
// with perm.
func makePinned(trusted, p string, perm os.FileMode) (*pinnedDir, error) {
	return walkPinned(trusted, p, perm)
}

func walkPinned(trusted, p string, perm os.FileMode) (*pinnedDir, error) {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p || !within(p, trusted) {
		return nil, fmt.Errorf("backup: %s is not below %s", p, trusted)
	}
	fd, err := unix.Open(trusted, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: trusted, Err: err}
	}
	d := &pinnedDir{f: os.NewFile(uintptr(fd), trusted)}
	rel, _ := filepath.Rel(trusted, p)
	if rel == "." {
		return d, nil
	}
	for _, name := range strings.Split(rel, string(filepath.Separator)) {
		open := d.sub
		if perm != 0 {
			open = func(name string) (*pinnedDir, error) { return d.make(name, perm) }
		}
		next, err := open(name)
		d.Close()
		if err != nil {
			return nil, err
		}
		d = next
	}
	return d, nil
}

// sub opens the directory name inside d, refusing a symlink.
func (d *pinnedDir) sub(name string) (*pinnedDir, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') {
		return nil, fmt.Errorf("backup: invalid entry name %q", name)
	}
	fd, err := unix.Openat(int(d.f.Fd()), name, pinnedFlags, 0)
	path := filepath.Join(d.f.Name(), name)
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return nil, fmt.Errorf("%w: %s", ErrUnsafePath, path)
	}
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return &pinnedDir{f: os.NewFile(uintptr(fd), path)}, nil
}

// make opens the directory name inside d, making it with perm first when
// it is missing.
func (d *pinnedDir) make(name string, perm os.FileMode) (*pinnedDir, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') {
		return nil, fmt.Errorf("backup: invalid entry name %q", name)
	}
	if err := unix.Mkdirat(int(d.f.Fd()), name, uint32(perm.Perm())); err != nil && !errors.Is(err, unix.EEXIST) {
		return nil, &os.PathError{Op: "mkdir", Path: filepath.Join(d.f.Name(), name), Err: err}
	}
	return d.sub(name)
}

// names lists d's entries.
func (d *pinnedDir) names() ([]string, error) { return d.f.Readdirnames(-1) }

// isDir reports whether name inside d is a directory, not following a
// symlink.
func (d *pinnedDir) isDir(name string) bool {
	var st unix.Stat_t
	return unix.Fstatat(int(d.f.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR
}

// moveTo renames name inside d to the same name inside dst.
func (d *pinnedDir) moveTo(name string, dst *pinnedDir) error {
	if err := unix.Renameat(int(d.f.Fd()), name, int(dst.f.Fd()), name); err != nil {
		return &os.LinkError{Op: "rename", Old: filepath.Join(d.f.Name(), name), New: filepath.Join(dst.f.Name(), name), Err: err}
	}
	return nil
}

// chownLike gives d the owner of like, as a root process.
func (d *pinnedDir) chownLike(like *pinnedDir) {
	if os.Geteuid() != 0 {
		return
	}
	if st, err := like.f.Stat(); err == nil {
		if uid, gid, ok := ownerOf(st); ok {
			d.f.Chown(uid, gid)
		}
	}
}

// Close releases d.
func (d *pinnedDir) Close() error { return d.f.Close() }
