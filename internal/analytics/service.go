// Package analytics is odac-server's side of HTTP analytics (ANALYTICS_PLAN.md §9, D14, D15,
// D22). The proxy collects, enriches and aggregates (internal/proxy/analytics); this
// package drains it every 10 s into a bounded on-disk spool, sends the spooled batches to
// the hub as analytics.batch and deletes them on analytics.ack, applies the hub's
// analytics.config to the proxy payload, and keeps the GeoIP database the proxy reads.
//
// Personal data never passes through here: the proxy's rows are already sanitized and
// hashed, and this package only filters, regroups and compresses them.
package analytics

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"odac/internal/api"
	"odac/internal/config"
	"odac/internal/logx"
)

const (
	// DrainEvery is the drain loop's period (§9.8).
	DrainEvery = 10 * time.Second

	// BatchesPerTick is how many spooled batches one analytics.batch tick sends (§9.6).
	BatchesPerTick = 4

	// maxAckIDs bounds one analytics.ack.
	maxAckIDs = 1000

	// configKey is the config store key (module "analytics") holding the hub's last config,
	// the GeoIP release it named and the one installed.
	configKey = "analytics"

	// geoRetryMin and geoRetryMax bound the wait between failed GeoIP installs.
	geoRetryMin = time.Minute
	geoRetryMax = time.Hour
)

// Proxy is the part of dataplane.Proxy analytics drives.
type Proxy interface {
	// DrainAnalytics returns and clears the proxy's buffered batch (GET /analytics/drain).
	DrainAnalytics() ([]byte, error)
	// SyncConfig pushes the full proxy config, which reads Site and GeoPath.
	SyncConfig()
}

// Options wire a Service. Zero values take the production defaults.
type Options struct {
	// BaseDir is ODAC's base directory (~/.odac): the spool goes under analytics/spool,
	// the GeoIP database under geo.
	BaseDir string
	// Disabled turns collection off on this server whatever the hub says (ODAC_ANALYTICS=off).
	Disabled bool
	// Linked reports whether the server is linked to the hub. An unlinked server drains
	// the proxy and discards: nobody would ever take the data.
	Linked func() bool
	// Verify checks a downloaded GeoIP database before it is installed (geoip.Verify).
	Verify func(path string) error

	// Test seams.
	DrainEvery time.Duration
	Now        func() time.Time
	Geo        *GeoInstaller
	Spool      *Spool
	RetryMin   time.Duration
}

// DisabledByEnv reads ODAC_ANALYTICS: "off", "false", "0" or "no" turn analytics off on
// this server whatever the hub says; anything else leaves it to the hub.
func DisabledByEnv(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "false", "0", "no":
		return true
	}
	return false
}

// persisted is the config store value: what survives a restart.
type persisted struct {
	Config    *Config `json:"config,omitempty"`
	Geo       *Geo    `json:"geo,omitempty"`       // the release the hub named last
	Installed *Geo    `json:"installed,omitempty"` // the release on disk (url unused)
}

// Service is odac-server's analytics service. It implements dataplane.Analytics for the
// proxy payload and the hub's analytics commands.
type Service struct {
	cfg   *config.Store
	proxy Proxy
	opts  Options
	log   *logx.Logger
	spool *Spool
	geo   *GeoInstaller

	cur      atomic.Pointer[Config] // nil until the hub configures analytics
	geoReady atomic.Bool

	mu    sync.Mutex // guards state and its persistence
	state persisted

	sendMu    sync.Mutex // one send tick at a time
	drainMu   sync.Mutex // one drain at a time, so batches keep their order
	lastError atomic.Pointer[string]

	nudge chan struct{}
	life  sync.Mutex
	stop  context.CancelFunc
	done  sync.WaitGroup
}

// New creates the service and loads the persisted config. Start begins the loops.
func New(cfg *config.Store, proxy Proxy, opts Options) *Service {
	if opts.Linked == nil {
		opts.Linked = func() bool { return true }
	}
	if opts.DrainEvery <= 0 {
		opts.DrainEvery = DrainEvery
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.RetryMin <= 0 {
		opts.RetryMin = geoRetryMin
	}
	s := &Service{cfg: cfg, proxy: proxy, opts: opts, log: logx.New("Analytics"), nudge: make(chan struct{}, 1)}
	s.spool = opts.Spool
	if s.spool == nil {
		s.spool = NewSpool(filepath.Join(opts.BaseDir, "analytics", "spool"), SpoolOptions{Now: opts.Now})
	}
	s.geo = opts.Geo
	if s.geo == nil {
		s.geo = NewGeoInstaller(filepath.Join(opts.BaseDir, "geo"), nil, opts.Verify)
	}
	s.load()
	return s
}

func (s *Service) load() {
	var raw []byte
	s.cfg.View(func() {
		if v := s.cfg.Get(configKey); v != nil {
			raw, _ = json.Marshal(v)
		}
	})
	var st persisted
	if len(raw) > 0 && json.Unmarshal(raw, &st) == nil {
		if st.Config != nil && st.Config.Sites == nil {
			st.Config.Sites = map[string]Site{}
		}
		s.state = st
	}
	if s.state.Config != nil {
		s.cur.Store(s.state.Config)
	}
	s.geoReady.Store(s.state.Installed != nil && s.geo.Installed())
}

// save writes the state into the config store. Caller holds mu. The value is a fresh tree
// each time, so the autosave never marshals a map this package still changes.
func (s *Service) save() {
	raw, err := json.Marshal(s.state)
	if err != nil {
		return
	}
	var v map[string]any
	if json.Unmarshal(raw, &v) == nil {
		s.cfg.Set(configKey, v)
	}
}

// Start begins the drain loop and the GeoIP loop. A second Start is a no-op.
func (s *Service) Start() {
	s.life.Lock()
	defer s.life.Unlock()
	if s.stop != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.stop = cancel
	s.geo.Clean()
	s.done.Add(2)
	go s.drainLoop(ctx)
	go s.geoLoop(ctx)
}

// Stop ends both loops and waits for them. It does not drain: FinalDrain does, from the
// proxy's own stop, because the proxy outlives a server restart and is drained by the next.
func (s *Service) Stop() {
	s.life.Lock()
	cancel := s.stop
	s.stop = nil
	s.life.Unlock()
	if cancel != nil {
		cancel()
		s.done.Wait()
	}
}

// collecting reports whether drained rows have anywhere to go.
func (s *Service) collecting() bool {
	return !s.opts.Disabled && s.cur.Load() != nil && s.opts.Linked()
}

// Site implements dataplane.Analytics: the §9.4 block of one proxy record. Until the hub
// configures analytics (or with ODAC_ANALYTICS=off) every site is off.
func (s *Service) Site(domain string) map[string]any {
	st := off
	if c := s.cur.Load(); c != nil && !s.opts.Disabled {
		st = c.site(domain)
	}
	return map[string]any{"on": st.On, "pageviews": st.Pageviews, "bucket": st.Bucket, "top": st.Top}
}

// GeoPath implements dataplane.Analytics: the installed database, or "" for none. With
// analytics off the proxy maps nothing, whatever an earlier run installed.
func (s *Service) GeoPath() string {
	if s.geoReady.Load() && !s.opts.Disabled {
		return s.geo.Path()
	}
	return ""
}

// keep decides a drained row by the hub's setting of its site (Raw.filter).
func (s *Service) keep(c *Config) func(site string, pageview bool) bool {
	return func(site string, pageview bool) bool {
		st := c.site(site)
		return st.On && (!pageview || st.Pageviews)
	}
}

func (s *Service) drainLoop(ctx context.Context) {
	defer s.done.Done()
	t := time.NewTicker(s.opts.DrainEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.DrainOnce()
		}
	}
}

// DrainOnce pulls the proxy's buffer into the spool, or discards it when nothing would
// take it. The drain loop calls it every DrainEvery.
func (s *Service) DrainOnce() {
	s.drainMu.Lock()
	defer s.drainMu.Unlock()
	body, err := s.proxy.DrainAnalytics()
	if !s.collecting() {
		return
	}
	if err != nil {
		s.logOnce("Drain failed: %s", err.Error())
		if err := s.spool.Expire(); err != nil {
			s.logOnce("Spool unavailable: %s", err.Error())
		}
		return
	}
	raw, err := parseRaw(body)
	if err != nil {
		s.logOnce("Drain answer unreadable: %s", err.Error())
		return
	}
	if c := s.cur.Load(); c != nil && !c.allOn() {
		raw.filter(s.keep(c))
	}
	if err := s.spool.Write(raw); err != nil {
		s.logOnce("Spool write failed: %s", err.Error())
		return
	}
	s.lastError.Store(nil)
}

// FinalDrain implements dataplane.Analytics: one last drain right before the proxy is
// stopped (an update handover, a full stop), so its in-memory buffer is not lost. Best
// effort.
func (s *Service) FinalDrain() {
	s.DrainOnce()
}

// logOnce logs a failure the first time it happens in a row, so a proxy that is down for
// an hour does not write a line every 10 s.
func (s *Service) logOnce(format string, args ...any) {
	msg := format
	if len(args) > 0 {
		if v, ok := args[0].(string); ok {
			msg += "\x00" + v
		}
	}
	if prev := s.lastError.Load(); prev != nil && *prev == msg {
		return
	}
	s.lastError.Store(&msg)
	s.log.Log(append([]any{format}, args...)...)
}

// SendBatches sends up to BatchesPerTick spooled batches through send, which reports
// whether the hub link took the message. The analytics.batch task calls it.
func (s *Service) SendBatches(send func(id, body string) bool) {
	if !s.collecting() {
		return
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	items, err := s.spool.Due(BatchesPerTick)
	if err != nil {
		s.logOnce("Spool unavailable: %s", err.Error())
		return
	}
	for _, it := range items {
		if !send(it.ID, base64.StdEncoding.EncodeToString(it.Body)) {
			return // the link dropped; the rest stay due
		}
		s.spool.MarkSent(it.ID)
	}
}

// Ack handles analytics.ack (§9.7): the acked batches are deleted from the spool.
func (s *Service) Ack(payload any) api.Result {
	m, _ := payload.(map[string]any)
	if v, ok := m["v"].(float64); !ok || v != 1 {
		return api.Res(false, "unsupported analytics ack")
	}
	list, _ := m["ids"].([]any)
	if len(list) > maxAckIDs {
		list = list[:maxAckIDs]
	}
	ids := make([]string, 0, len(list))
	for _, v := range list {
		if id, ok := v.(string); ok && validID(id) {
			ids = append(ids, id)
		}
	}
	n, err := s.spool.Ack(ids)
	if err != nil {
		return api.Res(false, "analytics spool unavailable")
	}
	return api.Res(true, map[string]any{"deleted": n})
}

// Configure handles analytics.config (§9.5): a full replacement, persisted, pushed to the
// proxy, and the GeoIP release it names fetched in the background. An unknown version or
// a malformed payload answers result false and keeps the previous config.
func (s *Service) Configure(payload any) api.Result {
	c, geo, err := parseConfig(payload)
	if err != nil {
		return api.Res(false, err.Error())
	}
	s.mu.Lock()
	changed := s.state.Config == nil || !reflect.DeepEqual(*s.state.Config, *c)
	s.state.Config = c
	if geo != nil {
		s.state.Geo = geo
	}
	s.save()
	s.mu.Unlock()
	s.cur.Store(c)
	// The hub resends the config on every connect and every 12 h; a full push
	// resets the proxy's TLS and OCSP caches, so only a change is pushed.
	// With analytics off every site block stays off and no release is
	// fetched, so the proxy has nothing new to hear.
	if changed && !s.opts.Disabled {
		s.proxy.SyncConfig()
	}
	if geo != nil && !s.opts.Disabled {
		s.poke()
	}
	return api.Res(true, "analytics configured")
}

func (s *Service) poke() {
	select {
	case s.nudge <- struct{}{}:
	default:
	}
}

// wantGeo returns the release to install, or nil when the installed one is current.
func (s *Service) wantGeo() *Geo {
	if s.opts.Disabled {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	want, have := s.state.Geo, s.state.Installed
	if want == nil {
		return nil
	}
	if have != nil && have.Version == want.Version && have.SHA256 == want.SHA256 && s.geo.Installed() {
		return nil
	}
	g := *want
	return &g
}

func (s *Service) geoLoop(ctx context.Context) {
	defer s.done.Done()
	wait := time.Duration(0)
	for {
		if rel := s.wantGeo(); rel != nil {
			err := s.geo.Install(ctx, *rel)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				s.mu.Lock()
				s.state.Installed = &Geo{SHA256: rel.SHA256, Version: rel.Version}
				s.save()
				s.mu.Unlock()
				s.log.Log("GeoIP release %s installed", rel.Version)
				// The proxy watches the file and picks up a later rename itself;
				// only the first install has a path to announce.
				if !s.geoReady.Swap(true) {
					s.proxy.SyncConfig()
				}
				wait = 0
				continue
			}
			wait = nextRetry(wait, s.opts.RetryMin)
			s.log.Log("GeoIP release %s not installed, keeping the current file, retrying in %s: %s",
				rel.Version, wait.Round(time.Second).String(), err.Error())
			select {
			case <-ctx.Done():
				return
			case <-s.nudge:
			case <-time.After(wait):
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-s.nudge:
		}
	}
}

// nextRetry doubles the wait from min up to geoRetryMax, with up to 10% jitter.
func nextRetry(prev, min time.Duration) time.Duration {
	next := prev * 2
	if next < min {
		next = min
	}
	if next > geoRetryMax {
		next = geoRetryMax
	}
	return next + time.Duration(rand.Int64N(int64(next/10)+1))
}
