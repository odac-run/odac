package sysinfo

import (
	"math"
	"strconv"
	"strings"

	"odac/internal/jscanon"
)

// cpuTicksFn / netStatsFn / thermalDiscover / virtualProbe are test seams
// over the platform collectors.
var (
	cpuTicksFn      = cpuTicks
	netStatsFn      = netStats
	thermalDiscover = hostThermalSensors
	virtualProbe    = hostVirtual
)

// Stats reports live resource utilization for the Hub's system.stats task:
// CPU load as an integer percent (0-100) plus memory, disk and swap as
// used/total byte counts, and one entry per accelerator in `gpu` (empty on a
// host with none; see gpu_stats.go) and the CPU package and disk
// temperatures in `thermal` (see thermal.go). It mirrors the cpu/memory/disk slice of
// Node's System.status() (getStatus never shipped a caller in Node, so this is the
// first live use); swap is an ODAC addition surfacing the elastic swap manager
// (internal/system/swap) for the dashboard.
// Fields degrade to zero on platforms whose collectors are stubbed — the
// production host is Linux; darwin covers development (see the package
// comment). `diskio` is the exception: its members (see diskio.go) are
// omitted, never zeroed, when they cannot be computed, because the Cloud
// alerts on them and a fake 0 would close a real incident; the whole member
// is absent when none can. Keys are alphabetical to match jscanon's
// literal-order contract.
func (i *Info) Stats() jscanon.Obj {
	// used is total-available (not total-free): MemAvailable counts
	// reclaimable cache as free, so this matches what htop/`free` call used.
	// total-free would over-report used by the whole buffer/cache size.
	totalKB, _, availKB := memoryKB()
	usedKB := totalKB - availKB
	if usedKB < 0 {
		usedKB = 0
	}

	diskTotal, diskFree := diskBytes()
	diskUsed := diskTotal - diskFree
	if diskUsed < 0 {
		diskUsed = 0
	}

	swapTotalKB, swapFreeKB := swapKB()
	swapUsedKB := swapTotalKB - swapFreeKB
	if swapUsedKB < 0 {
		swapUsedKB = 0
	}

	cpu, iowait, iowaitOK := i.cpuWindow()
	stats := jscanon.Obj{
		{K: "cpu", V: cpu},
		{K: "disk", V: jscanon.Obj{
			{K: "used", V: diskUsed},
			{K: "total", V: diskTotal},
		}},
	}
	if diskio := i.diskIOField(iowait, iowaitOK); len(diskio) > 0 {
		stats = append(stats, jscanon.Field{K: "diskio", V: diskio})
	}
	return append(stats, jscanon.Obj{
		{K: "gpu", V: i.gpuStatsField()},
		{K: "memory", V: jscanon.Obj{
			{K: "used", V: usedKB * 1024},
			{K: "total", V: totalKB * 1024},
		}},
		{K: "network", V: i.networkUsage()},
		{K: "swap", V: jscanon.Obj{
			{K: "used", V: swapUsedKB * 1024},
			{K: "total", V: swapTotalKB * 1024},
		}},
		{K: "thermal", V: i.thermalField()},
	}...)
}

// networkUsage ports getNetworkUsage(): download/upload as bytes-per-second
// averaged over the window since the previous sample. rx/tx carry the raw
// cumulative received/transmitted byte counters behind those rates. The first
// sample (or an unreadable/rolled-back counter, e.g. an interface reset)
// reports 0/0 rates and re-baselines — exactly like Node's guards — while
// rx/tx still surface the current absolute counters. Keys are alphabetical to
// match jscanon's literal-order contract.
func (i *Info) networkUsage() jscanon.Obj {
	net := func(download, upload, rx, tx int64) jscanon.Obj {
		return jscanon.Obj{
			{K: "download", V: download},
			{K: "rx", V: rx},
			{K: "tx", V: tx},
			{K: "upload", V: upload},
		}
	}

	recv, sent, ok := netStatsFn()
	if !ok {
		return net(0, 0, 0, 0)
	}

	now := i.now()
	i.netMu.Lock()
	defer i.netMu.Unlock()

	if !i.hasNet {
		i.lastRecv, i.lastSent, i.lastNetTime, i.hasNet = recv, sent, now, true
		return net(0, 0, recv, sent)
	}

	secs := now.Sub(i.lastNetTime).Seconds()
	recvDiff := recv - i.lastRecv
	sentDiff := sent - i.lastSent
	i.lastRecv, i.lastSent, i.lastNetTime = recv, sent, now

	if recvDiff < 0 || sentDiff < 0 || secs <= 0 {
		return net(0, 0, recv, sent)
	}
	return net(
		int64(math.Round(float64(recvDiff)/secs)),
		int64(math.Round(float64(sentDiff)/secs)),
		recv, sent,
	)
}

// cpuTimes is one /proc/stat sample of the aggregate cpu line.
type cpuTimes struct {
	idle, total int64
	iowait      int64
	hasIOWait   bool
}

// parseCPUTicks is the pure /proc/stat parser behind cpuTicks: the
// aggregate "cpu" line, idle being the 4th value column and iowait the 5th.
func parseCPUTicks(raw []byte) (cpuTimes, bool) {
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[0] != "cpu" {
			continue
		}
		var t cpuTimes
		for i := 1; i < len(fields); i++ {
			v, _ := strconv.ParseInt(fields[i], 10, 64)
			t.total += v
			switch i {
			case 4:
				t.idle = v
			case 5:
				t.iowait, t.hasIOWait = v, true
			}
		}
		return t, true
	}
	return cpuTimes{}, false
}

// cpuUsage is cpuWindow's busy percentage alone.
func (i *Info) cpuUsage() int {
	usage, _, _ := i.cpuWindow()
	return usage
}

// cpuWindow ports getCpuUsage(): the busy percentage between this sample and
// the previous one. The first call (or any unreadable/rolled-back counter)
// reports 0, exactly like Node's guard. The same /proc/stat read yields the
// iowait share of the window for diskio; iowaitOK is false whenever it
// cannot be computed (first sample, rollback, a kernel without the column,
// iowait running backwards, which tickless kernels allow), and the caller
// omits it rather than report 0.
func (i *Info) cpuWindow() (usage, iowait int, iowaitOK bool) {
	t, ok := cpuTicksFn()
	if !ok {
		return 0, 0, false
	}

	i.cpuMu.Lock()
	defer i.cpuMu.Unlock()

	if !i.hasCPU {
		i.lastCPU, i.hasCPU = t, true
		return 0, 0, false
	}

	prev := i.lastCPU
	i.lastCPU = t
	idleDiff := t.idle - prev.idle
	totalDiff := t.total - prev.total

	if idleDiff < 0 || totalDiff <= 0 {
		return 0, 0, false
	}

	// Node: 100 - ~~((100 * idleDiff) / totalDiff), clamped to [0,100].
	usage = clampPercent(100 - int(100*idleDiff/totalDiff))

	if t.hasIOWait && prev.hasIOWait {
		if d := t.iowait - prev.iowait; d >= 0 {
			iowait = clampPercent(int(math.Round(100 * float64(d) / float64(totalDiff))))
			iowaitOK = true
		}
	}
	return usage, iowait, iowaitOK
}
