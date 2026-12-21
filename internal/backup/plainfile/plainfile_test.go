//go:build unix

package plainfile

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
)

func TestReadSmallReadsOnlyASmallRegularFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "server.json")
	os.WriteFile(file, []byte("{}"), 0o600)
	if raw, err := ReadSmall(file, 8); err != nil || string(raw) != "{}" {
		t.Fatalf("regular file: %q %v", raw, err)
	}
	if _, err := ReadSmall(file, 1); err == nil {
		t.Fatal("a file over the limit was read")
	}
	link := filepath.Join(dir, "link")
	os.Symlink(file, link)
	if _, err := ReadSmall(link, 8); err == nil {
		t.Fatal("a symlink was followed")
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	// Without O_NONBLOCK this open waits for a writer forever.
	if _, err := ReadSmall(fifo, 8); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("fifo: %v", err)
	}
	if _, err := ReadSmall(filepath.Join(dir, "none"), 8); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
}

// TestRemoveAllBelowNeverFollowsASymlink: a container that swaps a
// directory of the tree for a symlink must not point the removal at the
// host.
func TestRemoveAllBelowNeverFollowsASymlink(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(outside, "keep"), []byte("x"), 0o600)
	os.MkdirAll(filepath.Join(root, "staging", "store", "a"), 0o700)
	os.WriteFile(filepath.Join(root, "staging", "store", "a", "f"), []byte("x"), 0o600)
	os.Symlink(outside, filepath.Join(root, "staging", "store", "link"))
	os.Symlink(outside, filepath.Join(root, "via"))
	if err := RemoveAllBelow(root, "via/keep"); err == nil {
		t.Error("a removal through a symlinked directory passed")
	}
	if err := RemoveAllBelow(root, "staging"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, "staging")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("staging stayed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Errorf("the removal reached through the symlink: %v", err)
	}
	if err := RemoveAllBelow(root, "missing/dir"); err != nil {
		t.Errorf("a missing path: %v", err)
	}
	if err := RemoveAllBelow(root, "../x"); err == nil {
		t.Error("a path above the root passed")
	}
}

func TestRemoveAllBelowRefusesTheRootItself(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "keep"), []byte("x"), 0o600)
	for _, rel := range []string{".", "./", "a/..", ""} {
		if err := RemoveAllBelow(root, rel); err == nil {
			t.Errorf("%q passed", rel)
		}
		if _, err := OpenBelow(root, rel); err == nil {
			t.Errorf("open %q passed", rel)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "keep")); err != nil {
		t.Errorf("the root was emptied: %v", err)
	}
}

func TestRemoveAllBelowBoundsDepthAndReadsLargeDirectories(t *testing.T) {
	root := t.TempDir()
	wide := filepath.Join(root, "wide")
	// An exact multiple of the batch ends on a full batch and an empty reopen.
	for _, n := range []int{3000, 2 * removeBatch} {
		os.MkdirAll(filepath.Join(wide, "sub"), 0o700)
		for i := range n {
			os.WriteFile(filepath.Join(wide, strconv.Itoa(i)), nil, 0o600)
		}
		if err := RemoveAllBelow(root, "wide"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(wide); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("wide (%d entries) stayed: %v", n, err)
		}
	}

	p := root
	for range maxRemoveDepth + 2 {
		p = filepath.Join(p, "d")
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveAllBelow(root, "d"); err == nil {
		t.Error("a tree deeper than the limit was removed")
	}
}
