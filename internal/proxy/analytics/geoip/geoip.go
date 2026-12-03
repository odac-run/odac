// Package geoip resolves a visitor address to a coarse location (country, region, city)
// from a MaxMind DB format file (DB-IP IP to City Lite, D12). The file is memory-mapped
// and swapped without a restart when the configured path changes or the file at that path
// is replaced. A missing or unreadable file means an empty location, never a failure:
// geolocation is an enrichment, and the proxy must keep serving without it.
package geoip

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"

	"odac/internal/proxy/analytics"
)

const (
	// DefaultPollInterval is how often the file is checked for a replacement. odac-server
	// renames a new release over the old one, which no config push announces.
	DefaultPollInterval = 30 * time.Second

	// DefaultCacheSize is how many records each cache generation keeps. A city record is
	// shared by many addresses, so a few thousand cover most visitors.
	DefaultCacheSize = 4096

	// MaxNameBytes bounds a region or city name, the hub's limit (§9.6).
	MaxNameBytes = 128
)

// record is the part of a City record analytics keeps. Decoding into fixed structs
// skips every other field (coordinates, postal codes, translations).
type record struct {
	City struct {
		Names struct {
			En string `maxminddb:"en"`
		} `maxminddb:"names"`
	} `maxminddb:"city"`
	Country struct {
		ISOCode string `maxminddb:"iso_code"`
	} `maxminddb:"country"`
	Subdivisions []struct {
		Names struct {
			En string `maxminddb:"en"`
		} `maxminddb:"names"`
	} `maxminddb:"subdivisions"`
}

// fileID tells a replaced file from the one already loaded.
type fileID struct {
	info os.FileInfo
}

func (f fileID) same(info os.FileInfo) bool {
	return f.info != nil && os.SameFile(f.info, info) && f.info.Size() == info.Size() &&
		f.info.ModTime().Equal(info.ModTime())
}

// Reader implements analytics.GeoLocator over a hot-swappable database file.
type Reader struct {
	logf      func(format string, args ...any)
	interval  time.Duration
	cacheSize int

	// mu guards the open database and the cache. Locate holds it for a lookup, so a swap
	// waits for the lookup in flight and the old mapping is never read after Close.
	mu   sync.Mutex
	db   *maxminddb.Reader
	cur  map[uintptr]analytics.Geo
	prev map[uintptr]analytics.Geo

	// Owned by the watcher goroutine.
	loaded   string
	loadedID fileID
	failed   string // path and mtime of the last file that failed, logged once

	pathMu sync.Mutex
	path   string

	nudge chan struct{}
	life  sync.Mutex
	stop  chan struct{}
	done  chan struct{}
}

// New creates a reader with no database. It loads nothing until Start and SetPath.
// logf may be nil (no logging).
func New(logf func(format string, args ...any)) *Reader {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Reader{
		logf:      logf,
		interval:  DefaultPollInterval,
		cacheSize: DefaultCacheSize,
		nudge:     make(chan struct{}, 1),
	}
}

// SetPath names the database file (an absolute path; anything else, or "", means no
// geolocation). The watcher loads it in the background, since opening and verifying a
// release reads the whole file and the caller is the control API.
func (r *Reader) SetPath(path string) {
	if path != "" && !filepath.IsAbs(path) {
		path = ""
	}
	if path != "" {
		path = filepath.Clean(path)
	}
	r.pathMu.Lock()
	changed := r.path != path
	r.path = path
	r.pathMu.Unlock()
	if changed {
		select {
		case r.nudge <- struct{}{}:
		default:
		}
	}
}

// Start launches the watcher goroutine. A second Start while running is a no-op.
func (r *Reader) Start() {
	r.life.Lock()
	defer r.life.Unlock()
	if r.stop != nil {
		return
	}
	r.stop = make(chan struct{})
	r.done = make(chan struct{})
	go r.watch(r.stop, r.done)
}

// Stop ends the watcher and closes the database.
func (r *Reader) Stop() {
	r.life.Lock()
	if r.stop != nil {
		close(r.stop)
		<-r.done
		r.stop, r.done = nil, nil
	}
	r.life.Unlock()
	r.swap(nil)
	r.loaded, r.loadedID = "", fileID{}
}

func (r *Reader) watch(stop, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	r.check()
	for {
		select {
		case <-stop:
			return
		case <-r.nudge:
		case <-ticker.C:
		}
		r.check()
	}
}

// check loads the configured file when it is not the one loaded. A file that fails to
// open or verify leaves the previous database in place: a broken release must not erase
// the locations a good one still gives. Only clearing the path empties it.
func (r *Reader) check() {
	r.pathMu.Lock()
	path := r.path
	r.pathMu.Unlock()

	if path == "" {
		if r.loaded != "" {
			r.swap(nil)
			r.loaded, r.loadedID = "", fileID{}
			r.logf("[Analytics GeoIP] Location lookups off")
		}
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		r.fail(path, "", err)
		return
	}
	if path == r.loaded && r.loadedID.same(info) {
		return
	}
	db, err := open(path)
	if err != nil {
		r.fail(path, info.ModTime().String(), err)
		return
	}
	r.swap(db)
	r.loaded, r.loadedID, r.failed = path, fileID{info}, ""
	r.logf("[Analytics GeoIP] Loaded %s (built %s)", filepath.Base(path), db.Metadata.BuildTime().UTC().Format(time.DateOnly))
}

func (r *Reader) fail(path, version string, err error) {
	key := path + "\x00" + version
	if r.failed == key {
		return
	}
	r.failed = key
	if errors.Is(err, os.ErrNotExist) {
		r.logf("[Analytics GeoIP] %s not found, locations stay empty", filepath.Base(path))
		return
	}
	r.logf("[Analytics GeoIP] %s unusable, keeping the previous database: %v", filepath.Base(path), err)
}

// Verify opens and walks a database file the way the reader does before it swaps one in,
// then closes it. odac-server checks a downloaded release with it before renaming the file
// into place, so the proxy never polls its way onto a file it would refuse.
func Verify(path string) error {
	db, err := open(path)
	if err != nil {
		return err
	}
	return db.Close()
}

// openDB is maxminddb.Open, a variable only so a test can make it panic.
var openDB = maxminddb.Open

// open maps the file and walks it whole once: a lookup on a malformed file could read
// garbage, and verifying here costs one pass off the request path. A panic in the reader
// becomes an error: the file stays in place, so a crash here would repeat on every
// respawn of the proxy, and on every GeoIP retry of odac-server, which verifies with it.
func open(path string) (db *maxminddb.Reader, err error) {
	defer func() {
		if r := recover(); r != nil {
			if db != nil {
				db.Close()
			}
			db, err = nil, fmt.Errorf("database reader failed: %v", r)
		}
	}()
	db, err = openDB(path)
	if err != nil {
		return nil, err
	}
	if err := db.Verify(); err != nil {
		db.Close()
		return nil, err
	}
	if db.Metadata.IPVersion != 6 && db.Metadata.IPVersion != 4 {
		db.Close()
		return nil, errors.New("unsupported IP version")
	}
	return db, nil
}

// swap installs db (nil for none) and closes the previous one once no lookup can be
// using it.
func (r *Reader) swap(db *maxminddb.Reader) {
	r.mu.Lock()
	old := r.db
	r.db = db
	r.cur, r.prev = nil, nil
	r.mu.Unlock()
	if old != nil {
		old.Close()
	}
}

// Locate implements analytics.GeoLocator. Records are cached by their offset in the
// file, so the names of a location already seen are not decoded (or allocated) again.
func (r *Reader) Locate(addr netip.Addr) analytics.Geo {
	if !addr.IsValid() || !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return analytics.Geo{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.db == nil {
		return analytics.Geo{}
	}
	if r.db.Metadata.IPVersion == 4 && !addr.Is4() {
		return analytics.Geo{}
	}
	res := r.db.Lookup(addr)
	if res.Err() != nil || !res.Found() {
		return analytics.Geo{}
	}
	off := res.Offset()
	if g, ok := r.cur[off]; ok {
		return g
	}
	g, ok := r.prev[off]
	if !ok {
		var rec record
		if err := res.Decode(&rec); err != nil {
			return analytics.Geo{}
		}
		g = toGeo(&rec)
	}
	if r.cur == nil || len(r.cur) >= r.cacheSize {
		r.prev, r.cur = r.cur, make(map[uintptr]analytics.Geo, min(r.cacheSize, 256))
	}
	r.cur[off] = g
	return g
}

func toGeo(rec *record) analytics.Geo {
	var g analytics.Geo
	if c := rec.Country.ISOCode; len(c) == 2 && upper(c[0]) && upper(c[1]) {
		g.Country = c
	} else {
		return g
	}
	if len(rec.Subdivisions) > 0 {
		g.Region = analytics.SanitizeText(rec.Subdivisions[0].Names.En, MaxNameBytes)
	}
	g.City = analytics.SanitizeText(rec.City.Names.En, MaxNameBytes)
	return g
}

func upper(c byte) bool { return c >= 'A' && c <= 'Z' }
