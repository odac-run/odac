package sysinfo

import (
	"path/filepath"
	"testing"

	"odac/internal/jscanon"
)

const (
	x86Bare = "processor\t: 0\nflags\t\t: fpu vme sse sse2 avx2\n"
	x86VM   = "processor\t: 0\nflags\t\t: fpu vme sse sse2 hypervisor avx2\n"
	armInfo = "processor\t: 0\nFeatures\t: fp asimd evtstrm aes\n"
)

func TestDetectVirtual(t *testing.T) {
	cases := []struct {
		name        string
		cpuinfo     string
		files       map[string]string
		wantVirtual bool
		wantKnown   bool
	}{
		{
			name:        "x86 hypervisor flag",
			cpuinfo:     x86VM,
			files:       map[string]string{"class/dmi/id/sys_vendor": "Dell Inc."},
			wantVirtual: true, wantKnown: true,
		},
		{
			name:        "x86 hypervisor flag without DMI",
			cpuinfo:     x86VM,
			wantVirtual: true, wantKnown: true,
		},
		{
			name:    "x86 bare metal with a real vendor",
			cpuinfo: x86Bare,
			files: map[string]string{
				"class/dmi/id/sys_vendor":   "Supermicro",
				"class/dmi/id/product_name": "SYS-5019C-M",
				"class/dmi/id/bios_vendor":  "American Megatrends Inc.",
			},
			wantVirtual: false, wantKnown: true,
		},
		{
			name:    "AWS metal is bare metal",
			cpuinfo: x86Bare,
			files: map[string]string{
				"class/dmi/id/sys_vendor":   "Amazon EC2",
				"class/dmi/id/product_name": "m7i.metal-24xl",
				"class/dmi/id/bios_vendor":  "Amazon EC2",
			},
			wantVirtual: false, wantKnown: true,
		},
		{
			name:    "AWS Graviton instance",
			cpuinfo: armInfo,
			files: map[string]string{
				"class/dmi/id/sys_vendor":   "Amazon EC2",
				"class/dmi/id/product_name": "c7g.large",
			},
			wantVirtual: true, wantKnown: true,
		},
		{
			name:    "QEMU Q35 with the flag hidden",
			cpuinfo: x86Bare,
			files: map[string]string{
				"class/dmi/id/sys_vendor":   "Hetzner",
				"class/dmi/id/product_name": "Standard PC (Q35 + ICH9, 2009)",
			},
			wantVirtual: true, wantKnown: true,
		},
		{
			name:    "Hetzner vServer on ARM",
			cpuinfo: armInfo,
			files: map[string]string{
				"class/dmi/id/sys_vendor":   "Hetzner",
				"class/dmi/id/product_name": "vServer",
			},
			wantVirtual: true, wantKnown: true,
		},
		{
			name:    "Azure",
			cpuinfo: x86Bare,
			files: map[string]string{
				"class/dmi/id/sys_vendor":   "Microsoft Corporation",
				"class/dmi/id/product_name": "Virtual Machine",
			},
			wantVirtual: true, wantKnown: true,
		},
		{
			name:    "Microsoft hardware is not a VM",
			cpuinfo: x86Bare,
			files: map[string]string{
				"class/dmi/id/sys_vendor":   "Microsoft Corporation",
				"class/dmi/id/product_name": "Surface Pro 7",
			},
			wantVirtual: false, wantKnown: true,
		},
		{
			name:    "DigitalOcean droplet",
			cpuinfo: x86Bare,
			files: map[string]string{
				"class/dmi/id/sys_vendor":   "DigitalOcean",
				"class/dmi/id/product_name": "Droplet",
			},
			wantVirtual: true, wantKnown: true,
		},
		{
			name:    "VMware",
			cpuinfo: x86Bare,
			files: map[string]string{
				"class/dmi/id/sys_vendor":   "VMware, Inc.",
				"class/dmi/id/product_name": "VMware20,1",
			},
			wantVirtual: true, wantKnown: true,
		},
		{
			name:    "VirtualBox",
			cpuinfo: x86Bare,
			files: map[string]string{
				"class/dmi/id/sys_vendor":  "innotek GmbH",
				"class/dmi/id/bios_vendor": "innotek GmbH",
			},
			wantVirtual: true, wantKnown: true,
		},
		{
			name:    "Xen HVM",
			cpuinfo: x86Bare,
			files: map[string]string{
				"class/dmi/id/sys_vendor":   "Xen",
				"class/dmi/id/product_name": "HVM domU",
			},
			wantVirtual: true, wantKnown: true,
		},
		{
			name:    "a vendor merely starting with xen is real",
			cpuinfo: x86Bare,
			files: map[string]string{
				"class/dmi/id/sys_vendor":   "Xenon Systems",
				"class/dmi/id/product_name": "NitroMax",
			},
			wantVirtual: false, wantKnown: true,
		},
		{
			name:        "Xen on ARM via /sys/hypervisor",
			cpuinfo:     armInfo,
			files:       map[string]string{"hypervisor/type": "xen"},
			wantVirtual: true, wantKnown: true,
		},
		{
			name:    "device-tree hypervisor node",
			cpuinfo: armInfo,
			files: map[string]string{
				"firmware/devicetree/base/compatible":            "xen,xenvm",
				"firmware/devicetree/base/hypervisor/compatible": "xen,xen",
			},
			wantVirtual: true, wantKnown: true,
		},
		{
			name:        "QEMU virt machine on ARM",
			cpuinfo:     armInfo,
			files:       map[string]string{"firmware/devicetree/base/compatible": "linux,dummy-virt"},
			wantVirtual: true, wantKnown: true,
		},
		{
			name:        "Raspberry Pi via device tree",
			cpuinfo:     armInfo,
			files:       map[string]string{"firmware/devicetree/base/compatible": "raspberrypi,4-model-b\x00brcm,bcm2711"},
			wantVirtual: false, wantKnown: true,
		},
		{
			name:        "ARM server with DMI",
			cpuinfo:     armInfo,
			files:       map[string]string{"class/dmi/id/sys_vendor": "GIGABYTE"},
			wantVirtual: false, wantKnown: true,
		},
		{
			name:      "x86 without DMI is unknown",
			cpuinfo:   x86Bare,
			wantKnown: false,
		},
		{
			name:      "ARM without DMI or device tree is unknown",
			cpuinfo:   armInfo,
			wantKnown: false,
		},
		{
			name:      "unreadable cpuinfo is unknown",
			files:     map[string]string{"class/dmi/id/sys_vendor": "Supermicro"},
			wantKnown: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeSys(t)
			for rel, content := range tc.files {
				f.write(filepath.Join("sys", rel), content)
			}
			if tc.cpuinfo != "" {
				f.write("proc/cpuinfo", tc.cpuinfo)
			}
			virtual, known := detectVirtual(filepath.Join(f.root, "sys"), filepath.Join(f.root, "proc"))
			if known != tc.wantKnown || (known && virtual != tc.wantVirtual) {
				t.Errorf("detectVirtual = (%v, %v), want (%v, %v)", virtual, known, tc.wantVirtual, tc.wantKnown)
			}
		})
	}
}

// TestVirtualField pins the system.info contract: a known answer is a bool
// placed after version, an unknown one omits the field, and the probe runs
// once per process.
func TestVirtualField(t *testing.T) {
	field := func(info jscanon.Obj, key string) (any, int) {
		for idx, kv := range info {
			if kv.K == key {
				return kv.V, idx
			}
		}
		return nil, -1
	}

	orig := virtualProbe
	defer func() { virtualProbe = orig }()

	calls := 0
	virtualProbe = func() (bool, bool) { calls++; return true, true }
	i := New(nil, nil)
	info := i.Get()
	i.Get()
	value, idx := field(info, "virtual")
	_, versionIdx := field(info, "version")
	if value != true || idx != versionIdx+1 {
		t.Errorf("virtual = %v at %d, want true right after version (%d)", value, idx, versionIdx)
	}
	if calls != 1 {
		t.Errorf("probe ran %d times, want 1", calls)
	}

	virtualProbe = func() (bool, bool) { return false, true }
	if value, _ := field(New(nil, nil).Get(), "virtual"); value != false {
		t.Errorf("bare metal virtual = %v, want false", value)
	}

	virtualProbe = func() (bool, bool) { return false, false }
	if _, idx := field(New(nil, nil).Get(), "virtual"); idx >= 0 {
		t.Error("unknown virtualization must omit the field")
	}
}
