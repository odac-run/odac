// Package reporttest lets the tests of other packages see what they report.
package reporttest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"odac/internal/report"
)

// Log is what the test's process reported.
type Log struct {
	t   *testing.T
	dir string
}

// Capture turns reporting on, as a server does at start, in a directory of the test's own.
// Its reports are read from disk, so they are what would leave the server.
func Capture(t *testing.T) *Log {
	t.Helper()
	home, err := os.MkdirTemp("", "odac-report-*")
	if err != nil {
		t.Fatal(err)
	}
	// Not t.TempDir: a note written while the test ends must not fail its removal.
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	if err := report.Capture(report.Server); err != nil {
		t.Skipf("no reporting here: %v", err)
	}
	return &Log{t: t, dir: filepath.Join(home, ".odac", "reports", "crash")}
}

func (l *Log) notes() []string {
	l.t.Helper()
	paths, err := filepath.Glob(filepath.Join(l.dir, "note_*.json"))
	if err != nil {
		l.t.Fatal(err)
	}
	return paths
}

// One waits for the single report the test made and returns it. No text of forbidden may be
// in it.
func (l *Log) One(forbidden ...string) report.Report {
	l.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); len(l.notes()) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			l.t.Fatal("nothing was reported")
		}
	}
	time.Sleep(settle)
	notes := l.notes()
	if len(notes) != 1 {
		l.t.Fatalf("%d reports, want one", len(notes))
	}
	raw, err := os.ReadFile(notes[0])
	if err != nil {
		l.t.Fatal(err)
	}
	for _, text := range forbidden {
		if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(text)) {
			l.t.Errorf("%q reached the report: %s", text, raw)
		}
	}
	var r report.Report
	if err := json.Unmarshal(raw, &r); err != nil {
		l.t.Fatal(err)
	}
	clean, ok := r.Clean()
	if !ok || clean.Type != r.Type {
		l.t.Fatalf("the report does not pass Clean: %s", raw)
	}
	return clean
}

// None checks that nothing was reported.
func (l *Log) None() {
	l.t.Helper()
	time.Sleep(settle)
	for _, path := range l.notes() {
		raw, _ := os.ReadFile(path)
		l.t.Errorf("reported %s", raw)
	}
}

// settle lets a report that is on its way reach the disk: it is written beside its caller.
const settle = 50 * time.Millisecond
