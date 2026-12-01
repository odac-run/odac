package analytics

import (
	"sync/atomic"

	"odac/internal/proxy/config"
)

const (
	// DefaultBucket is the health bucket in seconds when a record names none (§9.4).
	DefaultBucket = 300

	// DefaultTop is how many paths per bucket keep their own health row (§9.4).
	DefaultTop = 10

	// MaxTop bounds a configured top: past it the health rows stop being a summary.
	MaxTop = 1000
)

// SiteSettings is one site's analytics setting after defaults (§9.4).
type SiteSettings struct {
	On        bool // false: nothing is collected for the site
	Pageviews bool // false: quota paused, only health, 404 and bot counters
	Bucket    int  // health bucket in seconds, 60 or 300
	Top       int  // paths per bucket with their own health row
}

// DefaultSiteSettings applies to a site the config does not describe.
var DefaultSiteSettings = SiteSettings{On: true, Pageviews: true, Bucket: DefaultBucket, Top: DefaultTop}

// Settings holds the per-site settings of the latest config push. Readers take no lock:
// a push builds a new map and swaps it in. It implements Policy.
type Settings struct {
	sites atomic.Pointer[map[string]SiteSettings]
}

// NewSettings creates settings where every site has DefaultSiteSettings.
func NewSettings() *Settings {
	return &Settings{}
}

// Update replaces every site's setting from the records of a config push. Only records
// that differ from the default are kept.
func (s *Settings) Update(domains map[string]config.Website) {
	m := make(map[string]SiteSettings)
	for site, w := range domains {
		if ss := siteSettings(w.Analytics); ss != DefaultSiteSettings {
			m[site] = ss
		}
	}
	s.sites.Store(&m)
}

func siteSettings(a *config.WebsiteAnalytics) SiteSettings {
	ss := DefaultSiteSettings
	if a == nil {
		return ss
	}
	if a.On != nil {
		ss.On = *a.On
	}
	if a.Pageviews != nil {
		ss.Pageviews = *a.Pageviews
	}
	if a.Bucket == 60 {
		ss.Bucket = 60
	}
	if a.Top > 0 {
		ss.Top = min(a.Top, MaxTop)
	}
	return ss
}

// Site returns the setting of a site key.
func (s *Settings) Site(site string) SiteSettings {
	if m := s.sites.Load(); m != nil {
		if ss, ok := (*m)[site]; ok {
			return ss
		}
	}
	return DefaultSiteSettings
}

// Pageviews implements Policy.
func (s *Settings) Pageviews(site string) bool {
	ss := s.Site(site)
	return ss.On && ss.Pageviews
}
