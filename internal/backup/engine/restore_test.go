package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kopia/kopia/snapshot/restore"
)

func TestRestoreGuardKeepsEntriesInside(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	os.Mkdir(filepath.Join(dir, "real"), 0o700)
	os.Symlink(outside, filepath.Join(dir, "link"))
	os.WriteFile(filepath.Join(dir, "real", "done"), nil, 0o600)
	g := &guardedOutput{FilesystemOutput: &restore.FilesystemOutput{TargetPath: dir}}
	for rel, leaf := range map[string]bool{"": true, "real": false, "real/new": true, "new": true} {
		if err := g.check(rel, leaf); err != nil {
			t.Errorf("%q: %v", rel, err)
		}
	}
	for _, rel := range []string{"..", "../x", "real/../../x", "/etc/passwd", "link/passwd", "real//x", "real/done", "link", "missing/x"} {
		if err := g.check(rel, true); !errors.Is(err, ErrUnsafeEntry) {
			t.Errorf("%q passed the guard: %v", rel, err)
		}
	}
}

func TestRestoreGuardClaimsEachPathOnce(t *testing.T) {
	dir := t.TempDir()
	g := &guardedOutput{FilesystemOutput: &restore.FilesystemOutput{TargetPath: dir}}
	if err := g.check("foo", true); err != nil {
		t.Fatal(err)
	}
	// The first entry has not been written yet: the second of the same
	// name still finds nothing on disk.
	if err := g.check("foo", true); !errors.Is(err, ErrUnsafeEntry) {
		t.Fatalf("a name restored twice in parallel passed: %v", err)
	}
	os.Symlink(t.TempDir(), filepath.Join(dir, "link"))
	if err := g.FinishDirectory(context.Background(), "link", nil); !errors.Is(err, ErrUnsafeEntry) {
		t.Fatalf("attributes set through a symlink: %v", err)
	}
}

func TestEmptyOrAbsent(t *testing.T) {
	dir := t.TempDir()
	if err := emptyOrAbsent(filepath.Join(dir, "none")); err != nil {
		t.Fatal(err)
	}
	if err := emptyOrAbsent(dir); err != nil {
		t.Fatal(err)
	}
	full := t.TempDir()
	os.WriteFile(filepath.Join(full, "x"), nil, 0o600)
	os.Symlink(full, filepath.Join(dir, "link"))
	if err := emptyOrAbsent(filepath.Join(dir, "link")); !errors.Is(err, ErrTargetNotEmpty) {
		t.Fatalf("a symlinked target: %v", err)
	}
}
