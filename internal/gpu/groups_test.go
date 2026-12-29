package gpu

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// fakeDev points the device scan at a temp tree holding the given nodes, each
// reported as owned by its gid. The real owner would be the test process's
// own group, so the outcome would depend on who runs the tests.
func fakeDev(t *testing.T, owners map[string]int) {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "dri"), 0o755); err != nil {
		t.Fatal(err)
	}
	gids := map[string]int{}
	for name, gid := range owners {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, nil, 0o660); err != nil {
			t.Fatal(err)
		}
		gids[path] = gid
	}
	previousRoot, previousGID := devRoot, nodeGID
	devRoot = root
	nodeGID = func(path string) (int, bool) {
		gid, ok := gids[path]
		return gid, ok
	}
	t.Cleanup(func() { devRoot, nodeGID = previousRoot, previousGID })
}

// noGroupFile makes the fallback resolve to nothing.
func noGroupFile(t *testing.T) {
	t.Helper()
	previous := groupFileCandidates
	groupFileCandidates = []string{filepath.Join(t.TempDir(), "absent")}
	t.Cleanup(func() { groupFileCandidates = previous })
}

// The node's own owner is the authoritative answer: it is the gid the kernel
// checks, whatever the group happens to be called.
func TestRenderGroupsFromDeviceNodes(t *testing.T) {
	fakeDev(t, map[string]int{"kfd": 993, "dri/renderD128": 993, "dri/card0": 44})
	noGroupFile(t)

	got := RenderGroups()
	if len(got) != 2 || got[0] != "44" || got[1] != "993" {
		t.Errorf("RenderGroups() = %v, want [44 993]", got)
	}
}

// A root-owned node must not hand the container the root group.
func TestRenderGroupsSkipsRootOwnedNodes(t *testing.T) {
	fakeDev(t, map[string]int{"kfd": 0, "dri/renderD128": 993, "dri/card0": 0})
	noGroupFile(t)

	got := RenderGroups()
	if len(got) != 1 || got[0] != "993" {
		t.Errorf("RenderGroups() = %v, want [993]", got)
	}
}

// The other tests replace the ownership lookup, so the real one is checked
// here against a file whose group is known.
func TestDeviceGID(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no POSIX group ownership on Windows")
	}
	path := filepath.Join(t.TempDir(), "node")
	if err := os.WriteFile(path, nil, 0o660); err != nil {
		t.Fatal(err)
	}
	// Some filesystems inherit the directory's group, so set it explicitly.
	want := os.Getgid()
	if err := os.Chown(path, -1, want); err != nil {
		t.Fatal(err)
	}

	if got, ok := deviceGID(path); !ok || got != want {
		t.Errorf("deviceGID() = %d, %v, want %d, true", got, ok, want)
	}
	if _, ok := deviceGID(path + "-absent"); ok {
		t.Error("deviceGID() resolved a missing node")
	}
}

// ODAC usually runs containerised, where /dev shows nothing of the host.
func TestRenderGroupsFallsBackToGroupFile(t *testing.T) {
	previous := devRoot
	devRoot = filepath.Join(t.TempDir(), "absent")
	t.Cleanup(func() { devRoot = previous })

	path := filepath.Join(t.TempDir(), "group")
	if err := os.WriteFile(path, []byte(
		"root:x:0:\nvideo:x:44:emre\nrender:x:993:\nplugdev:x:46:\nbroken:x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	previousCandidates := groupFileCandidates
	groupFileCandidates = []string{filepath.Join(t.TempDir(), "absent"), path}
	t.Cleanup(func() { groupFileCandidates = previousCandidates })

	got := RenderGroups()
	if len(got) != 2 || got[0] != "44" || got[1] != "993" {
		t.Errorf("RenderGroups() = %v, want [44 993]", got)
	}
}

// Nothing resolvable is not an error: a root container opens the nodes
// anyway, and inventing a gid would be worse than adding none.
func TestRenderGroupsEmpty(t *testing.T) {
	previous := devRoot
	devRoot = filepath.Join(t.TempDir(), "absent")
	t.Cleanup(func() { devRoot = previous })
	noGroupFile(t)

	if got := RenderGroups(); len(got) != 0 {
		t.Errorf("RenderGroups() = %v, want none", got)
	}
}
