package appmgr

import (
	"slices"
	"testing"
)

// recordSyncs returns the app's active flag at each proxy sync from now on: the
// proxy keeps what its last sync read, so that one must match the record.
func recordSyncs(fx *fixture) func() []any {
	var seen []any
	fx.proxy.mu.Lock()
	fx.proxy.onSync = func() {
		fx.cfg.View(func() { seen = append(seen, fx.m.getLocked(float64(1))["active"]) })
	}
	fx.proxy.mu.Unlock()
	return func() []any {
		fx.proxy.mu.Lock()
		defer fx.proxy.mu.Unlock()
		return slices.Clone(seen)
	}
}

func TestProxyLearnsOfStopAndStart(t *testing.T) {
	fx := newFixture(t, []any{map[string]any{
		"id": float64(1), "name": "web", "type": "container", "image": "app", "active": true,
	}})
	fx.checkAndSettle(t)
	seen := recordSyncs(fx)

	if r := fx.m.Stop(float64(1)); !r.Status {
		t.Fatal(r.Message)
	}
	if got := seen(); !slices.Equal(got, []any{false}) {
		t.Fatalf("syncs after stop saw active %v, want one false", got)
	}
	if r := fx.m.Start(float64(1)); !r.Status {
		t.Fatal(r.Message)
	}
	fx.waitIdle(t)
	if got := seen(); got[len(got)-1] != true {
		t.Fatalf("syncs after start saw active %v, want true last", got)
	}
}

func TestProxyLearnsOfARestoreHold(t *testing.T) {
	fx := newFixture(t, []any{map[string]any{
		"id": float64(1), "name": "db", "type": "container", "image": "postgres:16", "active": true,
	}})
	fx.checkAndSettle(t)
	seen := recordSyncs(fx)

	h, err := fx.m.HoldApp("db")
	if err != nil {
		t.Fatal(err)
	}
	if got := seen(); !slices.Equal(got, []any{false}) {
		t.Fatalf("syncs after the hold saw active %v, want one false", got)
	}
	if err := h.Start(); err != nil {
		t.Fatal(err)
	}
	fx.waitIdle(t)
	// The container runs already, so Release starts nothing that would sync.
	if err := h.Release(true); err != nil {
		t.Fatal(err)
	}
	if got := seen(); got[len(got)-1] != true {
		t.Fatalf("syncs after the release saw active %v, want true last", got)
	}
}

// A deploy starts a stopped app. Left inactive in the record, the running app
// would be taken for stopped as soon as Docker does not answer a sync.
func TestBlueGreenNeverShowsTheProxyAStoppedApp(t *testing.T) {
	for _, active := range []bool{true, false} {
		fx := gitAppWithDomain(t)
		fx.cfg.Mutate(func() { fx.m.getLocked(float64(1))["active"] = active })
		seen := recordSyncs(fx)
		if r := fx.m.Restart(float64(1)); !r.Status {
			t.Fatal(r.Message)
		}
		fx.waitIdle(t)
		got := seen()
		if len(got) == 0 || slices.Contains(got, any(false)) {
			t.Fatalf("active %v: syncs saw active %v", active, got)
		}
		if fx.app(0)["active"] != true {
			t.Fatalf("active %v: the record says the app is stopped", active)
		}
	}
}
