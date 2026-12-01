package geoip

import (
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"

	"odac/internal/proxy/analytics"
)

func writeDB(t *testing.T, path string, build func(w *mmdbWriter)) {
	t.Helper()
	w := newMMDB()
	build(w)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, w.bytes(uint64(time.Now().Unix())), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func istanbul(t *testing.T) func(*mmdbWriter) {
	return func(w *mmdbWriter) {
		w.insert(t, "198.51.100.0/24", city("TR", "Istanbul", "Istanbul"))
		w.insert(t, "2001:db8::/32", city("DE", "Berlin", "Berlin"))
		w.insert(t, "203.0.113.0/24", city("NL", "North‮ Holland\x00", "Amster​dam"))
		w.insert(t, "192.0.2.0/24", city("xx", "R", "C"))
	}
}

func ankara(t *testing.T) func(*mmdbWriter) {
	return func(w *mmdbWriter) {
		w.insert(t, "198.51.100.0/24", city("TR", "Ankara", "Ankara"))
	}
}

var addr = netip.MustParseAddr("198.51.100.9")

func TestLocate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "city.mmdb")
	writeDB(t, path, istanbul(t))
	r := New(t.Logf)
	r.SetPath(path)
	r.check()
	defer r.Stop()

	cases := map[string]analytics.Geo{
		"198.51.100.9":          {Country: "TR", Region: "Istanbul", City: "Istanbul"},
		"::ffff:198.51.100.200": {Country: "TR", Region: "Istanbul", City: "Istanbul"},
		"2001:db8::1":           {Country: "DE", Region: "Berlin", City: "Berlin"},
		"203.0.113.5":           {Country: "NL", Region: "North Holland", City: "Amsterdam"},
		"192.0.2.1":             {},
		"8.8.8.8":               {},
		"10.0.0.1":              {},
		"127.0.0.1":             {},
		"::1":                   {},
	}
	for in, want := range cases {
		a := netip.MustParseAddr(in).Unmap()
		if got := r.Locate(a); got != want {
			t.Errorf("Locate(%s) = %+v, want %+v", in, got, want)
		}
	}
	if got := r.Locate(netip.Addr{}); got != (analytics.Geo{}) {
		t.Errorf("zero address located: %+v", got)
	}
	if n := testing.AllocsPerRun(100, func() { r.Locate(addr) }); n != 0 {
		t.Errorf("%v allocations on a cached lookup", n)
	}
}

func TestMissingAndBadFilesGiveEmptyGeo(t *testing.T) {
	dir := t.TempDir()
	r := New(t.Logf)
	defer r.Stop()

	r.SetPath(filepath.Join(dir, "missing.mmdb"))
	r.check()
	if g := r.Locate(addr); g != (analytics.Geo{}) {
		t.Fatalf("missing file located %+v", g)
	}

	bad := filepath.Join(dir, "bad.mmdb")
	os.WriteFile(bad, []byte("not a database"), 0o644)
	r.SetPath(bad)
	r.check()
	if g := r.Locate(addr); g != (analytics.Geo{}) {
		t.Fatalf("bad file located %+v", g)
	}

	r.SetPath("relative/city.mmdb")
	r.check()
	if r.path != "" {
		t.Fatalf("relative path kept: %q", r.path)
	}
}

func TestHotSwap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "city.mmdb")
	writeDB(t, path, istanbul(t))
	r := New(t.Logf)
	defer r.Stop()
	r.SetPath(path)
	r.check()
	if g := r.Locate(addr); g.City != "Istanbul" {
		t.Fatalf("first file: %+v", g)
	}

	// Replaced in place by rename, as odac-server installs a release.
	writeDB(t, path, ankara(t))
	r.check()
	if g := r.Locate(addr); g.City != "Ankara" {
		t.Fatalf("after replace: %+v", g)
	}

	// A broken replacement keeps the database already loaded.
	os.WriteFile(path+".tmp", []byte("garbage"), 0o644)
	os.Rename(path+".tmp", path)
	r.check()
	if g := r.Locate(addr); g.City != "Ankara" {
		t.Fatalf("broken replacement dropped the old database: %+v", g)
	}

	// A new path.
	other := filepath.Join(dir, "other.mmdb")
	writeDB(t, other, istanbul(t))
	r.SetPath(other)
	r.check()
	if g := r.Locate(addr); g.City != "Istanbul" {
		t.Fatalf("after path change: %+v", g)
	}

	// Clearing the path turns lookups off.
	r.SetPath("")
	r.check()
	if g := r.Locate(addr); g != (analytics.Geo{}) {
		t.Fatalf("cleared path still located %+v", g)
	}
}

// TestSwapUnderLoad runs lookups while the watcher swaps files, for -race and for a
// lookup on an unmapped file (which would crash, not fail).
func TestSwapUnderLoad(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.mmdb"), filepath.Join(dir, "b.mmdb")
	writeDB(t, a, istanbul(t))
	writeDB(t, b, ankara(t))
	r := New(t.Logf)
	r.interval = time.Millisecond
	r.Start()
	defer r.Stop()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if g := r.Locate(addr); g.City != "" && g.City != "Istanbul" && g.City != "Ankara" {
				t.Errorf("unexpected %+v", g)
				return
			}
		}
	}()
	for i := range 50 {
		if i%2 == 0 {
			r.SetPath(a)
		} else {
			r.SetPath(b)
		}
		time.Sleep(time.Millisecond)
	}
	close(stop)
	wg.Wait()

	r.SetPath(b)
	deadline := time.Now().Add(5 * time.Second)
	for r.Locate(addr).City != "Ankara" {
		if time.Now().After(deadline) {
			t.Fatal("watcher never loaded the last path")
		}
		time.Sleep(time.Millisecond)
	}
}

func BenchmarkLocate(b *testing.B) {
	path := filepath.Join(b.TempDir(), "city.mmdb")
	w := newMMDB()
	w.insert(&testing.T{}, "198.51.100.0/24", city("TR", "Istanbul", "Istanbul"))
	os.WriteFile(path, w.bytes(1), 0o644)
	r := New(nil)
	r.SetPath(path)
	r.check()
	defer r.Stop()
	b.ReportAllocs()
	for b.Loop() {
		r.Locate(addr)
	}
}

func TestVerify(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "city.mmdb")
	writeDB(t, good, istanbul(t))
	if err := Verify(good); err != nil {
		t.Fatalf("Verify(valid) = %v", err)
	}
	bad := filepath.Join(dir, "bad.mmdb")
	if err := os.WriteFile(bad, []byte("not a database"), 0o644); err != nil {
		t.Fatal(err)
	}
	if Verify(bad) == nil {
		t.Fatal("Verify accepted garbage")
	}
	if Verify(filepath.Join(dir, "missing.mmdb")) == nil {
		t.Fatal("Verify accepted a missing file")
	}
}

func TestVerifyRecoversAReaderPanic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "city.mmdb")
	writeDB(t, path, istanbul(t))
	orig := openDB
	openDB = func(string, ...maxminddb.ReaderOption) (*maxminddb.Reader, error) { panic("corrupt tree") }
	t.Cleanup(func() { openDB = orig })
	if err := Verify(path); err == nil {
		t.Fatal("a panicking reader verified")
	}
	r := New(nil)
	r.SetPath(path)
	r.check() // must not crash the proxy's watcher
	if r.Locate(netip.MustParseAddr("198.51.100.9")) != (analytics.Geo{}) {
		t.Fatal("located through a database that failed to open")
	}
}
