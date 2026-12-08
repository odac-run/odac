package sysinfo

import (
	"os"
	"path/filepath"
	"strings"
)

// procRoot is a test seam over procfs. /proc/cpuinfo is rendered by the
// kernel, and a container shares the host's kernel, so it describes the host.
var procRoot = "/proc"

// vmDMIPrefixes are lowercase prefixes of a DMI product_name, sys_vendor,
// board_vendor or bios_vendor that only a hypervisor sets. The table follows
// systemd's detect_vm_dmi_vendor plus the cloud vendors it lacks. "Amazon EC2"
// and the two compound rules (Microsoft "Virtual Machine", Hetzner "vServer")
// live in dmiVirtual because a vendor alone does not decide them.
var vmDMIPrefixes = []string{
	"alibaba cloud ecs",
	"apple virtualization",
	"bhyve",
	"bochs",
	"digitalocean",
	"google compute engine",
	"hvm domu",
	"hyper-v",
	"innotek gmbh",
	"kubevirt",
	"kvm",
	"nutanix ahv",
	"openstack",
	"parallels",
	"qemu",
	"standard pc (",
	"virtualbox",
	"vmware",
}

// detectVirtual reports whether the host kernel runs under a hypervisor.
// known is false when the sources do not settle it, and the caller then
// omits the answer instead of guessing bare metal. Every source is a kernel
// view of the host (cpuinfo, DMI, /sys/hypervisor, the device tree), never
// the container runtime, which is why systemd-detect-virt is not used.
//
// Decision rules, in order:
//  1. The x86 "hypervisor" CPU flag (CPUID leaf 1, ECX bit 31) means virtual.
//     Every x86 hypervisor sets it, and AWS *.metal hosts do not.
//  2. A non-empty /sys/hypervisor/type (Xen, including ARM) means virtual.
//  3. A device-tree "hypervisor" node or a "linux,dummy-virt" machine (QEMU
//     on ARM) means virtual.
//  4. A DMI field matching vmDMIPrefixes, or one of dmiVirtual's compound
//     rules, means virtual. "Amazon EC2" counts unless the product name is a
//     *.metal instance type.
//  5. Otherwise bare metal needs positive evidence: a readable cpuinfo and a
//     readable DMI sys_vendor, plus, on x86, a flags line that lacks
//     "hypervisor". A non-x86 host without DMI may prove it through its
//     device tree instead. Anything less is unknown.
func detectVirtual(sysRoot, procDir string) (virtual, known bool) {
	cpuinfoOK, isX86, hypervisorFlag := cpuFlags(filepath.Join(procDir, "cpuinfo"))
	if hypervisorFlag {
		return true, true
	}
	if sysfsValue(filepath.Join(sysRoot, "hypervisor"), "type") != "" {
		return true, true
	}

	dt := filepath.Join(sysRoot, "firmware", "devicetree", "base")
	if pathExists(filepath.Join(dt, "hypervisor")) {
		return true, true
	}
	compatible, dtErr := os.ReadFile(filepath.Join(dt, "compatible"))
	if dtErr == nil && strings.Contains(string(compatible), "linux,dummy-virt") {
		return true, true
	}

	dmi := filepath.Join(sysRoot, "class", "dmi", "id")
	vendor := strings.ToLower(sysfsValue(dmi, "sys_vendor"))
	fields := map[string]string{
		"bios_vendor":  strings.ToLower(sysfsValue(dmi, "bios_vendor")),
		"board_vendor": strings.ToLower(sysfsValue(dmi, "board_vendor")),
		"product_name": strings.ToLower(sysfsValue(dmi, "product_name")),
		"sys_vendor":   vendor,
	}
	if dmiVirtual(fields) {
		return true, true
	}

	if !cpuinfoOK {
		return false, false
	}
	if isX86 {
		return false, vendor != ""
	}
	if vendor != "" || dtErr == nil {
		return false, true
	}
	return false, false
}

// dmiVirtual applies rule 4 of detectVirtual to lowercased DMI fields.
func dmiVirtual(fields map[string]string) bool {
	product := fields["product_name"]
	vendor := fields["sys_vendor"]
	for _, value := range fields {
		if strings.HasPrefix(value, "amazon ec2") {
			return !strings.Contains(product, ".metal")
		}
	}
	for _, value := range fields {
		if value == "xen" {
			return true
		}
		for _, prefix := range vmDMIPrefixes {
			if strings.HasPrefix(value, prefix) {
				return true
			}
		}
	}
	if strings.HasPrefix(vendor, "microsoft") && product == "virtual machine" {
		return true
	}
	if strings.HasPrefix(vendor, "hetzner") && product == "vserver" {
		return true
	}
	return product == "droplet"
}

// cpuFlags reads /proc/cpuinfo. isX86 is true when a "flags" line exists
// (ARM kernels print "Features" instead), and hypervisor when that line
// carries the hypervisor flag. ok is false when the file is unreadable.
func cpuFlags(path string) (ok, isX86, hypervisor bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, false, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, found := strings.Cut(line, ":")
		if !found || strings.TrimSpace(key) != "flags" {
			continue
		}
		for _, flag := range strings.Fields(value) {
			if flag == "hypervisor" {
				return true, true, true
			}
		}
		return true, true, false
	}
	return true, false, false
}

// virtualField returns the cached host virtualization verdict for
// system.info. It is static for the life of the process, so it is probed
// once; nil means unknown and Get omits the field.
func (i *Info) virtualField() any {
	i.virtualOnce.Do(func() {
		if virtual, known := virtualProbe(); known {
			i.virtual = &virtual
		}
	})
	if i.virtual == nil {
		return nil
	}
	return *i.virtual
}
