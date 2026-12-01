package analytics

import (
	"cmp"
	"encoding/json"
	"io"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// BatchVersion is the "v" of a drained batch (§9.6).
	BatchVersion = 1

	// DefaultMaxPageviews bounds the pageviews waiting for a drain. odac-server drains
	// every 10 s; the bound only bites when nobody drains (D15), and then the rest is
	// dropped and counted. A buffered pageview costs about 300 bytes.
	DefaultMaxPageviews = 65536

	// DefaultMaxRows bounds the health, 404 and bot rows waiting for a drain together.
	DefaultMaxRows = 65536

	// maxPathsPerBucket bounds the distinct paths one site's bucket counts on its own;
	// past it, new paths go straight to the "*" row. Scanners request endless paths.
	maxPathsPerBucket = 4096

	// maxOpenPaths bounds the distinct paths of every open bucket together.
	maxOpenPaths = 100_000

	// maxPairsPerBucket bounds the (path, referrer) pairs one bucket counts for 404s.
	maxPairsPerBucket = 4096

	// bucketGrace keeps a bucket open after it ends, for records still in the capture
	// queue (drained every 20 ms) when it does.
	bucketGrace = 5 * time.Second

	// sweepEvery is how often recording closes finished buckets.
	sweepEvery = int64(time.Second / time.Millisecond)

	// RestPath is the health row of the paths outside a bucket's top (§9.6).
	RestPath = "*"

	// StatusNoResponse is the health status of a request that ended without one (the
	// handler died, Record.Status 0), as nginx's "client closed request" (§9.6 amendment).
	StatusNoResponse = 499
)

// LatencyBounds are the upper bounds of the health latency histogram (§9.6); the last
// bucket is everything slower.
var LatencyBounds = [...]time.Duration{
	10 * time.Millisecond, 25 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond,
	250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2500 * time.Millisecond, 5 * time.Second,
}

// HealthRow counts one site's responses of one path, status and kind in one bucket
// (§9.6). DurationMS is the sum over Count requests.
type HealthRow struct {
	T          int64                          `json:"t"`
	Bucket     int                            `json:"bucket"`
	Site       string                         `json:"site"`
	Path       string                         `json:"path"`
	Status     int                            `json:"status"`
	Kind       string                         `json:"kind"`
	Count      uint64                         `json:"count"`
	Bytes      uint64                         `json:"bytes"`
	DurationMS int64                          `json:"duration_ms"`
	Latency    [len(LatencyBounds) + 1]uint64 `json:"latency"`
}

// NotFoundRow counts one (path, referrer) pair answered 404 in one bucket (§9.6).
type NotFoundRow struct {
	T        int64  `json:"t"`
	Bucket   int    `json:"bucket"`
	Site     string `json:"site"`
	Path     string `json:"path"`
	Referrer string `json:"referrer"`
	Count    uint64 `json:"count"`
}

// BotRow counts one named bot's requests to a site in one bucket (§9.6).
type BotRow struct {
	T      int64  `json:"t"`
	Bucket int    `json:"bucket"`
	Site   string `json:"site"`
	Group  string `json:"group"`
	Name   string `json:"name"`
	Count  uint64 `json:"count"`
}

// Dropped counts what was lost since the previous drain (§9.6). Health counts lost
// health, 404 and bot rows plus records the capture queue dropped before they were
// processed (each of those also cost its health count).
type Dropped struct {
	Pageviews uint64 `json:"pageviews"`
	Health    uint64 `json:"health"`
}

// Batch is what one drain returns: the body of an analytics.batch (§9.6) before
// odac-server compresses, spools and splits it.
type Batch struct {
	V         int           `json:"v"`
	Pageviews []Pageview    `json:"pageviews"`
	Health    []HealthRow   `json:"health"`
	NotFound  []NotFoundRow `json:"notfound"`
	Bots      []BotRow      `json:"bots"`
	Dropped   Dropped       `json:"dropped"`
}

// SiteConfig gives a site's analytics setting. Settings implements it.
type SiteConfig interface {
	Site(site string) SiteSettings
}

// CollectorOptions tune a Collector. Zero values take the defaults.
type CollectorOptions struct {
	MaxPageviews int
	MaxRows      int
	// QueueDropped reports the capture queue's running drop count (Capture.Dropped).
	QueueDropped func() uint64
	// Now is the clock drains close buckets by (time.Now).
	Now func() time.Time
}

type bucketKey struct {
	site  string
	start int64 // unix ms
	size  int   // seconds
}

type rowKey struct {
	status int
	kind   string
}

type healthStats struct {
	rowKey
	count, bytes uint64
	dur          time.Duration
	latency      [len(LatencyBounds) + 1]uint64
}

func (h *healthStats) add(bytes int64, d time.Duration) {
	h.count++
	if bytes > 0 {
		h.bytes += uint64(bytes)
	}
	if d > 0 {
		h.dur += d
	}
	i := 0
	for i < len(LatencyBounds) && d > LatencyBounds[i] {
		i++
	}
	h.latency[i]++
}

func (h *healthStats) merge(o *healthStats) {
	h.count += o.count
	h.bytes += o.bytes
	h.dur += o.dur
	for i := range h.latency {
		h.latency[i] += o.latency[i]
	}
}

type pathStats struct {
	path  string
	total uint64
	rows  []healthStats // usually one: a path answers with one status and kind
}

type pairKey struct {
	path, referrer string
}

type botKey struct {
	group, name string
}

type bucket struct {
	key   bucketKey
	top   int
	paths map[string]*pathStats
	rest  []healthStats
	pairs map[pairKey]uint64
	bots  map[botKey]uint64
}

func findRow(rows []healthStats, k rowKey) *healthStats {
	for i := range rows {
		if rows[i].rowKey == k {
			return &rows[i]
		}
	}
	return nil
}

func addRow(rows *[]healthStats, k rowKey, bytes int64, d time.Duration) {
	r := findRow(*rows, k)
	if r == nil {
		*rows = append(*rows, healthStats{rowKey: k})
		r = &(*rows)[len(*rows)-1]
	}
	r.add(bytes, d)
}

// Collector is the aggregator's Sink: it turns events into the §9.6 rows and keeps them
// in bounded buffers until odac-server drains them (D15). Only sanitized, coarse values
// enter it, and every string it keeps is its own copy, never one pointing into a request.
type Collector struct {
	sites        SiteConfig
	maxPageviews int
	maxRows      int
	queueDropped func() uint64
	now          func() time.Time

	mu         sync.Mutex
	open       map[bucketKey]*bucket
	openPaths  int
	nextSweep  int64
	out        Batch
	rows       int
	lastQueued uint64
}

// NewCollector creates a collector reading per-site settings from sites.
func NewCollector(sites SiteConfig, opts CollectorOptions) *Collector {
	if opts.MaxPageviews <= 0 {
		opts.MaxPageviews = DefaultMaxPageviews
	}
	if opts.MaxRows <= 0 {
		opts.MaxRows = DefaultMaxRows
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.QueueDropped == nil {
		opts.QueueDropped = func() uint64 { return 0 }
	}
	return &Collector{
		sites:        sites,
		maxPageviews: opts.MaxPageviews,
		maxRows:      opts.MaxRows,
		queueDropped: opts.QueueDropped,
		now:          opts.Now,
		open:         map[bucketKey]*bucket{},
		lastQueued:   opts.QueueDropped(),
	}
}

// Observe implements Sink. It runs on the aggregator goroutine; the record's raw address
// and User-Agent are read through ev and never stored.
func (c *Collector) Observe(ev *Event) {
	if ev.Site == "" {
		return
	}
	ss := c.sites.Site(ev.Site)
	if !ss.On {
		return
	}
	rec := ev.Record
	endMS := rec.Start.Add(rec.Duration).UnixMilli()
	size := ss.Bucket
	span := int64(size) * 1000
	key := bucketKey{site: ev.Site, start: endMS - mod(endMS, span), size: size}

	var p string
	if ev.Pageview != nil {
		p = ev.Pageview.Path
	} else {
		p = SanitizePath(rec.Path)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if ev.Pageview != nil {
		if len(c.out.Pageviews) >= c.maxPageviews {
			c.out.Dropped.Pageviews++
		} else {
			c.out.Pageviews = append(c.out.Pageviews, ownPageview(ev.Pageview))
		}
	}

	b := c.open[key]
	if b == nil {
		b = &bucket{key: bucketKey{site: strings.Clone(ev.Site), start: key.start, size: size}, top: ss.Top}
		c.open[b.key] = b
	}
	status := rec.Status
	if status == 0 {
		status = StatusNoResponse
	}
	if status >= 100 && status <= 599 {
		c.addHealth(b, p, rowKey{status: status, kind: kindOf(rec.ContentType, p)}, rec.Bytes, rec.Duration)
	}
	if status == 404 && !ev.Agent.Bot {
		c.addNotFound(b, p, NotFoundReferrer(rec.Referer, NormalizeHost(rec.Host), ev.Site))
	}
	if ev.Agent.Bot && ev.Agent.BotName != "" {
		if b.bots == nil {
			b.bots = map[botKey]uint64{}
		}
		b.bots[botKey{ev.Agent.BotGroup, ev.Agent.BotName}]++
	}

	if endMS >= c.nextSweep {
		c.closeDue(endMS)
		c.nextSweep = endMS + sweepEvery
	}
}

func mod(a, b int64) int64 {
	m := a % b
	if m < 0 {
		m += b
	}
	return m
}

func (c *Collector) addHealth(b *bucket, p string, k rowKey, bytes int64, d time.Duration) {
	ps := b.paths[p]
	if ps == nil {
		if len(b.paths) >= maxPathsPerBucket || c.openPaths >= maxOpenPaths {
			addRow(&b.rest, k, bytes, d)
			return
		}
		if b.paths == nil {
			b.paths = map[string]*pathStats{}
		}
		ps = &pathStats{path: strings.Clone(p)}
		b.paths[ps.path] = ps
		c.openPaths++
	}
	ps.total++
	addRow(&ps.rows, k, bytes, d)
}

func (c *Collector) addNotFound(b *bucket, p, referrer string) {
	k := pairKey{p, referrer}
	if n, ok := b.pairs[k]; ok {
		b.pairs[k] = n + 1
		return
	}
	if len(b.pairs) >= maxPairsPerBucket {
		return
	}
	if b.pairs == nil {
		b.pairs = map[pairKey]uint64{}
	}
	b.pairs[pairKey{strings.Clone(p), strings.Clone(referrer)}] = 1
}

// ownPageview copies a pageview with strings of its own: sanitizing returns substrings
// of the request when nothing needed cleaning, and a buffered pageview must not keep a
// header (a full Referer URL) alive.
func ownPageview(pv *Pageview) Pageview {
	cp := *pv
	for _, s := range []*string{
		&cp.Site, &cp.Path, &cp.Referrer, &cp.UTMSource, &cp.UTMMedium, &cp.UTMCampaign,
		&cp.UTMTerm, &cp.UTMContent, &cp.Lang,
	} {
		*s = strings.Clone(*s)
	}
	return cp
}

// closeDue emits every bucket that ended more than bucketGrace before nowMS.
func (c *Collector) closeDue(nowMS int64) {
	grace := bucketGrace.Milliseconds()
	for k, b := range c.open {
		if nowMS >= k.start+int64(k.size)*1000+grace {
			c.emit(b)
			c.openPaths -= len(b.paths)
			delete(c.open, k)
		}
	}
}

func (c *Collector) rowRoom() bool {
	if c.rows >= c.maxRows {
		c.out.Dropped.Health++
		return false
	}
	c.rows++
	return true
}

// emit turns a closed bucket into rows: its top paths by request count keep their own
// health rows, the rest fold into RestPath; the top pairs keep their 404 rows.
func (c *Collector) emit(b *bucket) {
	t, size, site := b.key.start, b.key.size, b.key.site

	paths := make([]*pathStats, 0, len(b.paths))
	for _, ps := range b.paths {
		paths = append(paths, ps)
	}
	slices.SortFunc(paths, func(x, y *pathStats) int {
		if c := cmp.Compare(y.total, x.total); c != 0 {
			return c
		}
		return strings.Compare(x.path, y.path)
	})
	healthRow := func(p string, h *healthStats) {
		if !c.rowRoom() {
			return
		}
		c.out.Health = append(c.out.Health, HealthRow{
			T: t, Bucket: size, Site: site, Path: p, Status: h.status, Kind: h.kind,
			Count: h.count, Bytes: h.bytes, DurationMS: h.dur.Milliseconds(), Latency: h.latency,
		})
	}
	for i, ps := range paths {
		if i < b.top {
			for j := range ps.rows {
				healthRow(ps.path, &ps.rows[j])
			}
			continue
		}
		for j := range ps.rows {
			r := &ps.rows[j]
			if dst := findRow(b.rest, r.rowKey); dst != nil {
				dst.merge(r)
			} else {
				b.rest = append(b.rest, *r)
			}
		}
	}
	for j := range b.rest {
		healthRow(RestPath, &b.rest[j])
	}

	if len(b.pairs) > 0 {
		type pair struct {
			pairKey
			n uint64
		}
		pairs := make([]pair, 0, len(b.pairs))
		for k, n := range b.pairs {
			pairs = append(pairs, pair{k, n})
		}
		slices.SortFunc(pairs, func(x, y pair) int {
			if c := cmp.Compare(y.n, x.n); c != 0 {
				return c
			}
			if c := strings.Compare(x.path, y.path); c != 0 {
				return c
			}
			return strings.Compare(x.referrer, y.referrer)
		})
		for _, p := range pairs[:min(len(pairs), b.top)] {
			if c.rowRoom() {
				c.out.NotFound = append(c.out.NotFound, NotFoundRow{T: t, Bucket: size, Site: site, Path: p.path, Referrer: p.referrer, Count: p.n})
			}
		}
	}

	for k, n := range b.bots {
		if c.rowRoom() {
			c.out.Bots = append(c.out.Bots, BotRow{T: t, Bucket: size, Site: site, Group: k.group, Name: k.name, Count: n})
		}
	}
}

// Drain returns everything collected since the previous drain and clears it: pageviews,
// the rows of every bucket that has ended (open buckets keep counting and come with a
// later drain) and the drop counters. The slices are never nil, so they encode as [].
func (c *Collector) Drain() *Batch {
	now := c.now().UnixMilli()
	queued := c.queueDropped()

	c.mu.Lock()
	c.closeDue(now)
	b := c.out
	c.out = Batch{}
	c.rows = 0
	b.Dropped.Health += queued - c.lastQueued
	c.lastQueued = queued
	c.mu.Unlock()

	b.V = BatchVersion
	if b.Pageviews == nil {
		b.Pageviews = []Pageview{}
	}
	if b.Health == nil {
		b.Health = []HealthRow{}
	}
	if b.NotFound == nil {
		b.NotFound = []NotFoundRow{}
	}
	if b.Bots == nil {
		b.Bots = []BotRow{}
	}
	return &b
}

// WriteDrain drains and writes the batch as JSON, the /analytics/drain answer. Encoding
// runs after the lock is released, so recording never waits for the socket.
func (c *Collector) WriteDrain(w io.Writer) error {
	return json.NewEncoder(w).Encode(c.Drain())
}

// kindOf classifies a response for the health counters (§9.6) by its Content-Type, or by
// the path's extension when it has none (a 304 or a bodiless error).
func kindOf(contentType, p string) string {
	mt, _, _ := strings.Cut(contentType, ";")
	mt = strings.TrimSpace(mt)
	if mt != "" {
		return kindOfMediaType(mt)
	}
	switch strings.ToLower(path.Ext(p)) {
	case ".html", ".htm":
		return "html"
	case ".js", ".mjs":
		return "js"
	case ".css":
		return "css"
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".svg", ".ico", ".bmp":
		return "img"
	case ".woff", ".woff2", ".ttf", ".otf", ".eot":
		return "font"
	case ".json":
		return "json"
	case ".mp4", ".webm", ".mp3", ".ogg", ".wav", ".m4a", ".mov", ".m3u8", ".ts":
		return "media"
	}
	return "other"
}

func kindOfMediaType(mt string) string {
	typ, sub, _ := strings.Cut(mt, "/")
	switch {
	case strings.EqualFold(mt, "text/html"), strings.EqualFold(mt, "application/xhtml+xml"):
		return "html"
	case strings.EqualFold(mt, "text/css"):
		return "css"
	case containsFold(sub, "javascript"), containsFold(sub, "ecmascript"):
		return "js"
	case strings.EqualFold(sub, "json"), len(sub) > 5 && strings.EqualFold(sub[len(sub)-5:], "+json"):
		return "json"
	case strings.EqualFold(typ, "image"):
		return "img"
	case strings.EqualFold(typ, "font"), containsFold(sub, "font-"), containsFold(sub, "woff"):
		return "font"
	case strings.EqualFold(typ, "audio"), strings.EqualFold(typ, "video"), containsFold(sub, "mpegurl"):
		return "media"
	}
	return "other"
}
