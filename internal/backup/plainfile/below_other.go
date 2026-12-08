//go:build !unix

package plainfile

import (
	"fmt"
	"os"
	"path/filepath"
)

// OpenBelow opens the regular file at rel below root for reading.
func OpenBelow(root, rel string) (*os.File, error) {
	if !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("plainfile: %s is not below %s", rel, root)
	}
	f, err := os.Open(filepath.Join(root, rel))
	if err != nil {
		return nil, err
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s: %w", f.Name(), ErrNotRegular)
	}
	return f, nil
}

// RemoveAllBelow removes rel below root and everything inside it.
func RemoveAllBelow(root, rel string) error {
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("plainfile: %s is not below %s", rel, root)
	}
	return os.RemoveAll(filepath.Join(root, rel))
}
