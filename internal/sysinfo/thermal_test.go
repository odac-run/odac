package sysinfo

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"odac/internal/jscanon"
)

// fakeSys builds a sysfs tree under a temp dir.
type fakeSys struct {
	t    *testing.T
	root string
}

func newFakeSys(t *testing.T) *fakeSys {
	return &fakeSys{t: t, root: t.TempDir()}
}

func (f *fakeSys) write(rel, content string) {
	f.t.Helper()
	path := filepath.Join(f.root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content+"\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeSys) mkdir(rel string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Join(f.root, rel), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

// link makes rel a symlink to target (both relative to the root), the way
// /sys/class/hwmon/hwmonN/device points into /sys/devices.
func (f *fakeSys) link(rel, target string) {
	f.t.Helper()
	f.mkdir(target)
	if err := os.MkdirAll(filepath.Dir(filepath.Join(f.root, rel)), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(f.root, target), filepath.Join(f.root, rel)); err != nil {
		f.t.Fatal(err)
	}
}

// hwmon writes one hwmon device: its name and temp sensors (label may be
// empty for an unlabeled input).
func (f *fakeSys) hwmon(n int, name string, temps ...[3]string) string {
	dir := filepath.Join("class", "hwmon", "hwmon"+strconv.Itoa(n))
	f.write(filepath.Join(dir, "name"), name)
	for _, temp := range temps {
		f.write(filepath.Join(dir, "temp"+temp[0]+"_input"), temp[2])
		if temp[1] != "" {
			f.write(filepath.Join(dir, "temp"+temp[0]+"_label"), temp[1])
		}
	}
	return dir
}

// thermalOf discovers and reads the fake tree through the Stats code path.
func thermalOf(t *testing.T, root string) (int, []any) {
	t.Helper()
	orig := thermalDiscover
	thermalDiscover = func() thermalSensors { return discoverThermal(root) }
	defer func() { thermalDiscover = orig }()

	obj := New(nil, nil).thermalField()
	if len(obj) != 2 || obj[0].K != "cpu" || obj[1].K != "disks" {
		t.Fatalf("thermal shape = %v", obj)
	}
	return obj[0].V.(int), obj[1].V.([]any)
}

func disk(name string, temp int) jscanon.Obj {
	return jscanon.Obj{{K: "name", V: name}, {K: "temp", V: temp}}
}

func TestThermal(t *testing.T) {
	cases := []struct {
		name      string
		build     func(f *fakeSys)
		wantCPU   int
		wantDisks []any
	}{
		{
			name: "coretemp multi-package reports the hottest socket",
			build: func(f *fakeSys) {
				f.hwmon(0, "coretemp",
					[3]string{"1", "Package id 0", "52000"},
					[3]string{"2", "Core 0", "99000"})
				f.hwmon(1, "coretemp",
					[3]string{"1", "Package id 1", "61400"},
					[3]string{"2", "Core 0", "98000"})
			},
			wantCPU:   61,
			wantDisks: []any{},
		},
		{
			name: "k10temp Tctl",
			build: func(f *fakeSys) {
				f.hwmon(0, "k10temp",
					[3]string{"1", "Tctl", "47500"},
					[3]string{"3", "Tccd1", "90000"})
			},
			wantCPU:   48,
			wantDisks: []any{},
		},
		{
			name: "k10temp prefers Tdie over the offset Tctl",
			build: func(f *fakeSys) {
				f.hwmon(0, "k10temp",
					[3]string{"1", "Tctl", "70000"},
					[3]string{"2", "Tdie", "50000"})
			},
			wantCPU:   50,
			wantDisks: []any{},
		},
		{
			name: "nvme and drivetemp map to block names",
			build: func(f *fakeSys) {
				f.hwmon(0, "coretemp", [3]string{"1", "Package id 0", "40000"})
				nvme := f.hwmon(1, "nvme",
					[3]string{"1", "Composite", "38850"},
					[3]string{"2", "Sensor 1", "80000"})
				f.link(filepath.Join(nvme, "device"), "devices/pci0/nvme/nvme0")
				f.mkdir("devices/pci0/nvme/nvme0/nvme0n1")
				f.mkdir("devices/pci0/nvme/nvme0/nvme0n2")
				sata := f.hwmon(2, "drivetemp", [3]string{"1", "", "33000"})
				f.link(filepath.Join(sata, "device"), "devices/pci1/host0/target0:0:0/0:0:0:0")
				f.mkdir("devices/pci1/host0/target0:0:0/0:0:0:0/block/sda")
				multipath := f.hwmon(3, "nvme", [3]string{"1", "Composite", "41000"})
				f.link(filepath.Join(multipath, "device"), "devices/pci2/nvme/nvme1")
				f.mkdir("devices/pci2/nvme/nvme1/nvme1c1n1")
			},
			wantCPU:   40,
			wantDisks: []any{disk("nvme0n1", 39), disk("nvme1n1", 41), disk("sda", 33)},
		},
		{
			name: "names outside the allowlist are dropped",
			build: func(f *fakeSys) {
				odd := f.hwmon(0, "drivetemp", [3]string{"1", "", "30000"})
				f.link(filepath.Join(odd, "device"), "devices/host0/0:0:0:0")
				f.mkdir("devices/host0/0:0:0:0/block/sr0")
				evil := f.hwmon(1, "nvme", [3]string{"1", "Composite", "30000"})
				f.link(filepath.Join(evil, "device"), "devices/nvme/nvme9")
				f.mkdir("devices/nvme/nvme9/nvme9n1;rm")
				f.mkdir("devices/nvme/nvme9/nvme9999n1")
			},
			wantCPU:   0,
			wantDisks: []any{},
		},
		{
			name: "out-of-range values are dropped",
			build: func(f *fakeSys) {
				f.hwmon(0, "coretemp", [3]string{"1", "Package id 0", "-273000"})
				f.hwmon(1, "coretemp", [3]string{"1", "Package id 1", "255000"})
				hot := f.hwmon(2, "drivetemp", [3]string{"1", "", "131000"})
				f.link(filepath.Join(hot, "device"), "devices/h0/0:0:0:0")
				f.mkdir("devices/h0/0:0:0:0/block/sda")
				zero := f.hwmon(3, "drivetemp", [3]string{"1", "", "0"})
				f.link(filepath.Join(zero, "device"), "devices/h1/1:0:0:0")
				f.mkdir("devices/h1/1:0:0:0/block/sdb")
				ok := f.hwmon(4, "drivetemp", [3]string{"1", "", "130000"})
				f.link(filepath.Join(ok, "device"), "devices/h2/2:0:0:0")
				f.mkdir("devices/h2/2:0:0:0/block/sdc")
			},
			wantCPU:   0,
			wantDisks: []any{disk("sdc", 130)},
		},
		{
			name: "ARM thermal zone fallback",
			build: func(f *fakeSys) {
				f.write("class/thermal/thermal_zone0/type", "cpu-thermal")
				f.write("class/thermal/thermal_zone0/temp", "45277")
				f.write("class/thermal/thermal_zone1/type", "gpu-thermal")
				f.write("class/thermal/thermal_zone1/temp", "90000")
			},
			wantCPU:   45,
			wantDisks: []any{},
		},
		{
			name:      "missing hwmon reports zeros",
			build:     func(f *fakeSys) {},
			wantCPU:   0,
			wantDisks: []any{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSys(t)
			tc.build(f)
			cpu, disks := thermalOf(t, f.root)
			if cpu != tc.wantCPU {
				t.Errorf("cpu = %d, want %d", cpu, tc.wantCPU)
			}
			if !reflect.DeepEqual(disks, tc.wantDisks) {
				t.Errorf("disks = %v, want %v", disks, tc.wantDisks)
			}
		})
	}
}

// TestThermalDiskCap pins the 16-disk cap, keeping the first names in order.
func TestThermalDiskCap(t *testing.T) {
	f := newFakeSys(t)
	for n := 0; n < 20; n++ {
		dir := f.hwmon(n, "drivetemp", [3]string{"1", "", "30000"})
		scsi := filepath.Join("devices", "h"+strconv.Itoa(n), "0:0:0:0")
		f.link(filepath.Join(dir, "device"), scsi)
		f.mkdir(filepath.Join(scsi, "block", "sd"+string(rune('a'+n))))
	}
	sensors := discoverThermal(f.root)
	if len(sensors.disks) != thermalMaxDisks {
		t.Fatalf("disks = %d, want %d", len(sensors.disks), thermalMaxDisks)
	}
	if sensors.disks[0].name != "sda" || sensors.disks[15].name != "sdp" {
		t.Errorf("cap kept %s..%s", sensors.disks[0].name, sensors.disks[15].name)
	}
}

// TestThermalDiscoveryIsCached proves a stats tick does not walk sysfs:
// discovery runs once per thermalRediscoverInterval.
func TestThermalDiscoveryIsCached(t *testing.T) {
	calls := 0
	orig := thermalDiscover
	thermalDiscover = func() thermalSensors { calls++; return thermalSensors{} }
	defer func() { thermalDiscover = orig }()

	clock := time.Unix(1000, 0)
	i := New(nil, nil)
	i.now = func() time.Time { return clock }
	for n := 0; n < 5; n++ {
		i.thermalField()
		clock = clock.Add(time.Second)
	}
	if calls != 1 {
		t.Fatalf("discovery ran %d times in 5s, want 1", calls)
	}
	clock = clock.Add(thermalRediscoverInterval)
	i.thermalField()
	if calls != 2 {
		t.Fatalf("discovery ran %d times after the interval, want 2", calls)
	}
}
