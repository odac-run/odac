package sysinfo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"odac/internal/jscanon"
)

const (
	// smartMaxDisks bounds one report on a storage server with very many
	// drives, and with it the time a round can take.
	smartMaxDisks = 64

	// smartDiskTimeout is what one drive may take to answer. A failing drive
	// retries internally for a long time, and the others still get their turn.
	smartDiskTimeout = 30 * time.Second

	// smartRoundTimeout bounds a whole round, so it ends well before the next.
	smartRoundTimeout = 10 * time.Minute

	// smartMaxOutput is far above any report. Past it smartctl is not worth
	// this server's memory.
	smartMaxOutput = 1 << 20

	// smartAsleepExit is the exit status asked of smartctl for a drive it left
	// asleep. smartctl's own statuses never set these two bits together: it
	// either rejects its arguments (1) or fails to open the device (2).
	smartAsleepExit = smartExitUsage | smartExitOpen

	// smartMaxCount is the largest sector count taken at face value. Vendors
	// pack other data into the high bytes of a raw value.
	smartMaxCount = 1<<32 - 1
)

// The bits of smartctl's exit status that mean nothing was read. The higher
// bits describe the drive (failing now, failed before, errors logged) or one
// optional command it refused, and come with a readable report.
const (
	smartExitUsage = 1 << 0
	smartExitOpen  = 1 << 1
)

// smartNameRE allows the devices smartctl is run on: whole SATA, SAS, IDE and
// NVMe disks. A name only ever comes from sysfs, but it ends up in an argument
// of a privileged process.
var smartNameRE = regexp.MustCompile(`^(sd[a-z]{1,3}|hd[a-z]|nvme\d{1,3}n\d{1,3})$`)

// smartDiscover / smartRun are test seams over sysfs and smartctl.
var (
	smartDiscover = func() []string { return smartDisks(sysfsRoot) }
	smartRun      = runSmartctl
)

// DiskHealth reports what the physical disks say about their own condition,
// for the Hub's disk.health task. It is nil when there is nothing to report:
// on a virtual host, whose disks are the hypervisor's to watch, on a host not
// known to be physical, without smartctl, and when no disk has SMART (a
// hardware RAID volume, many USB enclosures).
//
// The values are the drive's own, without a verdict, so what counts as
// failing can change without an agent release. A field the drive did not
// report is left out, never zeroed, because a zero would read as recovery. A
// drive in standby is not woken and carries only its name and asleep.
//
// It reads one drive at a time and can take minutes. A call that arrives while
// another is still running returns nil.
func (i *Info) DiskHealth() []any {
	if i.virtualField() != any(false) {
		return nil
	}
	if !i.smartMu.TryLock() {
		return nil
	}
	defer i.smartMu.Unlock()

	round, cancel := context.WithTimeout(context.Background(), smartRoundTimeout)
	defer cancel()

	var out []any
	seen := map[string]bool{}
	for _, name := range smartDiscover() {
		if round.Err() != nil {
			break
		}
		disk, ok := readSmart(round, name)
		if !ok {
			continue
		}
		// Two paths to one drive (SAS multipath, NVMe namespaces) are one drive.
		if disk.id != "" {
			if seen[disk.id] {
				continue
			}
			seen[disk.id] = true
		}
		out = append(out, disk.fields())
	}
	return out
}

// smartDisks lists the disks under sysRoot/block that may have SMART, sorted
// by name. Stacked and memory-backed devices live under devices/virtual and
// are left out, except an NVMe disk with native multipath, which the kernel
// also files there.
func smartDisks(sysRoot string) []string {
	dir := filepath.Join(sysRoot, "block")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		if !smartNameRE.MatchString(entry.Name()) {
			continue
		}
		if target, err := os.Readlink(filepath.Join(dir, entry.Name())); err == nil {
			target = filepath.ToSlash(target)
			if strings.Contains(target, "/devices/virtual/") && !strings.Contains(target, "/nvme-subsystem/") {
				continue
			}
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	if len(names) > smartMaxDisks {
		names = names[:smartMaxDisks]
	}
	return names
}

// runSmartctl returns smartctl's JSON for one disk and its exit status. err is
// set only when there is no exit status to judge: smartctl is missing, or it
// was killed at the deadline.
//
// --nocheck keeps a sleeping drive asleep. --log=ssd adds the standard wear
// indicator of SATA and SAS SSDs; NVMe has it in its health log.
func runSmartctl(ctx context.Context, name string) ([]byte, int, error) {
	bin, err := lookPath("smartctl")
	if err != nil {
		return nil, 0, err
	}
	cmd := exec.CommandContext(ctx, bin,
		"--json=c", "--nocheck=standby,"+strconv.Itoa(smartAsleepExit),
		"--info", "--health", "--attributes", "--log=ssd", "/dev/"+name)
	cmd.WaitDelay = time.Second
	var stdout smartOutput
	cmd.Stdout = &stdout
	err = cmd.Run()
	if ctx.Err() != nil {
		return nil, 0, ctx.Err()
	}
	if stdout.over {
		return nil, 0, errSmartOutput
	}
	out := stdout.buf.Bytes()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.Exited() {
		return out, exit.ExitCode(), nil
	}
	return out, 0, err
}

var errSmartOutput = errors.New("smartctl printed too much")

// smartOutput holds up to smartMaxOutput bytes and ends the command that prints
// more. The buffer is a field, so io.Copy cannot reach its ReadFrom.
type smartOutput struct {
	buf  bytes.Buffer
	over bool
}

func (o *smartOutput) Write(p []byte) (int, error) {
	if o.buf.Len()+len(p) > smartMaxOutput {
		o.over = true
		return 0, errSmartOutput
	}
	return o.buf.Write(p)
}

// readSmart reads one disk. ok is false when it has nothing to report.
func readSmart(round context.Context, name string) (smartDisk, bool) {
	if !smartNameRE.MatchString(name) {
		return smartDisk{}, false
	}
	ctx, cancel := context.WithTimeout(round, smartDiskTimeout)
	defer cancel()
	raw, status, err := smartRun(ctx, name)
	if err != nil {
		return smartDisk{}, false
	}
	return parseSmart(name, raw, status)
}

// smartDisk is one drive's health in the same terms whatever its protocol. A
// nil field was not reported.
type smartDisk struct {
	name   string
	id     string
	kind   string
	asleep bool

	// passed is the drive's overall verdict. NVMe has none of its own:
	// smartctl derives it from critical, where a merely hot drive fails too.
	passed *bool
	// critical is the NVMe critical warning bit field.
	critical *int64
	// reallocated counts the sectors replaced so far, pending the ones waiting
	// for it, uncorrectable the ones the drive's own scan could not read.
	reallocated   *int64
	pending       *int64
	uncorrectable *int64
	// used is the percentage of the rated endurance spent. It can pass 100.
	used *int64
}

// fields renders the wire form, keys in the order of the contract.
func (d smartDisk) fields() jscanon.Obj {
	obj := jscanon.Obj{{K: "name", V: d.name}}
	if d.asleep {
		return append(obj, jscanon.Field{K: "asleep", V: true})
	}
	if d.id != "" {
		obj = append(obj, jscanon.Field{K: "id", V: d.id})
	}
	obj = append(obj, jscanon.Field{K: "kind", V: d.kind})
	if d.passed != nil {
		obj = append(obj, jscanon.Field{K: "passed", V: *d.passed})
	}
	for _, f := range []struct {
		key   string
		value *int64
	}{
		{"critical", d.critical},
		{"reallocated", d.reallocated},
		{"pending", d.pending},
		{"uncorrectable", d.uncorrectable},
		{"used", d.used},
	} {
		if f.value != nil {
			obj = append(obj, jscanon.Field{K: f.key, V: *f.value})
		}
	}
	return obj
}

// smartReport is the part of smartctl's JSON this package reads.
type smartReport struct {
	Device struct {
		Protocol string `json:"protocol"`
	} `json:"device"`
	Model  string `json:"model_name"`
	Serial string `json:"serial_number"`
	Status struct {
		Passed *bool `json:"passed"`
		SCSI   struct {
			ASC  int `json:"asc"`
			ASCQ int `json:"ascq"`
		} `json:"scsi"`
	} `json:"smart_status"`
	Endurance struct {
		Used *int64 `json:"current_percent"`
	} `json:"endurance_used"`

	Attributes struct {
		Table []smartAttribute `json:"table"`
	} `json:"ata_smart_attributes"`
	Statistics struct {
		Pages []struct {
			Number int `json:"number"`
			Table  []struct {
				Offset int    `json:"offset"`
				Value  *int64 `json:"value"`
			} `json:"table"`
		} `json:"pages"`
	} `json:"ata_device_statistics"`

	NVMe struct {
		Critical *int64 `json:"critical_warning"`
	} `json:"nvme_smart_health_information_log"`

	GrownDefects *int64 `json:"scsi_grown_defect_list"`
}

type smartAttribute struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Raw  struct {
		String string `json:"string"`
	} `json:"raw"`
}

// parseSmart normalizes one smartctl run. ok is false when the disk was not
// read or reported nothing about its health.
func parseSmart(name string, raw []byte, status int) (smartDisk, bool) {
	disk := smartDisk{name: name}
	if status == smartAsleepExit {
		disk.asleep = true
		return disk, true
	}
	if status&(smartExitUsage|smartExitOpen) != 0 {
		return smartDisk{}, false
	}
	var report smartReport
	if json.Unmarshal(raw, &report) != nil {
		return smartDisk{}, false
	}

	switch report.Device.Protocol {
	case "ATA":
		disk.kind = "ata"
		disk.passed = report.Status.Passed
		disk.reallocated = report.sectors(5)
		disk.pending = report.sectors(197)
		disk.uncorrectable = report.sectors(198)
		disk.used = report.ataEndurance()
	case "NVMe":
		disk.kind = "nvme"
		disk.critical = report.NVMe.Critical
		disk.used = report.Endurance.Used
	case "SCSI":
		disk.kind = "scsi"
		if !report.scsiClimate() {
			disk.passed = report.Status.Passed
		}
		disk.reallocated = report.GrownDefects
		disk.used = report.Endurance.Used
	default:
		return smartDisk{}, false
	}
	if disk.passed == nil && disk.critical == nil && disk.reallocated == nil &&
		disk.pending == nil && disk.uncorrectable == nil && disk.used == nil {
		return smartDisk{}, false
	}
	disk.id = smartID(report.Model, report.Serial)
	return disk, true
}

// scsiClimate reports whether a SCSI drive's warning is about its surroundings
// (temperature, humidity). smartctl calls any warning a failed health check, but
// this one says nothing about the drive's condition.
func (r smartReport) scsiClimate() bool {
	s := r.Status.SCSI
	return s.ASC == 0x0b && (s.ASCQ == 0x01 || s.ASCQ >= 0x0a && s.ASCQ <= 0x11)
}

// smartSectorNames are the names under which an attribute id really counts bad
// sectors. Ids are not standardized, and some SSDs keep something else there,
// such as the amount of data read under 198.
var smartSectorNames = map[int]*regexp.Regexp{
	5:   regexp.MustCompile(`^(Realloc|Retired_B)|Bad_Bl`),
	197: regexp.MustCompile(`Pending`),
	198: regexp.MustCompile(`^(Offline_U|Uncorrectable_Sector)`),
}

// sectors reads a sector count from the ATA attribute table. The printed form
// is used because raw.value still has the vendor's extra words packed into it:
// "8 (0 12)" is 8 sectors. A form that does not start with a plain count
// ("0x...", "12/3456") is not one.
func (r smartReport) sectors(id int) *int64 {
	for _, attr := range r.Attributes.Table {
		if attr.ID != id {
			continue
		}
		if !smartSectorNames[id].MatchString(attr.Name) {
			return nil
		}
		text, _, _ := strings.Cut(attr.Raw.String, " ")
		count, err := strconv.ParseInt(text, 10, 64)
		if err != nil || count < 0 || count > smartMaxCount {
			return nil
		}
		return &count
	}
	return nil
}

// ataEndurance reads the Percentage Used Endurance Indicator from the Solid
// State Device Statistics page (7, offset 8). smartctl also fills its global
// endurance_used from vendor wear attributes, but only by guessing how the
// vendor scales them, and a wrong guess reports a new SSD as worn out.
func (r smartReport) ataEndurance() *int64 {
	for _, page := range r.Statistics.Pages {
		if page.Number != 7 {
			continue
		}
		for _, entry := range page.Table {
			if entry.Offset == 8 {
				return entry.Value
			}
		}
	}
	return nil
}

// smartID tells a replaced drive from the one it replaced without sending its
// serial number. It is empty when the drive reports none.
func smartID(model, serial string) string {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(model) + "\x00" + serial))
	return hex.EncodeToString(sum[:8])
}
