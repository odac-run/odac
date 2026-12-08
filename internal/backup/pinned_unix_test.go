//go:build unix

package backup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenPinnedRefusesASymlinkOnTheWay(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "vol", "store"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "vol", "store", "abc")); err != nil {
		t.Fatal(err)
	}
	if _, err := openPinned(root, filepath.Join(root, "vol", "store", "abc")); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("walk through a symlink: %v", err)
	}
	store, err := openPinned(root, filepath.Join(root, "vol", "store"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.sub("abc"); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("sub of a symlink: %v", err)
	}
	if _, err := openPinned(root, outside); err == nil {
		t.Fatal("a path outside the trusted root was opened")
	}
}

func TestPinnedMoveStaysInsideTheHeldDirectories(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := filepath.Join(root, "staging", "store", "abc", "uuid")
	dst := filepath.Join(root, "data", "detached")
	for _, d := range []string{filepath.Join(src, "all_1_1_0"), dst} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	secret := t.TempDir()
	if err := os.WriteFile(filepath.Join(secret, "backup.json"), []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	s, err := openPinned(root, src)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d, err := openPinned(root, dst)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if !s.isDir("all_1_1_0") || s.isDir("link") {
		t.Fatal("isDir followed a symlink or missed a directory")
	}
	// The source directory is swapped for a symlink after it was opened:
	// the move still happens in the directory held, not the new target.
	if err := os.Rename(src, src+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, src); err != nil {
		t.Fatal(err)
	}
	if err := s.moveTo("all_1_1_0", d); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "all_1_1_0")); err != nil {
		t.Fatalf("part not moved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(secret, "backup.json")); err != nil {
		t.Fatalf("file behind the symlink was touched: %v", err)
	}
}

func TestReadDefinitionFileRefusesASymlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	if err := os.WriteFile(real, []byte(`{"name":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, definitionFile)
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readDefinitionFile(link); err == nil {
		t.Fatal("a symlinked definition was read")
	}
	if def, err := readDefinitionFile(real); err != nil || def["name"] != "x" {
		t.Fatalf("regular definition: %v %v", def, err)
	}
}

// TestMakePinnedRefusesASymlinkOnTheWay: ClickHouse's table directory was
// made by path, so a symlink swapped in between the check and the mkdir
// made directories on the host.
func TestMakePinnedRefusesASymlinkOnTheWay(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(root, "store"), 0o700)
	os.Symlink(outside, filepath.Join(root, "store", "abc"))
	if d, err := makePinned(root, filepath.Join(root, "store", "abc", "uuid"), 0o750); err == nil {
		d.Close()
		t.Fatal("made a directory through a symlink")
	}
	if _, err := os.Lstat(filepath.Join(outside, "uuid")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory made outside: %v", err)
	}
	d, err := makePinned(root, filepath.Join(root, "store", "def", "uuid"), 0o750)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	det, err := d.make("detached", 0o750)
	if err != nil {
		t.Fatal(err)
	}
	det.Close()
	if st, err := os.Lstat(filepath.Join(root, "store", "def", "uuid", "detached")); err != nil || !st.IsDir() {
		t.Fatalf("detached: %v", err)
	}
}
