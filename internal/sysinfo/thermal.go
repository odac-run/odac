package sysinfo

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"odac/internal/jscanon"
)

// thermalRediscoverInterval bounds how often the sensor files are searched
// for again. system.stats may tick every second, so a tick only reads the
// temp*_input files found here; a disk hot-plugged or a drivetemp module
// loaded later shows up within this window.
const thermalRediscoverInterval = 10 * time.Minute

// thermalMaxDisks caps the disks array so a storage server with dozens of
// drives cannot inflate every stats frame.
const thermalMaxDisks = 16

// thermalMinCelsius and thermalMaxCelsius bound a believable reading; a
// sensor outside them is unplugged, uncalibrated or glitching.
const (
	thermalMinCelsius = 1
	thermalMaxCelsius = 130
)

// diskNameRE is the allowlist of block device names a disk reading may
// carry onto the wire.
var diskNameRE = regexp.MustCompile(`^(sd[a-z]{1,3}|nvme\d{1,3}n\d{1,3}|hd[a-z]{1,3}|vd[a-z]{1,3})$`)

// nvmePathRE matches a native-multipath namespace path (nvme0c0n1), whose
// block device is the subsystem namespace (nvme0n1).
var nvmePathRE = regexp.MustCompile(`^nvme(\d{1,3})c\d{1,3}n(\d{1,3})$`)

// thermalSensors is the discovered set of temperature files: the CPU package
// inputs (one per socket) and one input per disk, sorted by name.
type thermalSensors struct {
	cpu   []string
	disks []diskSensor
}

// diskSensor ties a block device name to its temperature input file.
type diskSensor struct {
	name  string
	input string
}

// discoverThermal walks sysRoot/class/hwmon once and picks the CPU package
// and disk sensors. CPU sources are coretemp "Package id N" (or the older
// "Physical id N"), k10temp and zenpower Tdie (else Tctl), and cpu_thermal;
// when none exists, thermal zones whose type names the CPU or SoC are the
// fallback (ARM boards). Disks are the nvme and drivetemp hwmons, mapped to
// their block device through the hwmon's device link.
func discoverThermal(sysRoot string) thermalSensors {
	var sensors thermalSensors
	hwmonDir := filepath.Join(sysRoot, "class", "hwmon")
	entries, _ := os.ReadDir(hwmonDir)
	seen := map[string]bool{}
	for _, entry := range entries {
		dir := filepath.Join(hwmonDir, entry.Name())
		switch sysfsValue(dir, "name") {
		case "coretemp":
			sensors.cpu = append(sensors.cpu, labeledInputs(dir, "Package id ", "Physical id ")...)
		case "k10temp", "zenpower":
			if inputs := labeledInputs(dir, "Tdie"); len(inputs) > 0 {
				sensors.cpu = append(sensors.cpu, inputs...)
			} else if inputs := labeledInputs(dir, "Tctl"); len(inputs) > 0 {
				sensors.cpu = append(sensors.cpu, inputs...)
			} else {
				sensors.cpu = append(sensors.cpu, filepath.Join(dir, "temp1_input"))
			}
		case "cpu_thermal":
			sensors.cpu = append(sensors.cpu, filepath.Join(dir, "temp1_input"))
		case "nvme":
			if name := nvmeBlockName(filepath.Join(dir, "device")); name != "" && !seen[name] {
				seen[name] = true
				sensors.disks = append(sensors.disks, diskSensor{name: name, input: nvmeInput(dir)})
			}
		case "drivetemp":
			if name := scsiBlockName(filepath.Join(dir, "device")); name != "" && !seen[name] {
				seen[name] = true
				sensors.disks = append(sensors.disks, diskSensor{name: name, input: filepath.Join(dir, "temp1_input")})
			}
		}
	}
	if len(sensors.cpu) == 0 {
		sensors.cpu = thermalZoneInputs(filepath.Join(sysRoot, "class", "thermal"))
	}
	sort.Slice(sensors.disks, func(a, b int) bool { return sensors.disks[a].name < sensors.disks[b].name })
	if len(sensors.disks) > thermalMaxDisks {
		sensors.disks = sensors.disks[:thermalMaxDisks]
	}
	return sensors
}

// labeledInputs returns the temp*_input files whose temp*_label starts with
// one of the prefixes.
func labeledInputs(dir string, prefixes ...string) []string {
	labels, _ := filepath.Glob(filepath.Join(dir, "temp*_label"))
	sort.Strings(labels)
	var inputs []string
	for _, labelPath := range labels {
		label := sysfsValue(filepath.Dir(labelPath), filepath.Base(labelPath))
		for _, prefix := range prefixes {
			if strings.HasPrefix(label, prefix) {
				inputs = append(inputs, strings.TrimSuffix(labelPath, "_label")+"_input")
				break
			}
		}
	}
	return inputs
}

// nvmeInput prefers the "Composite" sensor, the drive's own summary, which
// the nvme driver exposes as temp1.
func nvmeInput(dir string) string {
	if inputs := labeledInputs(dir, "Composite"); len(inputs) > 0 {
		return inputs[0]
	}
	return filepath.Join(dir, "temp1_input")
}

// nvmeBlockName maps an nvme hwmon's device (the controller, e.g. nvme0) to
// its first namespace block device. The temperature belongs to the
// controller, so a multi-namespace drive is reported once.
func nvmeBlockName(device string) string {
	entries, err := os.ReadDir(device)
	if err != nil {
		return ""
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if m := nvmePathRE.FindStringSubmatch(name); m != nil {
			name = "nvme" + m[1] + "n" + m[2]
		}
		if strings.HasPrefix(name, "nvme") && diskNameRE.MatchString(name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	return names[0]
}

// scsiBlockName maps a drivetemp hwmon's device (the SCSI device, e.g.
// 0:0:0:0) to the block device listed under its block directory.
func scsiBlockName(device string) string {
	entries, err := os.ReadDir(filepath.Join(device, "block"))
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if diskNameRE.MatchString(entry.Name()) {
			return entry.Name()
		}
	}
	return ""
}

// thermalZoneInputs is the CPU fallback for hosts without a CPU hwmon: the
// thermal zones whose type names the CPU or SoC package.
func thermalZoneInputs(dir string) []string {
	zones, _ := filepath.Glob(filepath.Join(dir, "thermal_zone*"))
	sort.Strings(zones)
	var inputs []string
	for _, zone := range zones {
		kind := strings.ToLower(sysfsValue(zone, "type"))
		if strings.Contains(kind, "cpu") || strings.Contains(kind, "soc") || kind == "x86_pkg_temp" {
			inputs = append(inputs, filepath.Join(zone, "temp"))
		}
	}
	return inputs
}

// readCelsius reads one millidegree input as whole degrees. ok is false
// when the file is unreadable or the value falls outside the believable
// range.
func readCelsius(path string) (int, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	milli, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, false
	}
	celsius := int(math.Round(float64(milli) / 1000))
	if celsius < thermalMinCelsius || celsius > thermalMaxCelsius {
		return 0, false
	}
	return celsius, true
}

// thermalField renders the `thermal` member of system.stats: the hottest
// CPU package (0 when none reports) and one entry per disk (empty when
// none). GPU temperatures stay in `gpu[].temperature`.
func (i *Info) thermalField() jscanon.Obj {
	sensors := i.thermalSensors()

	cpu := 0
	for _, path := range sensors.cpu {
		if celsius, ok := readCelsius(path); ok && celsius > cpu {
			cpu = celsius
		}
	}
	disks := make([]any, 0, len(sensors.disks))
	for _, disk := range sensors.disks {
		if celsius, ok := readCelsius(disk.input); ok {
			disks = append(disks, jscanon.Obj{
				{K: "name", V: disk.name},
				{K: "temp", V: celsius},
			})
		}
	}
	return jscanon.Obj{
		{K: "cpu", V: cpu},
		{K: "disks", V: disks},
	}
}

// thermalSensors returns the cached sensor set, rediscovering it at most
// every thermalRediscoverInterval.
func (i *Info) thermalSensors() thermalSensors {
	i.thermalMu.Lock()
	defer i.thermalMu.Unlock()
	now := i.now()
	if !i.hasThermal || now.Sub(i.thermalAt) >= thermalRediscoverInterval {
		i.thermal = thermalDiscover()
		i.thermalAt = now
		i.hasThermal = true
	}
	return i.thermal
}
