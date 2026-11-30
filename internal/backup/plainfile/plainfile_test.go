//go:build unix

package plainfile

import (
	"errors"
	"os"
	"path/filepath"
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
