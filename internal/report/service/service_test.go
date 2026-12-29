//go:build unix

package service

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"odac/internal/config"
	"odac/internal/report"
)

const note = `{"kind":"exit","component":"dns","type":"killed","code":"SIGKILL","count":1,"first":1,"last":2,"version":"2.5.2"}`

type fixture struct {
	*Service
	t    *testing.T
	base string
	sent []string
}

func newFixture(t *testing.T, disabled bool) *fixture {
	t.Helper()
	base := t.TempDir()
	cfg, err := config.Open(base)
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{Service: New(cfg, disabled, report.Options{BaseDir: base, OS: "linux"}), t: t, base: base}
}

// fail leaves the note of an error and collects it.
func (f *fixture) fail() {
	f.t.Helper()
	dir := filepath.Join(f.base, "reports", "crash")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "note_1_1_A.json"), []byte(note), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if err := f.collector.Collect(); err != nil {
		f.t.Fatal(err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		f.t.Fatalf("left %v", left)
	}
}

func (f *fixture) send() {
	f.SendBatch(func(id, _ string) bool { f.sent = append(f.sent, id); return true })
}

func (f *fixture) state(payload any) (string, bool, bool) {
	r := f.Configure(payload)
	m, _ := r.Data.(map[string]any)
	state, _ := m["errors"].(string)
	locked, _ := m["locked"].(bool)
	return state, locked, r.Status
}

func (f *fixture) listing() report.Listing {
	f.t.Helper()
	raw, _ := f.List().Data.(json.RawMessage)
	var l report.Listing
	if err := json.Unmarshal(raw, &l); err != nil {
		f.t.Fatal(err)
	}
	return l
}

func TestNothingIsKeptOrSentUntilTheOwnerAgrees(t *testing.T) {
	f := newFixture(t, false)
	for _, step := range []struct {
		payload any
		want    string
		sent    int
	}{
		{nil, Unset, 0},
		{map[string]any{"errors": false}, Off, 0},
		{map[string]any{"errors": true}, On, 1},
	} {
		if got, locked, ok := f.state(step.payload); got != step.want || locked || !ok {
			t.Fatalf("Configure(%v) = %s, %v, %v", step.payload, got, locked, ok)
		}
		f.fail()
		if n := len(f.listing().Pending); n != step.sent {
			t.Errorf("%s: %d pending", step.want, n)
		}
		f.send()
		if len(f.sent) != step.sent {
			t.Errorf("%s: sent %v", step.want, f.sent)
		}
	}
}

func TestTheChoiceSurvivesARestart(t *testing.T) {
	f := newFixture(t, false)
	f.Configure(map[string]any{"errors": true})
	cfg, err := config.Open(f.base)
	if err != nil {
		t.Fatal(err)
	}
	if got := New(cfg, false, report.Options{BaseDir: f.base}).consent(); got != On {
		t.Errorf("after a restart: %s", got)
	}
}

func TestTurningOffDeletesPendingAtOnce(t *testing.T) {
	f := newFixture(t, false)
	f.Configure(map[string]any{"errors": true})
	f.fail()
	f.Configure(map[string]any{"errors": false})
	f.Configure(map[string]any{"errors": true})
	if l := f.listing(); len(l.Pending)+len(l.Sending)+len(l.Sent) != 0 {
		t.Errorf("kept %+v", l)
	}
}

func TestEnvironmentOverridesConsent(t *testing.T) {
	f := newFixture(t, true)
	f.cfg.Set(configKey, map[string]any{"errors": true})
	f.fail()
	f.send()
	if l := f.listing(); len(f.sent) != 0 || len(l.Pending) != 0 {
		t.Errorf("sent %v, kept %+v", f.sent, l)
	}
	if _, _, ok := f.state(map[string]any{"errors": true}); ok {
		t.Error("turned on against the environment")
	}
	if got, locked, ok := f.state(map[string]any{"errors": false}); got != Off || !locked || !ok {
		t.Errorf("off = %s, %v, %v", got, locked, ok)
	}
}

func TestMalformedPayloadsChangeNothing(t *testing.T) {
	f := newFixture(t, false)
	for _, v := range []any{"true", float64(1), nil} {
		if _, _, ok := f.state(map[string]any{"errors": v}); ok {
			t.Errorf("accepted %v", v)
		}
	}
	if got := f.consent(); got != Unset {
		t.Errorf("state = %s", got)
	}
	f.Configure(map[string]any{"errors": true})
	f.fail()
	f.send()
	for _, p := range []any{nil, map[string]any{"ids": []any{f.sent[0]}}, map[string]any{"v": float64(2), "ids": []any{f.sent[0]}}} {
		if f.Ack(p).Status {
			t.Errorf("acknowledged by %v", p)
		}
	}
	f.Ack(map[string]any{"v": float64(1), "ids": []any{float64(3), f.sent[0]}})
	if l := f.listing(); len(l.Sending) != 0 || len(l.Sent) != 1 {
		t.Errorf("after the ack: %+v", l)
	}
}

func TestRefusedBatchIsTriedAgain(t *testing.T) {
	f := newFixture(t, false)
	f.Configure(map[string]any{"errors": true})
	f.fail()
	refused := ""
	f.SendBatch(func(id, _ string) bool { refused = id; return false })
	f.send()
	if len(f.sent) != 1 || f.sent[0] != refused {
		t.Errorf("sent %v after %s was refused", f.sent, refused)
	}
}
