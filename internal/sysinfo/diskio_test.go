package sysinfo

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"odac/internal/jscanon"
)

// A real /proc/diskstats excerpt: kernel 5.x lines carry discard and flush
// columns after io_ticks, older ones stop at weighted ticks.
const diskstatsSample = `   7       0 loop0 52 0 2116 10 0 0 0 0 0 40 10 0 0 0 0 0 0
   8       0 sda 9000 10 400000 3000 5000 20 800000 9000 0 7000 12000 0 0 0 0 0 0
   8       1 sda1 8900 10 399000 2900 4990 20 799000 8900 0 6900 11800 0 0 0 0 0 0
 259       0 nvme0n1 100 0 2000 50 200 0 4000 80 0 300 130
 259       1 nvme0n1p1 90 0 1900 40 190 0 3900 70 0 290 120
 259       2 nvme0n10 10 0 100 5 10 0 200 5 0 20 10
 253       0 dm-0 8000 0 390000 3500 4900 0 790000 9500 0 6800 13000
   9       0 md0 1 0 8 0 0 0 0 0 0 0 0
 179       0 mmcblk0 10 0 80 1 0 0 0 0 0 5 1
 179       1 mmcblk0p2 9 0 72 1 0 0 0 0 0 4 1
  11       0 sr0 1 0 8 0 0 0 0 0 0 1 0
   1       0 ram0 0 0 0 0 0 0 0 0 0 0 0
 252       0 zram0 50 0 400 0 60 0 480 0 0 2 0
   8      16 sdb bad 0 0
`

func TestParseDiskstats(t *testing.T) {
	got := parseDiskstats([]byte(diskstatsSample))
	if c := got["sda"]; c != (diskCounters{sectorsRead: 400000, sectorsWritten: 800000, ioTicks: 7000}) {
		t.Errorf("sda = %+v", c)
	}
	if c := got["nvme0n1"]; c != (diskCounters{sectorsRead: 2000, sectorsWritten: 4000, ioTicks: 300}) {
		t.Errorf("nvme0n1 = %+v", c)
	}
	if _, ok := got["sdb"]; ok {
		t.Error("a malformed line was read as zeros")
	}
}

// Without sysfs the names decide: stacked and memory devices go, partitions
// go, and nvme0n10 is a namespace, not nvme0n1's partition.
func TestPhysicalDisksFallback(t *testing.T) {
	got := keys(physicalDisks(parseDiskstats([]byte(diskstatsSample)), nil))
	want := []string{"mmcblk0", "nvme0n1", "nvme0n10", "sda"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("disks = %v, want %v", got, want)
	}
}

// With sysfs, /sys/block decides: whole disks only, and anything under
// devices/virtual (loop, dm, md, zram) is out.
func TestPhysicalDisksFromSysfs(t *testing.T) {
	sys := t.TempDir()
	block := filepath.Join(sys, "block")
	if err := os.MkdirAll(block, 0o755); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"sda":     "../devices/pci0000:00/0000:00:1f.2/ata1/host0/target0:0:0/0:0:0:0/block/sda",
		"nvme0n1": "../devices/pci0000:00/0000:00:1d.0/nvme/nvme0/nvme0n1",
		"loop0":   "../devices/virtual/block/loop0",
		"dm-0":    "../devices/virtual/block/dm-0",
		"md0":     "../devices/virtual/block/md0",
		"zram0":   "../devices/virtual/block/zram0",
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(block, name)); err != nil {
			t.Fatal(err)
		}
	}
	proc := t.TempDir()
	if err := os.WriteFile(filepath.Join(proc, "diskstats"), []byte(diskstatsSample), 0o644); err != nil {
		t.Fatal(err)
	}
	disks, ok := readDiskStats(proc, sys)
	if !ok || !reflect.DeepEqual(keys(disks), []string{"nvme0n1", "sda"}) {
		t.Errorf("disks = %v (ok %v), want nvme0n1 and sda", keys(disks), ok)
	}

	// No /sys in the container: the name fallback, not nothing.
	disks, ok = readDiskStats(proc, filepath.Join(sys, "missing"))
	if !ok || len(disks) != 4 {
		t.Errorf("fallback disks = %v (ok %v)", keys(disks), ok)
	}
	// No diskstats at all: unknown.
	if _, ok := readDiskStats(filepath.Join(proc, "missing"), sys); ok {
		t.Error("unreadable diskstats reported as known")
	}
}

func keys(m map[string]diskCounters) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sortStrings(out)
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j-1] > s[j]; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}

// scriptDisks stubs the platform collector with a sequence of samples.
func scriptDisks(t *testing.T, samples *[]map[string]diskCounters) {
	t.Helper()
	orig := diskStatsFn
	diskStatsFn = func() (map[string]diskCounters, bool) {
		if len(*samples) == 0 {
			return nil, false
		}
		s := (*samples)[0]
		*samples = (*samples)[1:]
		return s, s != nil
	}
	t.Cleanup(func() { diskStatsFn = orig })
}

func TestDiskIOWindow(t *testing.T) {
	var samples []map[string]diskCounters
	scriptDisks(t, &samples)
	clock := time.Unix(1000, 0)
	i := &Info{now: func() time.Time { return clock }}
	next := func(d time.Duration, s map[string]diskCounters) (int, int64, int64, bool) {
		clock = clock.Add(d)
		samples = []map[string]diskCounters{s}
		return i.diskIOWindow()
	}

	base := map[string]diskCounters{
		"sda":     {sectorsRead: 1000, sectorsWritten: 2000, ioTicks: 10000},
		"nvme0n1": {sectorsRead: 0, sectorsWritten: 0, ioTicks: 500},
	}
	if _, _, _, ok := next(0, base); ok {
		t.Fatal("first sample has no baseline and must be omitted")
	}

	// 2s window: sda busy 500ms of 2000 (25%), nvme 1500ms (75%): the
	// busiest disk wins. Bytes are summed: (4000+0)*512/2 read,
	// (2000+1000)*512/2 written.
	busy, read, write, ok := next(2*time.Second, map[string]diskCounters{
		"sda":     {sectorsRead: 5000, sectorsWritten: 4000, ioTicks: 10500},
		"nvme0n1": {sectorsRead: 0, sectorsWritten: 1000, ioTicks: 2000},
	})
	if !ok || busy != 75 || read != 1024000 || write != 768000 {
		t.Fatalf("window = busy %d read %d write %d ok %v", busy, read, write, ok)
	}

	// io_ticks can outrun a late sampler's clock: clamped to 100.
	if busy, _, _, ok := next(time.Second, map[string]diskCounters{
		"sda":     {sectorsRead: 5000, sectorsWritten: 4000, ioTicks: 12000},
		"nvme0n1": {sectorsRead: 0, sectorsWritten: 1000, ioTicks: 2000},
	}); !ok || busy != 100 {
		t.Errorf("busy = %d ok %v, want clamped 100", busy, ok)
	}

	// Zero elapsed: no window.
	if _, _, _, ok := next(0, map[string]diskCounters{
		"sda": {sectorsRead: 5000, sectorsWritten: 4000, ioTicks: 12000},
	}); ok {
		t.Error("a zero window was reported")
	}

	// A counter going backwards (wrap, device swapped) is omitted, and the
	// next window measures from the new baseline.
	if _, _, _, ok := next(time.Second, map[string]diskCounters{
		"sda": {sectorsRead: 10, sectorsWritten: 4000, ioTicks: 12000},
	}); ok {
		t.Error("a rolled-back counter was reported")
	}
	if busy, read, _, ok := next(time.Second, map[string]diskCounters{
		"sda": {sectorsRead: 20, sectorsWritten: 4000, ioTicks: 12100},
	}); !ok || busy != 10 || read != 5120 {
		t.Errorf("after rollback = busy %d read %d ok %v", busy, read, ok)
	}

	// No disk in common with the previous sample: omitted.
	if _, _, _, ok := next(time.Second, map[string]diskCounters{"sdb": {}}); ok {
		t.Error("a window with no common disk was reported")
	}

	// Unreadable counters: omitted.
	if _, _, _, ok := next(time.Second, nil); ok {
		t.Error("unreadable counters were reported")
	}
}

func TestParseCPUTicks(t *testing.T) {
	got, ok := parseCPUTicks([]byte("cpu  100 0 50 800 40 0 10 0 0 0\ncpu0 1 2 3 4 5\n"))
	if !ok || got != (cpuTimes{idle: 800, total: 1000, iowait: 40, hasIOWait: true}) {
		t.Errorf("ticks = %+v ok %v", got, ok)
	}
	got, ok = parseCPUTicks([]byte("cpu 100 0 50 800\n"))
	if !ok || got.hasIOWait || got.total != 950 {
		t.Errorf("pre-iowait kernel = %+v ok %v", got, ok)
	}
	if _, ok := parseCPUTicks([]byte("intr 1 2 3\n")); ok {
		t.Error("no cpu line read as known")
	}
}

func TestCPUWindowIOWait(t *testing.T) {
	var ticks []cpuTimes
	orig := cpuTicksFn
	cpuTicksFn = func() (cpuTimes, bool) {
		if len(ticks) == 0 {
			return cpuTimes{}, false
		}
		s := ticks[0]
		ticks = ticks[1:]
		return s, true
	}
	t.Cleanup(func() { cpuTicksFn = orig })
	i := &Info{}
	sample := func(idle, iowait, total int64) (int, int, bool) {
		ticks = []cpuTimes{{idle: idle, iowait: iowait, total: total, hasIOWait: true}}
		return i.cpuWindow()
	}

	if _, _, ok := sample(800, 40, 1000); ok {
		t.Fatal("first sample has no iowait baseline")
	}
	// +1000 total, +250 iowait: 25%.
	if usage, iowait, ok := sample(1300, 290, 2000); !ok || iowait != 25 || usage != 50 {
		t.Errorf("window = usage %d iowait %d ok %v", usage, iowait, ok)
	}
	// iowait may run backwards on tickless kernels: omitted, cpu still reported.
	if usage, _, ok := sample(1800, 280, 3000); ok || usage != 50 {
		t.Errorf("backwards iowait = usage %d ok %v", usage, ok)
	}
	// Zero total delta: nothing.
	if _, _, ok := sample(1800, 280, 3000); ok {
		t.Error("an empty window reported iowait")
	}
}

// diskio is absent until something in it can be computed, then carries
// alphabetical members, iowait alone when the disks are unknown.
func TestStatsDiskIOField(t *testing.T) {
	var samples []map[string]diskCounters
	scriptDisks(t, &samples)
	clock := time.Unix(1000, 0)
	i := &Info{now: func() time.Time { return clock }}

	samples = []map[string]diskCounters{{"sda": {ioTicks: 0}}}
	if got := i.diskIOField(0, false); got != nil {
		t.Fatalf("first sample = %v, want no diskio", got)
	}
	if got := i.diskIOField(7, true); len(got) != 1 || got[0].K != "iowait" || got[0].V != 7 {
		t.Fatalf("iowait only = %v", got)
	}

	clock = clock.Add(time.Second)
	samples = []map[string]diskCounters{{"sda": {sectorsRead: 2, sectorsWritten: 4, ioTicks: 300}}}
	got := i.diskIOField(3, true)
	raw, err := jscanon.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"busy":30,"iowait":3,"read":1024,"write":2048}`; string(raw) != want {
		t.Errorf("diskio = %s, want %s", raw, want)
	}
}
