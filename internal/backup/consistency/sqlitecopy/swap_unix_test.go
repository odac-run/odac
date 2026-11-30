//go:build unix

package sqlitecopy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// The app writing the directory can swap a database for a symlink to
// another app's or for a FIFO: neither is opened as a database.
func TestCopyRefusesWhatTheAppCouldSwapIn(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(t.TempDir(), "other.db")
	create(t, other, "delete").Close()
	link := filepath.Join(dir, "app.db")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := Detect(link); ok {
		t.Fatal("a symlink to a database was detected as one")
	}
	if _, err := Copy(context.Background(), link, filepath.Join(dir, "copy"), time.Second); err == nil {
		t.Fatal("a database was copied through a symlink")
	}
	fifo := filepath.Join(dir, "fifo.db")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	done := make(chan bool, 1)
	go func() { _, ok, _ := Detect(fifo); done <- ok }()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("a FIFO was detected as a database")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Detect waits on a FIFO")
	}
	db := filepath.Join(dir, "wal.db")
	create(t, db, "delete").Close()
	if err := os.Symlink(other, db+"-wal"); err != nil {
		t.Fatal(err)
	}
	if _, err := Copy(context.Background(), db, filepath.Join(dir, "wal-copy"), time.Second); !errors.Is(err, ErrChanged) {
		t.Fatalf("a symlinked WAL beside the database: %v", err)
	}
}
