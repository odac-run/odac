//go:build !unix

// Package filelock holds the advisory file locks that order ODAC's processes on shared
// files. This platform has no flock.
package filelock

import (
	"errors"
	"os"
)

// Lock is a no-op: these platforms run no update overlap, so a caller's in-process mutex
// is the only order it needs.
func Lock(string) (func(), error) { return func() {}, nil }

// Try fails: without flock nobody can tell a live process's file from a dead one's.
func Try(*os.File) (bool, error) { return false, errors.ErrUnsupported }
