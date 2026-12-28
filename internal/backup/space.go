package backup

import "odac/internal/diskspace"

// freeBytes reports the bytes free to this process on the file system
// holding dir.
func freeBytes(dir string) (int64, bool) {
	free, _, ok := diskspace.Of(dir)
	return diskspace.Signed(free), ok
}

// diskSpace reports the bytes free to this process and the size of the
// file system holding dir.
func diskSpace(dir string) (free, total int64, ok bool) {
	f, t, ok := diskspace.Of(dir)
	return diskspace.Signed(f), diskspace.Signed(t), ok
}
