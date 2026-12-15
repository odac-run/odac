package docker

import (
	"errors"
	"reflect"
	"testing"

	"github.com/docker/docker/api/types/build"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
)

func TestSizeSetting(t *testing.T) {
	for raw, want := range map[string]int64{
		"":        DefaultBuildCacheKeep,
		"  ":      DefaultBuildCacheKeep,
		"off":     -1,
		"OFF":     -1,
		"0":       0,
		"20m":     20 << 20,
		"1048576": 1 << 20,
		" 5g ":    5 << 30,
	} {
		if got, err := SizeSetting(raw, DefaultBuildCacheKeep); err != nil || got != want {
			t.Errorf("SizeSetting(%q) = %d, %v; want %d", raw, got, err, want)
		}
	}
	for _, bad := range []string{"-1", "lots", "20q", "1.5"} {
		if _, err := SizeSetting(bad, 1); err == nil {
			t.Errorf("SizeSetting(%q) accepted", bad)
		}
	}
}

func runAppLogConfig(t *testing.T, driver string, opts Options) container.LogConfig {
	t.Helper()
	f := newFakeAPI()
	f.info.DockerRootDir = "/var/lib/docker"
	f.info.LoggingDriver = driver
	f.images["img"] = image.InspectResponse{}
	c := New(f, opts)
	if _, err := c.RunApp("web", RunOptions{Image: "img"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	return f.created[0].HostConfig.LogConfig
}

func TestRunAppCapsJSONFileLog(t *testing.T) {
	got := runAppLogConfig(t, "json-file", Options{AppLogMaxSize: 20 << 20})
	want := container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "20971520", "max-file": "2"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("log config = %+v, want %+v", got, want)
	}
}

// Another driver is the operator's choice, an unknown one may not accept
// json-file's options, and "off" leaves the engine's default.
func TestRunAppLeavesOtherLogConfigs(t *testing.T) {
	for name, tc := range map[string]struct {
		driver string
		size   int64
	}{
		"journald": {"journald", 20 << 20},
		"local":    {"local", 20 << 20},
		"unknown":  {"", 20 << 20},
		"off":      {"json-file", -1},
	} {
		if got := runAppLogConfig(t, tc.driver, Options{AppLogMaxSize: tc.size}); !reflect.DeepEqual(got, container.LogConfig{}) {
			t.Errorf("%s: log config = %+v, want the engine default", name, got)
		}
	}
}

func TestEngineInfoIsReadOnce(t *testing.T) {
	f := newFakeAPI()
	f.info.DockerRootDir = "/var/lib/docker"
	f.info.LoggingDriver = "json-file"
	c := New(f, Options{AppLogMaxSize: 1 << 20})
	for range 3 {
		c.appLogConfig()
		c.dataRoot()
	}
	if f.infoCalls != 1 {
		t.Errorf("docker info called %d times, want 1", f.infoCalls)
	}
}

func TestPruneBuildCache(t *testing.T) {
	f := newFakeAPI()
	c := New(f, Options{BuildCacheKeep: 2 << 30})
	c.PruneBuildCache(false)
	c.PruneBuildCache(true)
	want := []build.CachePruneOptions{
		{All: true, KeepStorage: 2 << 30, ReservedSpace: 2 << 30},
		{All: true},
	}
	if !reflect.DeepEqual(f.cachePrunes, want) {
		t.Errorf("prunes = %+v, want %+v", f.cachePrunes, want)
	}

	// A failure is a log line, and the next trim still runs.
	f.cachePruneErr = errors.New("boom")
	c.PruneBuildCache(false)
	f.cachePruneErr = nil
	c.PruneBuildCache(false)
	if len(f.cachePrunes) != 4 {
		t.Errorf("prunes after a failure = %d, want 4", len(f.cachePrunes))
	}
}

func TestPruneBuildCacheOff(t *testing.T) {
	f := newFakeAPI()
	New(f, Options{BuildCacheKeep: -1}).PruneBuildCache(true)
	if len(f.cachePrunes) != 0 {
		t.Errorf("pruned with the trim off: %+v", f.cachePrunes)
	}
}

func TestPruneBuildCacheSkipsWhileRunning(t *testing.T) {
	f := newFakeAPI()
	c := New(f, Options{})
	c.cachePruning.Store(true)
	c.PruneBuildCache(false)
	if len(f.cachePrunes) != 0 {
		t.Errorf("a second trim ran beside the first: %+v", f.cachePrunes)
	}
}

// TestPruneBuildCacheEmptiesAfterALowDiskCallDuringATrim: a lowDisk call
// that found a normal trim running was dropped, leaving the kept cache on a
// full disk until the next build.
func TestPruneBuildCacheEmptiesAfterALowDiskCallDuringATrim(t *testing.T) {
	f := newFakeAPI()
	c := New(f, Options{BuildCacheKeep: 2 << 30})
	f.cachePruneHook = func() { c.PruneBuildCache(true) }
	c.PruneBuildCache(false)
	want := []build.CachePruneOptions{
		{All: true, KeepStorage: 2 << 30, ReservedSpace: 2 << 30},
		{All: true},
	}
	if !reflect.DeepEqual(f.cachePrunes, want) {
		t.Errorf("prunes = %+v, want %+v", f.cachePrunes, want)
	}
	if c.cachePruning.Load() || c.cachePruneEmpty.Load() {
		t.Error("the trim left its flags set")
	}
}
