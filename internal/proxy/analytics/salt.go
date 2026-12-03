package analytics

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// SaltSize is the daily salt's length in bytes (§9.3).
	SaltSize = 32

	// saltFileSize is the persisted form: the UTC date it belongs to, then the salt.
	saltDateLen  = len(time.DateOnly)
	saltFileSize = saltDateLen + SaltSize

	secondsPerDay = 24 * 60 * 60
)

// unixDay is the UTC day number of t, the unit the salt and visits rotate on.
func unixDay(t time.Time) int64 {
	s := t.Unix()
	d := s / secondsPerDay
	if s < 0 && s%secondsPerDay != 0 {
		d--
	}
	return d
}

// Salt derives the daily visitor id (§9.3): the first 8 bytes of
// HMAC-SHA256(key = salt, site + "\x00" + ip + "\x00" + user agent). The salt is 32 random
// bytes per UTC day, persisted (tmp + rename, 0600) so a restart keeps the day's visitors,
// and replaced at the first record of a new day. It never leaves this type: no getter,
// no log line, no buffer. The old salt is overwritten in memory; the HMAC is computed by
// hand so its key schedule lives in arrays this type can wipe too.
//
// It implements VisitorHasher. Safe for concurrent use.
type Salt struct {
	path string
	logf func(format string, args ...any)
	rand io.Reader

	mu         sync.Mutex
	day        int64 // UTC day of key; -1 until the first call
	key        [SaltSize]byte
	ipad, opad [sha256.BlockSize]byte
	inner      hash.Hash
	outer      hash.Hash
	msg        []byte
	sum        [sha256.Size]byte
	warned     bool
}

// NewSalt creates the hasher. path is where the day's salt is kept ("" keeps it in memory
// only); logf may be nil. Nothing is read or generated until the first Visitor call.
func NewSalt(path string, logf func(format string, args ...any)) *Salt {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Salt{
		path:  path,
		logf:  logf,
		rand:  rand.Reader,
		day:   -1,
		inner: sha256.New(),
		outer: sha256.New(),
	}
}

// Visitor implements VisitorHasher. at decides the day: a later day rotates the salt, an
// earlier one (a record that finished after midnight but started before) is hashed with
// the current salt, since the old one no longer exists.
func (s *Salt) Visitor(site string, addr netip.Addr, userAgent string, at time.Time) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if day := unixDay(at); day > s.day {
		s.rotate(day)
	}
	s.msg = append(s.msg[:0], site...)
	s.msg = append(s.msg, 0)
	if addr.IsValid() {
		s.msg = addr.AppendTo(s.msg)
	}
	s.msg = append(s.msg, 0)
	s.msg = append(s.msg, userAgent...)

	s.inner.Reset()
	s.inner.Write(s.ipad[:])
	s.inner.Write(s.msg)
	inner := s.inner.Sum(s.sum[:0])
	s.outer.Reset()
	s.outer.Write(s.opad[:])
	s.outer.Write(inner)
	out := s.outer.Sum(s.sum[:0])
	v := binary.BigEndian.Uint64(out)
	clear(s.sum[:])
	clear(s.msg)
	return v
}

// rotate installs the salt of day: the persisted one when it is that day's (a restart),
// otherwise a new one, which replaces the file.
func (s *Salt) rotate(day int64) {
	date := time.Unix(day*secondsPerDay, 0).UTC().Format(time.DateOnly)
	if s.day < 0 && s.load(date) {
		s.day = day
		s.derive()
		return
	}
	if _, err := io.ReadFull(s.rand, s.key[:]); err != nil {
		// crypto/rand does not fail on supported platforms; keep hashing with a salt no
		// one can know rather than stopping the proxy.
		s.logf("[Analytics] Daily salt generation failed: %v", err)
	}
	s.day = day
	s.derive()
	s.store(date)
}

func (s *Salt) derive() {
	for i := range s.ipad {
		var k byte
		if i < SaltSize {
			k = s.key[i]
		}
		s.ipad[i] = k ^ 0x36
		s.opad[i] = k ^ 0x5c
	}
}

func (s *Salt) load(date string) bool {
	if s.path == "" {
		return false
	}
	b, err := os.ReadFile(s.path)
	if err != nil || len(b) != saltFileSize || string(b[:saltDateLen]) != date {
		clear(b)
		return false
	}
	copy(s.key[:], b[saltDateLen:])
	clear(b)
	return true
}

// store writes the salt next to the old file and renames it over, so a crash leaves
// either the old day's salt or the new one, never half of each.
func (s *Salt) store(date string) {
	if s.path == "" {
		return
	}
	var b [saltFileSize]byte
	copy(b[:], date)
	copy(b[saltDateLen:], s.key[:])
	err := writeFileAtomic(s.path, b[:])
	clear(b[:])
	if err != nil && !s.warned {
		s.warned = true
		s.logf("[Analytics] Daily salt not persisted, visitors restart with the proxy: %v", err)
	}
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".analytics_salt-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr, os.Chmod(tmp, 0o600)); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
