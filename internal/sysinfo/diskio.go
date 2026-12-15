package sysinfo

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"odac/internal/jscanon"
)

// diskCounters are one block device's cumulative /proc/diskstats counters.
// Sectors are always 512-byte units there, whatever the device's own sector
// size; ioTicks is the milliseconds the device had I/O in flight.
type diskCounters struct {
	sectorsRead    uint64
	sectorsWritten uint64
	ioTicks        uint64
}

// sectorBytes is the unit /proc/diskstats counts sectors in.
const sectorBytes = 512

// diskStatsFn is the test seam over the platform's physical disk counters.
var diskStatsFn = diskStats

// parseDiskstats reads /proc/diskstats into counters by device name. Columns
// (whitespace separated, 1-based as the kernel's iostats document counts them
// after major, minor and name): 3 sectors read, 7 sectors written, 10 io
// ticks. Lines too short to carry io_ticks or with unparsable counters are
// skipped rather than read as zero.
func parseDiskstats(raw []byte) map[string]diskCounters {
	out := map[string]diskCounters{}
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) < 13 {
			continue
		}
		read, err1 := strconv.ParseUint(f[5], 10, 64)
		written, err2 := strconv.ParseUint(f[9], 10, 64)
		ticks, err3 := strconv.ParseUint(f[12], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		out[f[2]] = diskCounters{sectorsRead: read, sectorsWritten: written, ioTicks: ticks}
	}
	return out
}

// virtualDiskPrefixes name block devices that are not physical disks: their
// I/O is either memory (ram, zram), a file (loop) or a stack over the real
// disks (dm-* for LVM/crypt, md* for software RAID, nbd network devices), so
// counting them would count the same bytes twice. sr/fd are optical and
// floppy drives. Only the fallback uses this list; sysfs knows better.
var virtualDiskPrefixes = []string{"loop", "ram", "zram", "dm-", "md", "nbd", "sr", "fd"}

// physicalDisks keeps the whole physical disks of all. sysBlock, when known,
// is the set of /sys/block entries that do not resolve under
// /sys/devices/virtual: /sys/block lists whole disks only (partitions sit
// below their disk) and the kernel files every stacked or memory-backed
// device under devices/virtual, so that answer is exact. Without sysfs the
// names decide: virtualDiskPrefixes drop stacked devices, and a name that is
// another kept device's name plus a partition suffix (sda1 of sda,
// nvme0n1p1 of nvme0n1, mmcblk0p2 of mmcblk0) is a partition.
func physicalDisks(all map[string]diskCounters, sysBlock map[string]bool) map[string]diskCounters {
	out := map[string]diskCounters{}
	if sysBlock != nil {
		for name, c := range all {
			if sysBlock[name] {
				out[name] = c
			}
		}
		return out
	}
	for name, c := range all {
		if !hasAnyPrefix(name, virtualDiskPrefixes) {
			out[name] = c
		}
	}
	for name := range out {
		if isPartitionOf(name, out) {
			delete(out, name)
		}
	}
	return out
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// isPartitionOf reports whether name is a partition of another device in
// disks. A disk whose name ends in a digit separates its partitions with "p"
// (nvme0n1p1), which also keeps nvme0n10 from reading as nvme0n1's partition.
func isPartitionOf(name string, disks map[string]diskCounters) bool {
	for i := len(name) - 1; i > 0; i-- {
		if name[i] < '0' || name[i] > '9' {
			break
		}
		suffixStart := i
		parent := name[:suffixStart]
		if strings.HasSuffix(parent, "p") && len(parent) > 1 {
			if p := parent[:len(parent)-1]; lastIsDigit(p) {
				if _, ok := disks[p]; ok {
					return true
				}
			}
		}
		if !lastIsDigit(parent) {
			if _, ok := disks[parent]; ok {
				return true
			}
		}
	}
	return false
}

func lastIsDigit(s string) bool {
	return s != "" && s[len(s)-1] >= '0' && s[len(s)-1] <= '9'
}

// sysBlockDisks reads the physical whole disks sysfs lists under
// <sysRoot>/block, nil when the directory cannot be read (no /sys mounted
// in the container), which sends physicalDisks to the name fallback.
func sysBlockDisks(sysRoot string) map[string]bool {
	dir := filepath.Join(sysRoot, "block")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join(dir, e.Name()))
		if err != nil {
			// Very old kernels made /sys/block entries directories
			// rather than links; they cannot be told apart, so they count.
			out[e.Name()] = true
			continue
		}
		if !strings.Contains(filepath.ToSlash(target), "/devices/virtual/") {
			out[e.Name()] = true
		}
	}
	return out
}

// readDiskStats is the physical disks' counters from procRoot/diskstats,
// filtered through sysRoot. ok is false when diskstats cannot be read or no
// physical disk is left, so the caller reports nothing rather than zero.
// procfs and sysfs both describe the host's block devices from inside ODAC's
// container: diskstats is not namespaced, and the block class is not either.
func readDiskStats(procRoot, sysRoot string) (map[string]diskCounters, bool) {
	raw, err := os.ReadFile(filepath.Join(procRoot, "diskstats"))
	if err != nil {
		return nil, false
	}
	disks := physicalDisks(parseDiskstats(raw), sysBlockDisks(sysRoot))
	return disks, len(disks) > 0
}

// diskIOWindow is the disk part of system.stats over the window since the
// previous sample: the busiest disk's utilization (io_ticks delta over
// elapsed wall time, 0..100) and the read/write bytes per second summed
// across disks. Only disks present in both samples count, so a hot-plugged
// or removed disk does not skew a window. ok is false on the first sample,
// a zero or negative window, a counter that went backwards (a wrap or a
// device replaced under the same name), unreadable counters, or no disk in
// common, and the caller then reports nothing: the Cloud alerts on these
// values, and a made-up 0 would close a real incident.
func (i *Info) diskIOWindow() (busy int, read, write int64, ok bool) {
	disks, readable := diskStatsFn()
	if !readable {
		return 0, 0, 0, false
	}
	now := i.now()

	i.diskMu.Lock()
	defer i.diskMu.Unlock()
	prev, prevAt, had := i.lastDisk, i.lastDiskAt, i.hasDisk
	i.lastDisk, i.lastDiskAt, i.hasDisk = disks, now, true
	if !had {
		return 0, 0, 0, false
	}
	elapsed := now.Sub(prevAt)
	if elapsed <= 0 {
		return 0, 0, 0, false
	}

	var sumRead, sumWritten, maxTicks uint64
	common := 0
	for name, cur := range disks {
		p, seen := prev[name]
		if !seen {
			continue
		}
		if cur.sectorsRead < p.sectorsRead || cur.sectorsWritten < p.sectorsWritten || cur.ioTicks < p.ioTicks {
			return 0, 0, 0, false
		}
		common++
		sumRead += cur.sectorsRead - p.sectorsRead
		sumWritten += cur.sectorsWritten - p.sectorsWritten
		maxTicks = max(maxTicks, cur.ioTicks-p.ioTicks)
	}
	if common == 0 {
		return 0, 0, 0, false
	}

	secs := elapsed.Seconds()
	busy = clampPercent(int(math.Round(float64(maxTicks) / (secs * 1000) * 100)))
	read = int64(math.Round(float64(sumRead*sectorBytes) / secs))
	write = int64(math.Round(float64(sumWritten*sectorBytes) / secs))
	return busy, read, write, true
}

// diskIOField assembles system.stats' `diskio` member, nil when no member of
// it could be computed. busy, read and write come from one disk window and are
// present together; iowait comes from the CPU window and stands alone. Keys
// are alphabetical to match jscanon's literal-order contract.
func (i *Info) diskIOField(iowait int, iowaitOK bool) jscanon.Obj {
	busy, read, write, diskOK := i.diskIOWindow()
	var out jscanon.Obj
	if diskOK {
		out = append(out, jscanon.Field{K: "busy", V: busy})
	}
	if iowaitOK {
		out = append(out, jscanon.Field{K: "iowait", V: iowait})
	}
	if diskOK {
		out = append(out,
			jscanon.Field{K: "read", V: read},
			jscanon.Field{K: "write", V: write},
		)
	}
	return out
}
