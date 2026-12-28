//go:build linux || darwin

// Package diskspace measures file systems. Callers treat ok=false as unknown,
// never as a full or an empty disk.
package diskspace

import (
	"math/bits"

	"golang.org/x/sys/unix"
)

// Of reports the available (to a non-root writer, like `df`) and total bytes
// of the filesystem holding path; ok is false when path cannot be stat'ed or
// the filesystem reports sizes that make no sense.
func Of(path string) (free, total uint64, ok bool) {
	var st unix.Statfs_t
	if unix.Statfs(path, &st) != nil {
		return 0, 0, false
	}
	return measure(uint64(st.Bavail), uint64(st.Blocks), blockSize(&st))
}

func measure(avail, blocks uint64, size int64) (free, total uint64, ok bool) {
	if size <= 0 {
		return 0, 0, false
	}
	over, free := bits.Mul64(avail, uint64(size))
	overTotal, total := bits.Mul64(blocks, uint64(size))
	if over != 0 || overTotal != 0 {
		return 0, 0, false
	}
	return free, total, true
}
