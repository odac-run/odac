//go:build linux || darwin

// Package diskspace measures file systems. Callers treat ok=false as unknown,
// never as a full or an empty disk.
package diskspace

import "golang.org/x/sys/unix"

// Of reports the available (to a non-root writer, like `df`) and total bytes
// of the filesystem holding path; ok is false when path cannot be stat'ed.
func Of(path string) (free, total uint64, ok bool) {
	var st unix.Statfs_t
	if unix.Statfs(path, &st) != nil {
		return 0, 0, false
	}
	bs := uint64(st.Bsize)
	return uint64(st.Bavail) * bs, uint64(st.Blocks) * bs, true
}
