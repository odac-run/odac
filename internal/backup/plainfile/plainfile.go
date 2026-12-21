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

// maxRemoveDepth bounds how deep RemoveAllBelow descends. Each level holds a
// descriptor open, and the tree is written by a container that may be
// hostile; ClickHouse's shadow and staging trees are about six levels deep.
const maxRemoveDepth = 128

// removeBatch is how many entries RemoveAllBelow reads from a directory at a
// time, so a huge directory cannot balloon memory.
const removeBatch = 1024

// maxRemoveBatches bounds how many batches RemoveAllBelow removes from one
// directory in one pass (about 16 million entries), so a container that
// keeps creating entries cannot hold the removal forever.
const maxRemoveBatches = 1 << 14

// below returns rel cleaned when it names an entry strictly below root.
// filepath.IsLocal accepts ".", "./" and "a/..", which name root itself.
func below(root, rel string) (string, error) {
	clean := filepath.Clean(rel)
	if !filepath.IsLocal(rel) || clean == "." {
		return "", fmt.Errorf("plainfile: %s is not below %s", rel, root)
	}
	return clean, nil
}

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
