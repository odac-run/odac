package analytics

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/gzip"

	"odac/internal/filelock"
)

const (
	// DefaultSpoolBytes caps the spool on disk (§9.8).
	DefaultSpoolBytes = 64 << 20

	// DefaultSpoolAge caps how long a batch waits for the hub (§9.8): past it the hub would
	// refuse its rows as too old anyway.
	DefaultSpoolAge = 48 * time.Hour

	// ResendAfter is how long a sent batch waits for its ack before it is sent again (§9.7).
	ResendAfter = 5 * time.Minute

	// spoolMode keeps the spool private: it holds visitor hashes.
	spoolDirMode  = 0o700
	spoolFileMode = 0o600

	stateNew  = 'n' // never sent: may still take more rows
	stateSent = 's' // sent at least once: immutable, the hub may hold its id

	// joinWindow is how long a batch keeps taking drains. While the hub is away nothing
	// renames it, and the age cap drops a whole file at once: a batch spanning days would
	// take fresh rows down with old ones.
	joinWindow = 10 * time.Minute

	// staleTemp is when a temporary file is a crash leftover rather than a write in progress.
	staleTemp = time.Hour
)

// spoolEntry is one batch on disk. Its name carries everything the spool decides by, so
// a scan never opens a file:
// <created ms>-<id>-<state>-<body bytes>-<pageviews>-<rows>-<dropped pageviews>-<dropped rows>.gz
// An evicted batch counts its rows and the drops it was carrying into the next batch.
type spoolEntry struct {
	name      string
	created   int64 // unix ms of the first rows, the age the 48 h cap reads
	id        string
	state     byte
	raw       int // body bytes before compression
	pageviews uint64
	rows      uint64
	dropped   Dropped
	size      int64 // bytes on disk
}

func (e *spoolEntry) fileName() string {
	return fmt.Sprintf("%013d-%s-%c-%d-%d-%d-%d-%d.gz", e.created, e.id, e.state, e.raw, e.pageviews, e.rows,
		e.dropped.Pageviews, e.dropped.Health)
}

func parseEntryName(name string) (spoolEntry, bool) {
	base, ok := strings.CutSuffix(name, ".gz")
	if !ok {
		return spoolEntry{}, false
	}
	f := strings.Split(base, "-")
	if len(f) != 8 || len(f[2]) != 1 || (f[2][0] != stateNew && f[2][0] != stateSent) || !validID(f[1]) {
		return spoolEntry{}, false
	}
	e := spoolEntry{name: name, id: f[1], state: f[2][0]}
	var errs [7]error
	e.created, errs[0] = strconv.ParseInt(f[0], 10, 64)
	e.raw, errs[1] = strconv.Atoi(f[3])
	e.pageviews, errs[2] = strconv.ParseUint(f[4], 10, 64)
	e.rows, errs[3] = strconv.ParseUint(f[5], 10, 64)
	e.dropped.Pageviews, errs[4] = strconv.ParseUint(f[6], 10, 64)
	e.dropped.Health, errs[5] = strconv.ParseUint(f[7], 10, 64)
	for _, err := range errs {
		if err != nil {
			return spoolEntry{}, false
		}
	}
	return e, true
}

// validID is the contract's batch id: 16 to 32 of [A-Za-z0-9] (§9.6).
func validID(id string) bool {
	if len(id) < 16 || len(id) > 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// newID returns 26 random characters of [A-Z2-7] from crypto/rand.
func newID() string { return rand.Text() }

// SpoolItem is a batch ready to send: its id and its gzipped body.
type SpoolItem struct {
	ID   string
	Body []byte
}

// SpoolOptions tune a Spool. Zero values take the defaults.
type SpoolOptions struct {
	MaxBytes int64
	MaxAge   time.Duration
	MaxBatch int
	Now      func() time.Time
}

// Spool keeps batches on disk until the hub acks them (§9.8): one gzipped body per file,
// bounded in bytes and age, oldest dropped first and counted in the next batch.
//
// The newest unsent batch keeps taking drains until it would pass MaxBatch, so the spool
// grows by about one file per send tick, not one per drain. A batch is renamed to its sent
// state before it goes out and never changes after that: the hub may hold its id, and the
// same id with other rows would lose them to its dedupe.
//
// Every operation runs under a mutex and an exclusive file lock on the directory, because
// the outgoing server of an update writes its final drain while the new one reads.
type Spool struct {
	dir      string
	maxBytes int64
	maxAge   time.Duration
	maxBatch int
	now      func() time.Time

	mu      sync.Mutex
	sent    map[string]time.Time // id -> last send; missing for a sent file means due
	pending Dropped              // evicted since the last write
	open    *openBatch           // the newest unsent batch as last written by this process
}

type openBatch struct {
	name string
	raw  *Raw
}

// NewSpool creates a spool in dir. The directory is created on first use.
func NewSpool(dir string, opts SpoolOptions) *Spool {
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = DefaultSpoolBytes
	}
	if opts.MaxAge <= 0 {
		opts.MaxAge = DefaultSpoolAge
	}
	if opts.MaxBatch <= 0 {
		opts.MaxBatch = MaxBatchBytes
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Spool{
		dir: dir, maxBytes: opts.MaxBytes, maxAge: opts.MaxAge, maxBatch: opts.MaxBatch, now: opts.Now,
		sent: map[string]time.Time{},
	}
}

// lock takes the mutex and the directory's file lock; the returned function releases both.
func (s *Spool) lock() (func(), error) {
	s.mu.Lock()
	if err := os.MkdirAll(s.dir, spoolDirMode); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	unlock, err := filelock.Lock(filepath.Join(s.dir, ".lock"))
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	return func() {
		unlock()
		s.mu.Unlock()
	}, nil
}

// scan lists the batches oldest first. Leftovers are cleaned on the way: stale temporary
// files, and the older copy of an id a crash left twice (a merge renames its new file in
// before it removes the old one, and the new one holds every row of the old).
func (s *Spool) scan() []spoolEntry {
	des, err := os.ReadDir(s.dir)
	if err != nil {
		return nil
	}
	now := s.now()
	byID := map[string]int{}
	out := make([]spoolEntry, 0, len(des))
	for _, de := range des {
		name := de.Name()
		if strings.HasPrefix(name, ".tmp-") {
			if info, err := de.Info(); err == nil && now.Sub(info.ModTime()) > staleTemp {
				os.Remove(filepath.Join(s.dir, name))
			}
			continue
		}
		e, ok := parseEntryName(name)
		if !ok {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		e.size = info.Size()
		if i, dup := byID[e.id]; dup {
			keep, drop := out[i], e
			if e.raw > keep.raw || (e.raw == keep.raw && e.state == stateSent) {
				keep, drop = e, keep
			}
			os.Remove(filepath.Join(s.dir, drop.name))
			out[i] = keep
			continue
		}
		byID[e.id] = len(out)
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b spoolEntry) int {
		if c := cmp.Compare(a.created, b.created); c != 0 {
			return c
		}
		return strings.Compare(a.id, b.id)
	})
	return out
}

// evict removes an entry and counts what it held into the next batch.
func (s *Spool) evict(e spoolEntry) {
	if err := os.Remove(filepath.Join(s.dir, e.name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	s.pending.Pageviews += e.pageviews
	s.pending.Health += e.rows
	s.pending.add(e.dropped)
	delete(s.sent, e.id)
	if s.open != nil && s.open.name == e.name {
		s.open = nil
	}
}

// expire drops entries past the age cap. Caller holds the lock.
func (s *Spool) expire(entries []spoolEntry) []spoolEntry {
	cutoff := s.now().Add(-s.maxAge).UnixMilli()
	kept := entries[:0]
	for _, e := range entries {
		if e.created < cutoff {
			s.evict(e)
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

// Expire applies the age cap without writing, for the ticks that have nothing to write.
func (s *Spool) Expire() error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	s.expire(s.scan())
	return nil
}

// Write adds a drain to the spool, with everything evicted since the previous write
// counted in its drop counters. It joins the newest unsent batch while the result stays
// within MaxBatch, else starts new batches; then the size cap drops the oldest batches.
func (s *Spool) Write(r *Raw) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()

	entries := s.expire(s.scan())
	r.Dropped.add(s.pending)
	s.pending = Dropped{}
	if r.empty() {
		return nil
	}

	var written []spoolEntry
	if n := len(entries); n > 0 && entries[n-1].state == stateNew && s.now().UnixMilli()-entries[n-1].created < joinWindow.Milliseconds() {
		if e, ok := s.join(entries[n-1], r); ok {
			entries[n-1] = e
			written = append(written, e)
		}
	}
	if written == nil {
		created := s.now().UnixMilli()
		if n := len(entries); n > 0 && entries[n-1].created >= created {
			created = entries[n-1].created + 1
		}
		parts := r.split(s.maxBatch)
		for i, part := range parts {
			e, err := s.writeEntry(spoolEntry{created: created, id: newID(), state: stateNew}, part, "")
			if err != nil {
				// The proxy cleared its buffer: what is not on disk is a drop.
				for _, lost := range parts[i:] {
					s.pending.Pageviews += uint64(len(lost.Pageviews))
					s.pending.Health += lost.rows()
					s.pending.add(lost.Dropped)
				}
				return err
			}
			entries = append(entries, e)
			written = append(written, e)
			s.open = &openBatch{name: e.name, raw: part}
			created++
		}
	}
	s.enforceSize(entries)
	return nil
}

// join merges r into the unsent entry last when the merged body stays within MaxBatch.
func (s *Spool) join(last spoolEntry, r *Raw) (spoolEntry, bool) {
	var base *Raw
	if s.open != nil && s.open.name == last.name {
		base = s.open.raw
	} else {
		b, err := s.readRaw(last.name)
		if err != nil {
			return spoolEntry{}, false
		}
		base = b
	}
	merged := &Raw{}
	merged.merge(base)
	merged.merge(r)
	if len(merged.encode()) > s.maxBatch {
		return spoolEntry{}, false
	}
	e, err := s.writeEntry(spoolEntry{created: last.created, id: last.id, state: stateNew}, merged, last.name)
	if err != nil {
		return spoolEntry{}, false
	}
	s.open = &openBatch{name: e.name, raw: merged}
	return e, true
}

// enforceSize drops the oldest entries until the spool fits MaxBytes.
func (s *Spool) enforceSize(entries []spoolEntry) {
	var total int64
	for _, e := range entries {
		total += e.size
	}
	for i := 0; total > s.maxBytes && i < len(entries); i++ {
		s.evict(entries[i])
		total -= entries[i].size
	}
}

// writeEntry writes r as e (tmp, fsync, rename) and removes replaces, the file it supersedes.
func (s *Spool) writeEntry(e spoolEntry, r *Raw, replaces string) (spoolEntry, error) {
	body := r.encode()
	var gz bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&gz, gzip.DefaultCompression)
	zw.Write(body)
	if err := zw.Close(); err != nil {
		return e, err
	}
	e.raw = len(body)
	e.pageviews = uint64(len(r.Pageviews))
	e.rows = r.rows()
	e.dropped = r.Dropped
	e.size = int64(gz.Len())
	e.name = e.fileName()

	tmp := filepath.Join(s.dir, ".tmp-"+e.id)
	if err := writeFileSync(tmp, gz.Bytes(), spoolFileMode); err != nil {
		os.Remove(tmp)
		return e, err
	}
	if err := os.Rename(tmp, filepath.Join(s.dir, e.name)); err != nil {
		os.Remove(tmp)
		return e, err
	}
	if replaces != "" && replaces != e.name {
		os.Remove(filepath.Join(s.dir, replaces))
	}
	syncDir(s.dir)
	return e, nil
}

func (s *Spool) readRaw(name string) (*Raw, error) {
	body, err := s.readBody(name)
	if err != nil {
		return nil, err
	}
	return parseRaw(body)
}

// readBody returns a batch's uncompressed body, read no further than MaxBatch.
func (s *Spool) readBody(name string) ([]byte, error) {
	f, err := os.Open(filepath.Join(s.dir, name))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	body, err := io.ReadAll(io.LimitReader(zr, int64(s.maxBatch)+1))
	if err != nil {
		return nil, err
	}
	if len(body) > s.maxBatch {
		return nil, errors.New("spooled batch over the size cap")
	}
	return body, nil
}

// Due returns up to max batches to send, oldest first: every unsent one, and every sent
// one whose ack has not come within ResendAfter (or whose send time this process does not
// know, after a restart). An unsent batch is renamed to the sent state here, before it
// leaves, so no later drain can join it. A file that cannot be read is dropped and counted.
func (s *Spool) Due(max int) ([]SpoolItem, error) {
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()

	now := s.now()
	entries := s.expire(s.scan())
	s.forgetGone(entries)
	var out []SpoolItem
	for _, e := range entries {
		if len(out) >= max {
			break
		}
		if e.state == stateSent {
			if at, ok := s.sent[e.id]; ok && now.Sub(at) < ResendAfter {
				continue
			}
		}
		body, err := os.ReadFile(filepath.Join(s.dir, e.name))
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				s.evict(e)
			}
			continue
		}
		if e.state == stateNew {
			sent := e
			sent.state = stateSent
			sent.name = sent.fileName()
			if err := os.Rename(filepath.Join(s.dir, e.name), filepath.Join(s.dir, sent.name)); err != nil {
				continue
			}
			if s.open != nil && s.open.name == e.name {
				s.open = nil
			}
		}
		out = append(out, SpoolItem{ID: e.id, Body: body})
	}
	return out, nil
}

// forgetGone drops the send times of batches no longer on disk: the other server of an
// update overlap can ack or evict a batch this one sent, and the map must not outgrow the
// spool. Caller holds the lock.
func (s *Spool) forgetGone(entries []spoolEntry) {
	if len(s.sent) == 0 {
		return
	}
	present := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		present[e.id] = struct{}{}
	}
	for id := range s.sent {
		if _, ok := present[id]; !ok {
			delete(s.sent, id)
		}
	}
}

// MarkSent records that a batch went out, which starts its ack timer.
func (s *Spool) MarkSent(id string) {
	s.mu.Lock()
	s.sent[id] = s.now()
	s.mu.Unlock()
}

// Ack deletes the acked batches and returns how many it found.
func (s *Spool) Ack(ids []string) (int, error) {
	want := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		want[id] = struct{}{}
	}
	unlock, err := s.lock()
	if err != nil {
		return 0, err
	}
	defer unlock()
	n := 0
	for _, e := range s.scan() {
		if _, ok := want[e.id]; !ok {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, e.name)); err == nil || errors.Is(err, os.ErrNotExist) {
			n++
			delete(s.sent, e.id)
			if s.open != nil && s.open.name == e.name {
				s.open = nil
			}
		}
	}
	return n, nil
}

// writeFileSync writes data to a new file and fsyncs it.
func writeFileSync(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// syncDir makes a rename durable. Best effort: some filesystems refuse fsync on a directory.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
}
