package analytics

import (
	"io"

	"odac/internal/proxy/config"
)

// GeoPath is the part of the GeoIP reader a config push drives.
type GeoPath interface {
	SetPath(path string)
}

// Control is what the proxy's control API needs from analytics: applying the §9.4 fields
// of a config push and answering /analytics/drain.
type Control struct {
	Settings  *Settings
	Collector *Collector
	Geo       GeoPath // nil: no GeoIP
}

// Configure applies a config push: every site's setting (records and tunnels) and the
// GeoIP file. A push
// without an analytics block turns geolocation off.
func (c *Control) Configure(cfg *config.Config) {
	c.Settings.Update(cfg.Domains, cfg.Tunnels)
	if c.Geo != nil {
		geo := ""
		if cfg.Analytics != nil {
			geo = cfg.Analytics.Geo
		}
		c.Geo.SetPath(geo)
	}
}

// WriteDrain writes and clears the buffered batch (§9.6 body, uncompressed JSON).
func (c *Control) WriteDrain(w io.Writer) error {
	return c.Collector.WriteDrain(w)
}
