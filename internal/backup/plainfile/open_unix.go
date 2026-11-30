//go:build unix

package plainfile

import (
	"os"
	"syscall"
)

// Open opens path for reading without following a symlink and without
// waiting on a FIFO.
func Open(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
