package analytics

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/gzip"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *clock { return &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func rawOf(site string, from, pageviews, rows int) *Raw {
	r := &Raw{}
	for i := range pageviews {
		r.Pageviews = append(r.Pageviews, pv(site, from+i))
	}
	for i := range rows {
		r.Health = append(r.Health, row(site, from+i))
	}
	return r
}

func gunzipRaw(t *testing.T, body []byte) *Raw {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	r, err := parseRaw(plain)
	if err != nil {
		t.Fatalf("spooled body: %v\n%s", err, plain)
	}
	return r
}

func spoolFiles(t *testing.T, dir string) []string {
	t.Helper()
	des, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, de := range des {
		if strings.HasSuffix(de.Name(), ".gz") {
			names = append(names, de.Name())
		}
	}
	sort.Strings(names)
	return names
}

func TestSpoolDrainsJoinUntilSent(t *testing.T) {
	c := newTestClock()
	dir := t.TempDir()
	s := NewSpool(dir, SpoolOptions{Now: c.Now})

	for i := range 6 { // a minute of drains
		if err := s.Write(rawOf("a.test", i*10, 10, 2)); err != nil {
			t.Fatal(err)
		}
		c.add(10 * time.Second)
	}
	if files := spoolFiles(t, dir); len(files) != 1 {
		t.Fatalf("six drains made %d files, want one batch: %v", len(files), files)
	}

	items, err := s.Due(BatchesPerTick)
	if err != nil || len(items) != 1 {
		t.Fatalf("due %d, %v", len(items), err)
	}
	got := gunzipRaw(t, items[0].Body)
	if len(got.Pageviews) != 60 || len(got.Health) != 12 {
		t.Fatalf("batch holds %d pageviews, %d rows", len(got.Pageviews), len(got.Health))
	}
	if !validID(items[0].ID) {
		t.Fatalf("id %q", items[0].ID)
	}
	s.MarkSent(items[0].ID)

	// A sent batch is immutable: the next drain starts a new one.
	if err := s.Write(rawOf("a.test", 100, 1, 0)); err != nil {
		t.Fatal(err)
	}
	files := spoolFiles(t, dir)
	if len(files) != 2 || !strings.Contains(files[0], "-"+items[0].ID+"-s-") {
		t.Fatalf("files %v", files)
	}
	items2, _ := s.Due(BatchesPerTick)
	if len(items2) != 1 || items2[0].ID == items[0].ID {
		t.Fatalf("second tick sent %v", items2)
	}
	s.MarkSent(items2[0].ID)

	n, err := s.Ack([]string{items[0].ID, items2[0].ID, "UNKNOWNUNKNOWNUNKNOWN"})
	if err != nil || n != 2 {
		t.Fatalf("ack deleted %d, %v", n, err)
	}
	if files := spoolFiles(t, dir); len(files) != 0 {
		t.Fatalf("acked batches left %v", files)
	}
}

func TestSpoolResendsUnackedAfterFiveMinutes(t *testing.T) {
	c := newTestClock()
	s := NewSpool(t.TempDir(), SpoolOptions{Now: c.Now})
	s.Write(rawOf("a.test", 0, 3, 0))
	items, _ := s.Due(BatchesPerTick)
	s.MarkSent(items[0].ID)

	c.add(ResendAfter - time.Second)
	if again, _ := s.Due(BatchesPerTick); len(again) != 0 {
		t.Fatalf("resent before %s", ResendAfter)
	}
	c.add(time.Second)
	again, _ := s.Due(BatchesPerTick)
	if len(again) != 1 || again[0].ID != items[0].ID || !bytes.Equal(again[0].Body, items[0].Body) {
		t.Fatalf("resend %v", again)
	}

	// A restart forgets the send times: every sent batch is due at once.
	fresh := NewSpool(s.dir, SpoolOptions{Now: c.Now})
	s.MarkSent(items[0].ID)
	if due, _ := fresh.Due(BatchesPerTick); len(due) != 1 || due[0].ID != items[0].ID {
		t.Fatalf("after restart %v", due)
	}
}

func TestSpoolForgetsBatchesAnotherServerRemoved(t *testing.T) {
	c := newTestClock()
	dir := t.TempDir()
	a := NewSpool(dir, SpoolOptions{Now: c.Now})
	b := NewSpool(dir, SpoolOptions{Now: c.Now}) // the other server of an update overlap
	a.Write(rawOf("a.test", 0, 3, 0))
	items, _ := a.Due(BatchesPerTick)
	a.MarkSent(items[0].ID)
	if n, err := b.Ack([]string{items[0].ID}); n != 1 || err != nil {
		t.Fatalf("ack by the other server: %d, %v", n, err)
	}
	a.Due(BatchesPerTick)
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.sent) != 0 {
		t.Fatalf("send times kept for removed batches: %v", a.sent)
	}
}

func TestSpoolSendsOldestFourPerTick(t *testing.T) {
	c := newTestClock()
	dir := t.TempDir()
	s := NewSpool(dir, SpoolOptions{Now: c.Now})
	for i := range 6 {
		s.Write(rawOf("a.test", i, 1, 0))
		c.add(joinWindow) // the hub is away: each window is its own batch
	}
	files := spoolFiles(t, dir)
	if len(files) != 6 {
		t.Fatalf("files %v", files)
	}
	items, _ := s.Due(BatchesPerTick)
	if len(items) != 4 {
		t.Fatalf("tick sent %d", len(items))
	}
	for i, it := range items {
		if !strings.Contains(files[i], "-"+it.ID+"-") {
			t.Fatalf("item %d is %s, want the oldest first (%s)", i, it.ID, files[i])
		}
	}
}

func TestSpoolSplitsLargeDrains(t *testing.T) {
	c := newTestClock()
	dir := t.TempDir()
	s := NewSpool(dir, SpoolOptions{Now: c.Now})
	big := rawOf("a.test", 0, 40_000, 40_000)
	big.Dropped = Dropped{Pageviews: 5}
	if err := s.Write(big); err != nil {
		t.Fatal(err)
	}
	items, _ := s.Due(100)
	if len(items) < 2 {
		t.Fatalf("a %d byte drain went out as %d batch", len(big.encode()), len(items))
	}
	var pvs, rows int
	var dropped uint64
	for _, it := range items {
		r := gunzipRaw(t, it.Body)
		if n := len(r.encode()); n > MaxBatchBytes {
			t.Fatalf("batch of %d bytes", n)
		}
		pvs += len(r.Pageviews)
		rows += len(r.Health)
		dropped += r.Dropped.Pageviews
	}
	if pvs != 40_000 || rows != 40_000 || dropped != 5 {
		t.Fatalf("%d pageviews, %d rows, %d dropped", pvs, rows, dropped)
	}
}

func TestSpoolAgeCapCountsDrops(t *testing.T) {
	c := newTestClock()
	s := NewSpool(t.TempDir(), SpoolOptions{Now: c.Now})
	s.Write(rawOf("a.test", 0, 7, 3))
	c.add(DefaultSpoolAge + time.Minute)
	if err := s.Expire(); err != nil {
		t.Fatal(err)
	}
	if err := s.Write(rawOf("a.test", 100, 1, 0)); err != nil {
		t.Fatal(err)
	}
	items, _ := s.Due(BatchesPerTick)
	if len(items) != 1 {
		t.Fatalf("due %d", len(items))
	}
	r := gunzipRaw(t, items[0].Body)
	if len(r.Pageviews) != 1 || r.Dropped != (Dropped{Pageviews: 7, Health: 3}) {
		t.Fatalf("next batch %d pageviews, dropped %+v", len(r.Pageviews), r.Dropped)
	}
}

func TestSpoolSizeCapDropsOldestFirst(t *testing.T) {
	c := newTestClock()
	dir := t.TempDir()
	s := NewSpool(dir, SpoolOptions{Now: c.Now, MaxBytes: 1200})
	var ids []string
	for i := range 8 {
		s.Write(rawOf("a.test", i*1000, 30, 10))
		files := spoolFiles(t, dir)
		e, _ := parseEntryName(files[len(files)-1])
		ids = append(ids, e.id)
		c.add(joinWindow)
	}
	var total int64
	for _, f := range spoolFiles(t, dir) {
		info, _ := os.Stat(filepath.Join(dir, f))
		total += info.Size()
	}
	if total > 1200 {
		t.Fatalf("spool holds %d bytes over its cap", total)
	}
	left := spoolFiles(t, dir)
	if len(left) == 8 || !strings.Contains(left[len(left)-1], ids[7]) {
		t.Fatalf("cap did not drop the oldest: %v", left)
	}
	evicted := uint64(8 - len(left))

	// Each eviction rides on the next write, and an evicted batch passes on the drops it
	// carried, so what remains accounts for every lost row exactly once.
	s.Write(&Raw{})
	all, _ := s.Due(100)
	var dropped Dropped
	var kept uint64
	for _, it := range all {
		r := gunzipRaw(t, it.Body)
		dropped.add(r.Dropped)
		kept += uint64(len(r.Pageviews))
	}
	evicted = 8 - kept/30
	if dropped.Pageviews != 30*evicted || dropped.Health != 10*evicted {
		t.Fatalf("dropped %+v after evicting %d batches", dropped, evicted)
	}
}

// TestSpoolFailedWriteCountsItsRows: a write that failed (disk full) lost
// the drain's rows without a trace, though the proxy had already cleared
// them.
func TestSpoolFailedWriteCountsItsRows(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	dir := t.TempDir()
	s := NewSpool(dir, SpoolOptions{})
	if err := s.Write(rawOf("a.test", 0, 1, 0)); err != nil {
		t.Fatal(err)
	}
	os.Chmod(dir, 0o500)
	defer os.Chmod(dir, 0o700)
	r := rawOf("a.test", 10, 3, 2)
	r.Dropped.Pageviews = 4
	if err := s.Write(r); err == nil {
		t.Fatal("write into a read-only spool succeeded")
	}
	if s.pending.Pageviews != 7 || s.pending.Health != 2 {
		t.Fatalf("pending %+v", s.pending)
	}
}

func TestSpoolEmptyWriteStoresNothing(t *testing.T) {
	dir := t.TempDir()
	s := NewSpool(dir, SpoolOptions{})
	if err := s.Write(&Raw{}); err != nil {
		t.Fatal(err)
	}
	if files := spoolFiles(t, dir); len(files) != 0 {
		t.Fatalf("empty drain spooled %v", files)
	}
}

func TestSpoolScanCleansLeftovers(t *testing.T) {
	c := newTestClock()
	dir := t.TempDir()
	s := NewSpool(dir, SpoolOptions{Now: c.Now})
	s.Write(rawOf("a.test", 0, 2, 0))
	old := spoolFiles(t, dir)[0]
	e, _ := parseEntryName(old)

	// A crash between a join's rename and its removal leaves two files with one id; the
	// bigger one holds every row of the smaller.
	bigger := e
	bigger.raw += 100
	data, _ := os.ReadFile(filepath.Join(dir, old))
	os.WriteFile(filepath.Join(dir, bigger.fileName()), data, 0o600)
	os.WriteFile(filepath.Join(dir, "garbage.gz"), []byte("x"), 0o600)
	tmp := filepath.Join(dir, ".tmp-STALESTALESTALESTALE")
	os.WriteFile(tmp, []byte("x"), 0o600)
	os.Chtimes(tmp, c.Now().Add(-2*time.Hour), c.Now().Add(-2*time.Hour))

	entries := s.scan()
	if len(entries) != 1 || entries[0].name != bigger.fileName() {
		t.Fatalf("scan %+v", entries)
	}
	if _, err := os.Stat(filepath.Join(dir, old)); !os.IsNotExist(err) {
		t.Fatal("the superseded copy stayed")
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatal("stale temp file stayed")
	}
}

func TestSpoolConcurrentWritersAndSender(t *testing.T) {
	dir := t.TempDir()
	a := NewSpool(dir, SpoolOptions{}) // the incoming server of an update
	b := NewSpool(dir, SpoolOptions{}) // the outgoing one, writing its final drain
	var wg sync.WaitGroup
	sent := map[string]int{}
	var mu sync.Mutex
	for w, sp := range []*Spool{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 25 {
				if err := sp.Write(rawOf("a.test", w*1000+i, 1, 0)); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 25 {
			items, _ := a.Due(BatchesPerTick)
			mu.Lock()
			for _, it := range items {
				if _, again := sent[it.ID]; !again {
					sent[it.ID] = len(gunzipRaw(t, it.Body).Pageviews)
				}
				a.MarkSent(it.ID)
			}
			mu.Unlock()
		}
	}()
	wg.Wait()
	items, _ := a.Due(100)
	for _, it := range items {
		if _, again := sent[it.ID]; !again {
			sent[it.ID] = len(gunzipRaw(t, it.Body).Pageviews)
		}
	}
	total := 0
	for _, n := range sent {
		total += n
	}
	if total != 50 {
		t.Fatalf("%d pageviews reached the hub, want 50 exactly once", total)
	}
}

func TestSpoolKeepsADrainOfLiveSamplesAlone(t *testing.T) {
	dir := t.TempDir()
	s := NewSpool(dir, SpoolOptions{})
	if err := s.Write(&Raw{Live: []json.RawMessage{live("a.test", 1)}}); err != nil {
		t.Fatal(err)
	}
	files := spoolFiles(t, dir)
	if len(files) != 1 {
		t.Fatalf("live-only drain spooled %v", files)
	}
	e, ok := parseEntryName(files[0])
	if !ok || e.pageviews != 0 || e.rows != 0 {
		t.Fatalf("entry %+v: live samples are not rows", e)
	}
	got, err := s.readRaw(files[0])
	if err != nil || len(got.Live) != 1 {
		t.Fatalf("spooled %+v, %v", got, err)
	}
}
