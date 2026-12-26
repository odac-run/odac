package analytics

import (
	"log"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"odac/internal/report"
)

// drainInterval is how often the aggregator empties the capture queue. With
// DefaultQueueSize it absorbs about 400k requests per second before records drop.
const drainInterval = 20 * time.Millisecond

// SiteResolver maps a normalized request host (NormalizeHost) to the configured domain
// key the proxy routes it to, or "" when the proxy serves no such host. The proxy
// implements it; the aggregator calls it so the request goroutine takes no lock for it.
type SiteResolver interface {
	Site(host string) string
}

// Policy says whether a site counts pageviews: analytics on for it and its account not
// paused at the quota (§9.4, §9.5).
type Policy interface {
	Pageviews(site string) bool
}

// Agent is what a User-Agent says about the client, coarse enough to store.
type Agent struct {
	Bot            bool
	BotGroup       string // ai|search|seo|social|monitor|other, set when Bot
	BotName        string
	Device         string // desktop|mobile|tablet|other
	OS             string
	OSVersion      string
	Browser        string
	BrowserVersion string
}

// AgentParser classifies a raw User-Agent. It runs on hostile input in the proxy's
// crash domain, so it must never panic and must stay bounded in time and memory.
type AgentParser interface {
	Parse(userAgent string) Agent
}

// Geo is the coarse location an address resolves to; the address itself is discarded.
type Geo struct {
	Country string
	Region  string
	City    string
}

// GeoLocator resolves a visitor address to a coarse location, the zero Geo when unknown.
type GeoLocator interface {
	Locate(addr netip.Addr) Geo
}

// VisitorHasher derives the daily visitor id (§9.3). The salt behind it never leaves
// the implementation.
type VisitorHasher interface {
	Visitor(site string, addr netip.Addr, userAgent string, at time.Time) uint64
}

// VisitTracker assigns a visitor's pageview to a visit (§9.3).
type VisitTracker interface {
	Visit(visitor uint64, at time.Time) uint64
}

// Sink receives every classified record. The Event and its Record are valid only during
// the call and are reused afterwards. The Record carries the raw address and User-Agent,
// which a Sink must never keep (§9.2); the Pageview is already sanitized.
type Sink interface {
	Observe(ev *Event)
}

// Pageview is one pageview in the wire shape of §9.6. Every string in it is sanitized
// and coarse; it is the only per-request form that may be buffered.
type Pageview struct {
	T              int64  `json:"t"`
	Site           string `json:"site"`
	Path           string `json:"path"`
	Referrer       string `json:"referrer"`
	UTMSource      string `json:"utm_source"`
	UTMMedium      string `json:"utm_medium"`
	UTMCampaign    string `json:"utm_campaign"`
	UTMTerm        string `json:"utm_term"`
	UTMContent     string `json:"utm_content"`
	Country        string `json:"country"`
	Region         string `json:"region"`
	City           string `json:"city"`
	Lang           string `json:"lang"`
	Device         string `json:"device"`
	OS             string `json:"os"`
	OSVersion      string `json:"os_version"`
	Browser        string `json:"browser"`
	BrowserVersion string `json:"browser_version"`
	Visitor        uint64 `json:"visitor,string"`
	Visit          uint64 `json:"visit,string"`
	Status         int    `json:"status"`
	DurationMS     int64  `json:"duration_ms"`
}

// Event is one record after classification.
type Event struct {
	Record   *Record
	Site     string // "" when the host is not served here
	Addr     netip.Addr
	Agent    Agent
	Pageview *Pageview // nil unless the record is a pageview (§9.1)

	// Country is the GeoIP country of a bot request to a served site (D23), "" for
	// every human request: a human's location reaches the Sink only inside Pageview.
	Country string
}

// Deps are the aggregator's collaborators. A nil field gets a stand-in: no site for
// any host, pageviews on everywhere (the §9.4 default), no bots, no location, no
// visitor id, no visits and no output.
type Deps struct {
	Sites  SiteResolver
	Policy Policy
	Agents AgentParser
	Geo    GeoLocator
	Hasher VisitorHasher
	Visits VisitTracker
	Sink   Sink
	Logf   func(format string, args ...any)
}

// Stats are the aggregator's running totals since Start.
type Stats struct {
	Records   uint64 // records processed
	Pageviews uint64
	Bots      uint64
	Unrouted  uint64 // records whose host no site claims (mostly dropped scanners)
	Dropped   uint64 // records lost to a full queue before processing
	Panics    uint64 // records abandoned because a collaborator panicked
}

// Aggregator is the single goroutine that turns records into events. Everything slow or
// stateful about analytics happens here, off the request path.
type Aggregator struct {
	capture *Capture
	deps    Deps

	records   atomic.Uint64
	pageviews atomic.Uint64
	bots      atomic.Uint64
	unrouted  atomic.Uint64
	panics    atomic.Uint64

	mu   sync.Mutex
	stop chan struct{}
	done chan struct{}

	// Reused for every record so processing one allocates nothing of its own.
	cur Record
	ev  Event
	pv  Pageview
}

// NewAggregator creates an aggregator that consumes c's records. It does nothing until
// Start.
func NewAggregator(c *Capture, deps Deps) *Aggregator {
	if deps.Sites == nil {
		deps.Sites = noSites{}
	}
	if deps.Policy == nil {
		deps.Policy = allPageviews{}
	}
	if deps.Agents == nil {
		deps.Agents = noAgents{}
	}
	if deps.Geo == nil {
		deps.Geo = noGeo{}
	}
	if deps.Hasher == nil {
		deps.Hasher = noHasher{}
	}
	if deps.Visits == nil {
		deps.Visits = noVisits{}
	}
	if deps.Logf == nil {
		deps.Logf = log.Printf
	}
	return &Aggregator{capture: c, deps: deps}
}

// Start launches the aggregator goroutine. A second Start while running is a no-op.
func (a *Aggregator) Start() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stop != nil {
		return
	}
	a.stop = make(chan struct{})
	a.done = make(chan struct{})
	go a.run(a.stop, a.done)
}

// Stop ends the goroutine and waits for it. Records still queued are left behind: the
// queue is never closed, because request goroutines may still be sending to it.
func (a *Aggregator) Stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stop == nil {
		return
	}
	close(a.stop)
	<-a.done
	a.stop, a.done = nil, nil
}

// Stats returns the running totals. Safe from any goroutine.
func (a *Aggregator) Stats() Stats {
	return Stats{
		Records:   a.records.Load(),
		Pageviews: a.pageviews.Load(),
		Bots:      a.bots.Load(),
		Unrouted:  a.unrouted.Load(),
		Dropped:   a.capture.Dropped(),
		Panics:    a.panics.Load(),
	}
}

// run drains the queue on a tick instead of waiting on it. A receiver parked on the
// channel makes every send that finds it pay for waking it (most of the capture's cost
// in BenchmarkCapture); a polled queue is a plain enqueue for the request goroutine.
func (a *Aggregator) run(stop, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(drainInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			a.drain(stop)
		}
	}
}

// drain processes what is queued, returning when the queue is empty or Stop was called.
func (a *Aggregator) drain(stop chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case a.cur = <-a.capture.records:
			a.safeProcess(&a.cur)
		default:
			return
		}
	}
}

// safeProcess keeps a collaborator's panic on hostile input from taking the whole proxy
// down: odac-proxy is respawned without backoff, so a panic any visitor can trigger
// would become an outage. The record is lost and counted instead.
func (a *Aggregator) safeProcess(rec *Record) {
	defer func() {
		if r := recover(); r != nil {
			report.Recovered(r)
			if a.panics.Add(1) == 1 {
				a.deps.Logf("[Analytics] Record dropped after a panic: %v", r)
			}
		}
	}()
	a.process(rec)
}

func (a *Aggregator) process(rec *Record) {
	a.records.Add(1)
	ev := &a.ev
	*ev = Event{Record: rec, Site: rec.Site}

	host := NormalizeHost(rec.Host)
	if ev.Site == "" && len(host) <= maxHostBytes {
		ev.Site = a.deps.Sites.Site(host)
	}
	if ev.Site == "" {
		a.unrouted.Add(1)
	}

	ev.Addr = rec.ClientAddr()
	ev.Agent = a.deps.Agents.Parse(rec.UserAgent)
	if ev.Agent.Bot {
		a.bots.Add(1)
		if ev.Site != "" {
			// Country only (D23): a bot row never carries a region, a city or a hash.
			ev.Country = a.deps.Geo.Locate(ev.Addr).Country
		}
	}

	enabled := ev.Site != "" && a.deps.Policy.Pageviews(ev.Site)
	if IsPageview(rec, ev.Agent.Bot, enabled) {
		a.pageviews.Add(1)
		ev.Pageview = a.pageview(ev, host)
	}

	if a.deps.Sink != nil {
		a.deps.Sink.Observe(ev)
	}
}

func (a *Aggregator) pageview(ev *Event, host string) *Pageview {
	rec := ev.Record
	utm := ParseUTM(rec.RawQuery)
	geo := a.deps.Geo.Locate(ev.Addr)
	visitor := a.deps.Hasher.Visitor(ev.Site, ev.Addr, rec.UserAgent, rec.Start)
	a.pv = Pageview{
		T:              rec.Start.UnixMilli(),
		Site:           ev.Site,
		Path:           SanitizePath(rec.Path),
		Referrer:       SanitizeReferrer(rec.Referer, host, ev.Site),
		UTMSource:      utm.Source,
		UTMMedium:      utm.Medium,
		UTMCampaign:    utm.Campaign,
		UTMTerm:        utm.Term,
		UTMContent:     utm.Content,
		Country:        geo.Country,
		Region:         geo.Region,
		City:           geo.City,
		Lang:           PrimaryLanguage(rec.AcceptLanguage),
		Device:         ev.Agent.Device,
		OS:             ev.Agent.OS,
		OSVersion:      ev.Agent.OSVersion,
		Browser:        ev.Agent.Browser,
		BrowserVersion: ev.Agent.BrowserVersion,
		Visitor:        visitor,
		Visit:          a.deps.Visits.Visit(visitor, rec.Start),
		Status:         rec.Status,
		DurationMS:     rec.Duration.Milliseconds(),
	}
	return &a.pv
}

type noSites struct{}

func (noSites) Site(string) string { return "" }

type allPageviews struct{}

func (allPageviews) Pageviews(string) bool { return true }

type noAgents struct{}

func (noAgents) Parse(string) Agent { return Agent{} }

type noGeo struct{}

func (noGeo) Locate(netip.Addr) Geo { return Geo{} }

type noHasher struct{}

func (noHasher) Visitor(string, netip.Addr, string, time.Time) uint64 { return 0 }

type noVisits struct{}

func (noVisits) Visit(uint64, time.Time) uint64 { return 0 }
