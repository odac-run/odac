//go:build unix

package filelock

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTryReportsAHeldLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	a, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := Try(a); !ok || err != nil {
		t.Fatalf("free lock: %v, %v", ok, err)
	}
	b, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if ok, err := Try(b); ok || err != nil {
		t.Fatalf("held lock: %v, %v", ok, err)
	}
	a.Close()
	if ok, err := Try(b); !ok || err != nil {
		t.Fatalf("lock of a closed file: %v, %v", ok, err)
	}
}

func TestLockWaitsForItsRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lock")
	release, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan func(), 1)
	go func() {
		r, err := Lock(path)
		if err != nil {
			t.Error(err)
		}
		got <- r
	}()
	select {
	case <-got:
		t.Fatal("the second lock did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case r := <-got:
		r()
	case <-time.After(5 * time.Second):
		t.Fatal("the second lock never came")
	}
}
