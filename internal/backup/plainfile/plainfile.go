// Package plainfile reads files in directories someone else can write: an
// app's volume, or a target another server shares. Such a party can put a
// symlink there to redirect the read, or a FIFO to hold it forever.
package plainfile

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
)

// ErrNotRegular is a file that is a FIFO, a device or a directory.
var ErrNotRegular = errors.New("not a regular file")

// ReadSmall returns the contents of the regular file at path, refusing a
// symlink, any other kind of file and one larger than max bytes.
func ReadSmall(path string, max int64) ([]byte, error) {
	f, err := Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), ErrNotRegular)
	}
	raw, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > max {
		return nil, fmt.Errorf("%s is larger than %d bytes", filepath.Base(path), max)
	}
	return raw, nil
}
