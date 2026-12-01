package analytics

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

var (
	day1 = time.Date(2026, 12, 1, 23, 59, 59, 0, time.UTC)
	day2 = time.Date(2026, 12, 2, 0, 0, 1, 0, time.UTC)
	ip   = netip.MustParseAddr("198.51.100.9")
)

const ua = "Mozilla/5.0 (X11; Linux x86_64; rv:140.0) Gecko/20100101 Firefox/140.0"

func TestSaltMatchesHMAC(t *testing.T) {
	s := NewSalt("", nil)
	got := s.Visitor("example.com", ip, ua, day1)
	m := hmac.New(sha256.New, s.key[:])
	m.Write([]byte("example.com\x00198.51.100.9\x00" + ua))
	if want := binary.BigEndian.Uint64(m.Sum(nil)); got != want {
		t.Fatalf("visitor %d, HMAC says %d", got, want)
	}
	v6 := netip.MustParseAddr("2001:db8::1")
	m.Reset()
	m.Write([]byte("example.com\x002001:db8::1\x00" + ua))
	if got, want := s.Visitor("example.com", v6, ua, day1), binary.BigEndian.Uint64(m.Sum(nil)); got != want {
		t.Fatalf("IPv6 visitor %d, HMAC says %d", got, want)
	}
	if s.Visitor("a.test", ip, ua, day1) == s.Visitor("b.test", ip, ua, day1) {
		t.Fatal("two sites share a visitor id")
	}
	if n := testing.AllocsPerRun(100, func() { s.Visitor("example.com", ip, ua, day1) }); n != 0 {
		t.Fatalf("%v allocations per hash", n)
	}
}

func TestSaltPersistsForTheDay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy", "analytics_salt")
	a := NewSalt(path, t.Logf)
	v1 := a.Visitor("example.com", ip, ua, day1)

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || info.Size() != int64(saltFileSize) {
		t.Fatalf("salt file mode %v size %d", info.Mode().Perm(), info.Size())
	}
	raw, _ := os.ReadFile(path)
	if string(raw[:saltDateLen]) != "2026-12-01" {
		t.Fatalf("salt file dated %q", raw[:saltDateLen])
	}

	// A restart on the same day keeps the visitors.
	if v := NewSalt(path, t.Logf).Visitor("example.com", ip, ua, day1.Add(-time.Hour)); v != v1 {
		t.Fatal("restart changed the day's visitor id")
	}

	// A restart on a later day starts fresh and replaces the file.
	b := NewSalt(path, t.Logf)
	if b.Visitor("example.com", ip, ua, day2) == v1 {
		t.Fatal("a new day reused the salt")
	}
	raw, _ = os.ReadFile(path)
	if string(raw[:saltDateLen]) != "2026-12-02" {
		t.Fatalf("salt file not rotated: %q", raw[:saltDateLen])
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("leftover files beside the salt: %v", entries)
	}
}

func TestSaltRotatesAtMidnight(t *testing.T) {
	s := NewSalt(filepath.Join(t.TempDir(), "salt"), t.Logf)
	before := s.Visitor("example.com", ip, ua, day1)
	old := s.key
	after := s.Visitor("example.com", ip, ua, day2)
	if before == after || old == s.key {
		t.Fatal("salt not rotated at the UTC day change")
	}
	// A record that started before midnight but arrives after it is hashed with the
	// salt that exists now; the old one is gone.
	if late := s.Visitor("example.com", ip, ua, day1); late != after {
		t.Fatal("a late record brought the old salt back")
	}
	if s.Visitor("example.com", ip, ua, day2.Add(20*time.Hour)) != after {
		t.Fatal("salt rotated within a day")
	}
}

func TestSaltWithoutWritableStateStillHashes(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	os.WriteFile(blocker, nil, 0o600)
	var logged int
	s := NewSalt(filepath.Join(blocker, "analytics_salt"), func(string, ...any) { logged++ })
	a := s.Visitor("example.com", ip, ua, day1)
	if a == 0 || s.Visitor("example.com", ip, ua, day1) != a {
		t.Fatal("hashing depends on persisting")
	}
	s.Visitor("example.com", ip, ua, day2)
	if logged != 1 {
		t.Fatalf("logged %d times, want once", logged)
	}
}

func TestSaltConcurrentRotation(t *testing.T) {
	s := NewSalt(filepath.Join(t.TempDir(), "salt"), t.Logf)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				at := day1.Add(time.Duration(g*200+i) * time.Second)
				s.Visitor("example.com", ip, ua, at)
			}
		}()
	}
	wg.Wait()
	if s.day != unixDay(day2) {
		t.Fatalf("salt day %d after the clock passed midnight", s.day)
	}
}

func TestUnixDay(t *testing.T) {
	if unixDay(time.Unix(0, 0)) != 0 || unixDay(time.Unix(86399, 0)) != 0 || unixDay(time.Unix(86400, 0)) != 1 ||
		unixDay(time.Unix(-1, 0)) != -1 {
		t.Fatal("unixDay")
	}
	// The day is UTC whatever the location of the time value.
	ist := time.FixedZone("TRT", 3*3600)
	if unixDay(time.Date(2026, 12, 2, 1, 0, 0, 0, ist)) != unixDay(day1) {
		t.Fatal("unixDay followed the local zone")
	}
}
