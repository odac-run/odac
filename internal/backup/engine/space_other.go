//go:build !unix

package engine

import "errors"

// SameFileSystem cannot tell on this platform.
func SameFileSystem(a, b string) (bool, error) {
	return false, errors.ErrUnsupported
}
