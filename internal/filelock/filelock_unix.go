//go:build unix

// Package filelock holds the advisory file locks that order ODAC's processes on shared
// files: two servers run side by side during an update, and every data-plane process
// writes into the same state directory.
package filelock

import (
	"errors"
	"os"
	"syscall"
)

// Lock takes an exclusive lock on path (created if missing), waiting for it, and returns
// its release.
func Lock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := flock(f, syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// Try takes an exclusive lock on f without waiting and reports whether it got it. The lock
// belongs to the open file, so it ends when f and every duplicate of its descriptor are
// closed, which the kernel does for a process that dies.
func Try(f *os.File) (bool, error) {
	err := flock(f, syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

func flock(f *os.File, how int) error {
	for {
		if err := syscall.Flock(int(f.Fd()), how); err != syscall.EINTR {
			return err
		}
	}
}
