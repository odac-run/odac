//go:build unix

package engine

import "golang.org/x/sys/unix"

// SameFileSystem reports whether a and b live on one file system, which a
// bind mount keeps visible inside a container: a target on the disk that
// holds the data it protects survives a mistaken delete and nothing else.
func SameFileSystem(a, b string) (bool, error) {
	var sa, sb unix.Stat_t
	if err := unix.Stat(a, &sa); err != nil {
		return false, err
	}
	if err := unix.Stat(b, &sb); err != nil {
		return false, err
	}
	return sa.Dev == sb.Dev, nil
}
