//go:build unix

package backup

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// ownerOf is the owner of a directory, which a file the restore writes
// into it takes, so that a database running as its own user can read it.
func ownerOf(fi os.FileInfo) (uid, gid int, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}

// sameDevice reports whether a and b are on one file system, so that a
// rename between them works.
func sameDevice(a, b string) bool {
	var sa, sb unix.Stat_t
	if unix.Stat(a, &sa) != nil || unix.Stat(b, &sb) != nil {
		return false
	}
	return sa.Dev == sb.Dev
}
