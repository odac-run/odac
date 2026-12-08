//go:build !unix

package backup

import (
	"errors"
	"os"
)

// pinnedDir has no implementation without openat; moves that need one
// are refused.
type pinnedDir struct{}

var errNoPinned = errors.New("backup: pinned directory moves are not supported on this platform")

func openPinned(trusted, p string) (*pinnedDir, error)                      { return nil, errNoPinned }
func makePinned(trusted, p string, perm os.FileMode) (*pinnedDir, error)    { return nil, errNoPinned }
func (d *pinnedDir) make(name string, perm os.FileMode) (*pinnedDir, error) { return nil, errNoPinned }
func (d *pinnedDir) sub(name string) (*pinnedDir, error)                    { return nil, errNoPinned }
func (d *pinnedDir) names() ([]string, error)                               { return nil, errNoPinned }
func (d *pinnedDir) isDir(name string) bool                                 { return false }
func (d *pinnedDir) moveTo(name string, dst *pinnedDir) error               { return errNoPinned }
func (d *pinnedDir) chownLike(like *pinnedDir)                              {}
func (d *pinnedDir) Close() error                                           { return nil }
