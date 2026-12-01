package analytics

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// ConfigVersion is the only analytics.config version this agent understands (§9.5).
const ConfigVersion = 1

const (
	// maxSites bounds the per-site overrides one config may carry. The hub sends only the
	// sites it overrides on this server, so a real config is far below it.
	maxSites = 100_000

	// maxTop mirrors the proxy's bound on a configured top (analytics.MaxTop).
	maxTop = 1000
)

// Site is one site's setting (§9.4, §9.5).
type Site struct {
	On        bool `json:"on"`
	Pageviews bool `json:"pageviews"`
	Bucket    int  `json:"bucket"`
	Top       int  `json:"top"`
}

// AgentDefault is the contract's default for a site nothing describes (§9.4).
var AgentDefault = Site{On: true, Pageviews: true, Bucket: 300, Top: 10}

// off is what the proxy is told while the hub has not configured analytics: nothing is
// collected for data no one will take.
var off = Site{On: false, Pageviews: false, Bucket: AgentDefault.Bucket, Top: AgentDefault.Top}

// Geo is a GeoIP release the hub points at (D22).
type Geo struct {
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
	Version string `json:"version"`
}

// Config is the hub's analytics.config after validation: the default and the overrides.
// The geo block is kept apart, since geo: null means "keep the current file".
type Config struct {
	Default Site            `json:"default"`
	Sites   map[string]Site `json:"sites"`
}

// site returns the setting of a proxy domain key: its override, else the default.
func (c *Config) site(key string) Site {
	if s, ok := c.Sites[key]; ok {
		return s
	}
	return c.Default
}

// allOn reports whether every site collects everything, so drained rows need no filter.
func (c *Config) allOn() bool {
	if !c.Default.On || !c.Default.Pageviews {
		return false
	}
	for _, s := range c.Sites {
		if !s.On || !s.Pageviews {
			return false
		}
	}
	return true
}

var (
	errConfigShape   = errors.New("invalid analytics config")
	errConfigVersion = errors.New("unsupported analytics config version")
	errGeo           = errors.New("invalid geo release")

	shaRE     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	versionRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`)
)

// parseConfig validates an analytics.config payload (§9.5). An unknown version or a
// payload that is not an object is refused whole; a malformed field falls back to the
// contract default, a malformed site key is skipped. geo is nil for geo: null or a missing
// block; a malformed geo block is refused whole too, so a bad release never replaces a
// good one.
func parseConfig(payload any) (*Config, *Geo, error) {
	m, ok := payload.(map[string]any)
	if !ok {
		return nil, nil, errConfigShape
	}
	if v, ok := m["v"].(float64); !ok || v != ConfigVersion {
		return nil, nil, errConfigVersion
	}
	cfg := &Config{Default: parseSite(m["default"], AgentDefault), Sites: map[string]Site{}}
	if sites, ok := m["sites"].(map[string]any); ok {
		for key, v := range sites {
			if len(cfg.Sites) >= maxSites {
				break
			}
			if !validSiteKey(key) {
				continue
			}
			cfg.Sites[key] = parseSite(v, cfg.Default)
		}
	}
	var geo *Geo
	if raw, present := m["geo"]; present && raw != nil {
		g, err := parseGeo(raw)
		if err != nil {
			return nil, nil, err
		}
		geo = g
	}
	return cfg, geo, nil
}

func parseSite(v any, base Site) Site {
	m, _ := v.(map[string]any)
	s := base
	if b, ok := m["on"].(bool); ok {
		s.On = b
	}
	if b, ok := m["pageviews"].(bool); ok {
		s.Pageviews = b
	}
	if f, ok := m["bucket"].(float64); ok && (f == 60 || f == 300) {
		s.Bucket = int(f)
	}
	if f, ok := m["top"].(float64); ok && f >= 1 && f == float64(int(f)) {
		s.Top = min(int(f), maxTop)
	}
	return s
}

func parseGeo(v any) (*Geo, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errGeo
	}
	g := &Geo{}
	g.URL, _ = m["url"].(string)
	g.SHA256, _ = m["sha256"].(string)
	g.Version, _ = m["version"].(string)
	if !shaRE.MatchString(g.SHA256) || !versionRE.MatchString(g.Version) || checkURL(g.URL) != nil {
		return nil, errGeo
	}
	return g, nil
}

// checkURL accepts only a plain https URL: no credentials, nothing but a host to dial.
func checkURL(raw string) error {
	if len(raw) > 2048 {
		return errGeo
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Opaque != "" {
		return errGeo
	}
	return nil
}

// validSiteKey accepts a lowercase hostname, optionally with one leading "*." (D16), the
// shape of a domain record key.
func validSiteKey(key string) bool {
	host := strings.TrimPrefix(key, "*.")
	if host == "" || len(key) > 253 || strings.Contains(host, "*") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return false
			}
		}
	}
	return true
}
