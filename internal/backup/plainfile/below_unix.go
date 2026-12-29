//go:build unix

package plainfile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// OpenBelow opens the regular file at rel below root for reading, each
// element reached from the one before it without following a symlink, so a
// directory swapped for one between a check and the open cannot redirect the
// read. root itself is trusted.
func OpenBelow(root, rel string) (*os.File, error) {
	clean, err := below(root, rel)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: root, Err: err}
	}
	parts := strings.Split(clean, string(filepath.Separator))
	for i, name := range parts {
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		if i < len(parts)-1 {
			flags |= unix.O_DIRECTORY
		} else {
			flags |= unix.O_NONBLOCK
		}
		next, err := unix.Openat(fd, name, flags, 0)
		unix.Close(fd)
		if err != nil {
			p := filepath.Join(root, filepath.Join(parts[:i+1]...))
			if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
				return nil, fmt.Errorf("plainfile: %s: %w", p, ErrNotRegular)
			}
			return nil, &os.PathError{Op: "open", Path: p, Err: err}
		}
		fd = next
	}
	f := os.NewFile(uintptr(fd), filepath.Join(root, rel))
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s: %w", f.Name(), ErrNotRegular)
	}
	return f, nil
}

// RemoveAllBelow removes rel below root and everything inside it, reaching
// it from root without following a symlink at any step and removing a
// symlink inside it as a link. A running container writes the tree: with a
// path, it could swap a directory on the way for a symlink to the host
// between a check and the removal. A missing rel is no error.
func RemoveAllBelow(root, rel string) error {
	clean, err := below(root, rel)
	if err != nil {
		return err
	}
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: root, Err: err}
	}
	parts := strings.Split(clean, string(filepath.Separator))
	for i, name := range parts[:len(parts)-1] {
		next, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(fd)
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		if err != nil {
			p := filepath.Join(root, filepath.Join(parts[:i+1]...))
			if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
				return fmt.Errorf("plainfile: %s: %w", p, ErrNotRegular)
			}
			return &os.PathError{Op: "open", Path: p, Err: err}
		}
		fd = next
	}
	defer unix.Close(fd)
	return removeAt(fd, parts[len(parts)-1], filepath.Join(root, clean), 0)
}

// removeAt removes name inside the directory dirfd, descending only through
// directories opened with O_NOFOLLOW, at most maxRemoveDepth levels, and
// reading each directory in batches so a huge one cannot balloon memory.
func removeAt(dirfd int, name, path string, depth int) error {
	err := unix.Unlinkat(dirfd, name, 0)
	if err == nil || errors.Is(err, unix.ENOENT) {
		return nil
	}
	if !errors.Is(err, unix.EISDIR) && !errors.Is(err, unix.EPERM) {
		return &os.PathError{Op: "unlinkat", Path: path, Err: err}
	}
	if depth >= maxRemoveDepth {
		return fmt.Errorf("plainfile: %s is more than %d directories deep", path, maxRemoveDepth)
	}
	// A writer may add entries while the directory is emptied.
	for range 3 {
		if err := emptyDir(dirfd, name, path, depth); err != nil {
			return err
		}
		err = unix.Unlinkat(dirfd, name, unix.AT_REMOVEDIR)
		if err == nil || errors.Is(err, unix.ENOENT) {
			return nil
		}
		if !errors.Is(err, unix.ENOTEMPTY) && !errors.Is(err, unix.EEXIST) {
			return &os.PathError{Op: "unlinkat", Path: path, Err: err}
		}
	}
	return &os.PathError{Op: "unlinkat", Path: path, Err: unix.ENOTEMPTY}
}

// emptyDir removes every entry of the directory name inside dirfd. It reads
// one batch, removes it and closes the directory before reading the next
// from a fresh open, as os.RemoveAll does: on file systems whose directory
// offsets shift when entries go (APFS, NFS, some FUSE ones), reading on
// through a stream the removals changed skips entries (Go issue #20841).
// A full batch was removed in full, so every reopen makes progress;
// maxRemoveBatches bounds a writer that keeps adding entries.
func emptyDir(dirfd int, name, path string, depth int) error {
	for range maxRemoveBatches {
		fd, err := unix.Openat(dirfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		if err != nil {
			return &os.PathError{Op: "open", Path: path, Err: err}
		}
		d := os.NewFile(uintptr(fd), path)
		names, rerr := d.Readdirnames(removeBatch)
		for _, n := range names {
			if err := removeAt(fd, n, filepath.Join(path, n), depth+1); err != nil {
				d.Close()
				return err
			}
		}
		d.Close()
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return rerr
		}
		if len(names) < removeBatch {
			return nil
		}
	}
	return fmt.Errorf("plainfile: %s still fills more than %d batches of %d entries", path, maxRemoveBatches, removeBatch)
}
