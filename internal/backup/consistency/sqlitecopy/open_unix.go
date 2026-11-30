//go:build unix

package sqlitecopy

import (
	"os"
	"syscall"
)

// openPlain opens path without following a symlink and without waiting
// on a FIFO, which the app writing the directory could put there.
func openPlain(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
