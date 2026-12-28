package diskspace

import "golang.org/x/sys/unix"

// blockSize is the unit of the block counts. That is the fragment size; Bsize is
// the preferred transfer size, which network and FUSE filesystems set higher.
func blockSize(st *unix.Statfs_t) int64 {
	if st.Frsize > 0 {
		return int64(st.Frsize)
	}
	return int64(st.Bsize)
}
