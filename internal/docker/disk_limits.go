package docker

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/build"
	"github.com/docker/docker/api/types/container"

	"odac/internal/resources"
)

const (
	// DefaultAppLogMaxSize caps one app container's json-file log. ODAC keeps
	// its own size-capped copy of every line (applog's runtime log), so the
	// engine's copy only has to bridge the time ODAC is not reading it.
	DefaultAppLogMaxSize int64 = 20 << 20
	// DefaultBuildCacheKeep is the build cache left after a trim: enough for
	// the next build of an app to reuse its dependency layers.
	DefaultBuildCacheKeep int64 = 2 << 30

	appLogMaxFiles         = "2"
	jsonFileDriver         = "json-file"
	buildCachePruneTimeout = 2 * time.Minute
)

// SizeSetting reads a size an operator gives in the environment: empty is
// def, "off" is -1 (no limit), anything else a byte count or a size such as
// "20m". An invalid value is an error so the caller can report it.
func SizeSetting(raw string, def int64) (int64, error) {
	raw = strings.TrimSpace(raw)
	switch strings.ToLower(raw) {
	case "":
		return def, nil
	case "off":
		return -1, nil
	}
	return resources.ParseBytes(raw)
}

// appLogConfig bounds an app container's log when the engine writes it with
// json-file, whose default has no size limit: a postgres log reached 717 MB on
// a test host. Any other driver is the operator's choice and stays untouched,
// as does a host whose driver is unknown.
func (c *Client) appLogConfig() container.LogConfig {
	if c.appLogMaxSize <= 0 {
		return container.LogConfig{}
	}
	if _, driver := c.engineInfo(); driver != jsonFileDriver {
		return container.LogConfig{}
	}
	return container.LogConfig{Type: jsonFileDriver, Config: map[string]string{
		"max-size": strconv.FormatInt(c.appLogMaxSize, 10),
		"max-file": appLogMaxFiles,
	}}
}

// PruneBuildCache trims the engine's build cache to the configured size, or
// empties it when lowDisk. Every build goes through the engine's BuildKit,
// whose cache nothing else ever removes: a production host held 10 GB of it.
// Records an ongoing build uses are kept by the engine. A trim already
// running makes this call a no-op, except that a lowDisk call is remembered
// and the running trim empties the cache once more before it returns.
func (c *Client) PruneBuildCache(lowDisk bool) {
	if !c.available || c.buildCacheKeep < 0 {
		return
	}
	if lowDisk {
		c.cachePruneEmpty.Store(true)
	}
	for {
		if !c.cachePruning.CompareAndSwap(false, true) {
			return
		}
		c.pruneBuildCache(c.cachePruneEmpty.Swap(false))
		for c.cachePruneEmpty.Load() {
			c.pruneBuildCache(c.cachePruneEmpty.Swap(false))
		}
		c.cachePruning.Store(false)
		// A lowDisk call that lost the swap after the last check left it here.
		if !c.cachePruneEmpty.Load() {
			return
		}
	}
}

func (c *Client) pruneBuildCache(empty bool) {
	keep := c.buildCacheKeep
	if empty {
		keep = 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), buildCachePruneTimeout)
	defer cancel()
	// keep-storage is what engines before API 1.48 read; newer ones read
	// reserved-space and translate the old name themselves.
	report, err := c.api.BuildCachePrune(ctx, build.CachePruneOptions{All: true, KeepStorage: keep, ReservedSpace: keep})
	if err != nil {
		c.log.Error("Failed to prune the build cache: %s", err.Error())
		return
	}
	if report != nil && report.SpaceReclaimed > 0 {
		c.log.Log("Pruned the build cache, reclaimed %d bytes", report.SpaceReclaimed)
	}
}
