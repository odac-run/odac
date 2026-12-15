//go:build !unix

package plainfile

import (
	"fmt"
	"os"
	"path/filepath"
)

// OpenBelow opens the regular file at rel below root for reading.
func OpenBelow(root, rel string) (*os.File, error) {
	clean, err := below(root, rel)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(root, clean))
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
	clean, err := below(root, rel)
	if err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(root, clean))
}
