package sysinfo

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"odac/internal/jscanon"
)

// smartFixture reads a report smartctl 7.5 printed for an emulated disk.
func smartFixture(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "smart", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// ataReport builds an ATA report around the given top-level members.
func ataReport(members string) string {
	return `{"device":{"protocol":"ATA"},"model_name":"M","serial_number":"S",` + members + `}`
}

// wire renders one disk as it is sent, without the id.
func wire(t *testing.T, d smartDisk) string {
	t.Helper()
	d.id = ""
	return wireJSON(t, d.fields())
}

func wireJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := jscanon.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestParseSmart(t *testing.T) {
	const wornSSD = `"ata_device_statistics":{"pages":[{"number":7,"table":[{"offset":8,"name":"Percentage Used Endurance Indicator","value":97}]}]}`

	tests := []struct {
		name   string
		raw    string
		status int
		want   string // "" when the disk must be left out
	}{
		// A clean ATA disk that refuses one optional command exits with 4.
		{"healthy ATA", smartFixture(t, "ata"), 4,
			`{"name":"sda","kind":"ata","passed":true,"reallocated":0}`},
		// 8 (failing now) + 16 + 64 (errors logged).
		{"failing ATA", ataReport(`"smart_status":{"passed":false},"ata_smart_attributes":{"table":[
			{"id":5,"name":"Reallocated_Sector_Ct","raw":{"value":51539607560,"string":"8 (0 12)"}},
			{"id":197,"name":"Current_Pending_Sector","raw":{"value":24,"string":"24"}},
			{"id":198,"name":"Offline_Uncorrectable","raw":{"value":3,"string":"3"}}]}`), 88,
			`{"name":"sda","kind":"ata","passed":false,"reallocated":8,"pending":24,"uncorrectable":3}`},
		{"worn ATA SSD", ataReport(`"smart_status":{"passed":true},` + wornSSD), 0,
			`{"name":"sda","kind":"ata","passed":true,"used":97}`},
		{"vendor wear guess is ignored", ataReport(`"smart_status":{"passed":true},"endurance_used":{"current_percent":99}`), 0,
			`{"name":"sda","kind":"ata","passed":true}`},
		{"reused attribute ids", ataReport(`"smart_status":{"passed":true},"ata_smart_attributes":{"table":[
			{"id":5,"name":"Retried_Blk_Ct","raw":{"string":"7"}},
			{"id":197,"name":"Not_In_Use","raw":{"string":"7"}},
			{"id":198,"name":"Host_Reads_GiB","raw":{"string":"70000"}}]}`), 0,
			`{"name":"sda","kind":"ata","passed":true}`},
		{"unusable raw values", ataReport(`"smart_status":{"passed":true},"ata_smart_attributes":{"table":[
			{"id":5,"name":"Reallocated_Sector_Ct","raw":{"string":"0x0000000000ff"}},
			{"id":197,"name":"Current_Pending_Sector","raw":{"string":"281474976710655"}},
			{"id":198,"name":"Offline_Uncorrectable","raw":{"string":""}}]}`), 0,
			`{"name":"sda","kind":"ata","passed":true}`},

		{"healthy NVMe", smartFixture(t, "nvme"), 0,
			`{"name":"sda","kind":"nvme","critical":0,"used":0}`},
		{"failing NVMe", `{"device":{"protocol":"NVMe"},"model_name":"M","serial_number":"S","smart_status":{"passed":false},
			"nvme_smart_health_information_log":{"critical_warning":4},"endurance_used":{"current_percent":104}}`, 8,
			`{"name":"sda","kind":"nvme","critical":4,"used":104}`},

		{"healthy SAS", `{"device":{"protocol":"SCSI"},"model_name":"M","serial_number":"S","smart_status":{"passed":true},
			"scsi_grown_defect_list":0,"endurance_used":{"current_percent":2}}`, 0,
			`{"name":"sda","kind":"scsi","passed":true,"reallocated":0,"used":2}`},
		{"failing SAS", `{"device":{"protocol":"SCSI"},"model_name":"M","serial_number":"S",
			"smart_status":{"passed":false,"scsi":{"asc":93,"ascq":16}},"scsi_grown_defect_list":311}`, 8,
			`{"name":"sda","kind":"scsi","passed":false,"reallocated":311}`},

		{"hot SAS", `{"device":{"protocol":"SCSI"},"model_name":"M","serial_number":"S",
			"smart_status":{"passed":false,"scsi":{"asc":11,"ascq":1}},"scsi_grown_defect_list":0}`, 8,
			`{"name":"sda","kind":"scsi","reallocated":0}`},
		{"SAS self-test warning", `{"device":{"protocol":"SCSI"},"model_name":"M","serial_number":"S",
			"smart_status":{"passed":false,"scsi":{"asc":11,"ascq":3}}}`, 8,
			`{"name":"sda","kind":"scsi","passed":false}`},

		{"asleep", `{}`, smartAsleepExit, `{"name":"sda","asleep":true}`},

		{"volume without SMART", smartFixture(t, "scsi-no-smart"), 0, ""},
		{"unsupported USB bridge", smartFixture(t, "usb-unsupported"), 1, ""},
		{"device not opened", ataReport(`"smart_status":{"passed":true}`), 2, ""},
		{"no protocol", `{"smart_status":{"passed":true}}`, 0, ""},
		{"truncated JSON", smartFixture(t, "ata")[:900], 0, ""},
		{"no output", "", 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			disk, ok := parseSmart("sda", []byte(tt.raw), tt.status)
			if ok != (tt.want != "") {
				t.Fatalf("ok = %v, disk %+v", ok, disk)
			}
			if !ok {
				return
			}
			if got := wire(t, disk); got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestSmartIDHidesTheSerial(t *testing.T) {
	disk, ok := parseSmart("sda", []byte(smartFixture(t, "ata")), 4)
	if !ok || len(disk.id) != 16 {
		t.Fatalf("ok = %v, id %q", ok, disk.id)
	}
	if strings.Contains(wireJSON(t, disk.fields()), "TESTATA1") {
		t.Error("the serial number is sent")
	}
	if smartID("M", "A") == smartID("M", "B") {
		t.Error("two drives share an id")
	}
	if smartID("M", " A ") != smartID("M", "A") {
		t.Error("padding changes the id")
	}
	if id := smartID("M", " "); id != "" {
		t.Errorf("a drive without a serial has id %q", id)
	}
}

func TestSmartDisks(t *testing.T) {
	root := t.TempDir()
	block := filepath.Join(root, "block")
	if err := os.Mkdir(block, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"sdb":       "../devices/pci0000:00/0000:00:17.0/ata2/host1/target1:0:0/1:0:0:0/block/sdb",
		"sda":       "../devices/pci0000:00/0000:00:17.0/ata1/host0/target0:0:0/0:0:0:0/block/sda",
		"nvme0c0n1": "../devices/pci0000:00/0000:00:03.0/nvme/nvme0/nvme0c0n1",
		"nvme0n1":   "../devices/virtual/nvme-subsystem/nvme-subsys0/nvme0n1",
		"sdz":       "../devices/virtual/block/sdz",
		"dm-0":      "../devices/virtual/block/dm-0",
		"md0":       "../devices/virtual/block/md0",
		"loop0":     "../devices/virtual/block/loop0",
		"mmcblk0":   "../devices/platform/mmc/mmcblk0",
		"vda":       "../devices/pci0000:00/0000:00:04.0/virtio1/block/vda",
	} {
		if err := os.Symlink(target, filepath.Join(block, name)); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := smartDisks(root), []string{"nvme0n1", "sda", "sdb"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := smartDisks(filepath.Join(root, "missing")); got != nil {
		t.Errorf("without sysfs: %v", got)
	}
}

// stubSmart replaces the host with the given kind and disks. run answers for
// smartctl.
func stubSmart(t *testing.T, virtual, known bool, disks []string, run func(context.Context, string) ([]byte, int, error)) {
	t.Helper()
	probe, discover, runner := virtualProbe, smartDiscover, smartRun
	t.Cleanup(func() { virtualProbe, smartDiscover, smartRun = probe, discover, runner })
	virtualProbe = func() (bool, bool) { return virtual, known }
	smartDiscover = func() []string { return disks }
	smartRun = run
}

func TestDiskHealthOnlyOnPhysicalHosts(t *testing.T) {
	for _, host := range []struct{ virtual, known bool }{{true, true}, {false, false}} {
		stubSmart(t, host.virtual, host.known, []string{"sda"}, func(context.Context, string) ([]byte, int, error) {
			t.Errorf("%+v: smartctl ran", host)
			return nil, 0, nil
		})
		if got := New(nil, nil).DiskHealth(); got != nil {
			t.Errorf("%+v: got %v", host, got)
		}
	}
}

func TestDiskHealthSkipsWhatCannotBeRead(t *testing.T) {
	ata := smartFixture(t, "ata")
	stubSmart(t, false, true, []string{"nvme0n1", "nvme0n2", "sda", "sdb", "sdc", "../sdd"},
		func(ctx context.Context, name string) ([]byte, int, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Errorf("%s is read without a deadline", name)
			}
			switch name {
			case "nvme0n1", "nvme0n2": // two namespaces of one drive
				return []byte(smartFixture(t, "nvme")), 0, nil
			case "sda":
				return nil, 0, context.DeadlineExceeded
			case "sdb":
				return []byte(ata), 4, nil
			case "sdc":
				return nil, smartAsleepExit, nil
			}
			t.Errorf("smartctl ran on %q", name)
			return nil, 0, nil
		})

	var names []string
	for _, disk := range New(nil, nil).DiskHealth() {
		var d struct{ Name string }
		if err := json.Unmarshal([]byte(wireJSON(t, disk)), &d); err != nil {
			t.Fatal(err)
		}
		names = append(names, d.Name)
	}
	if want := []string{"nvme0n1", "sdb", "sdc"}; !reflect.DeepEqual(names, want) {
		t.Errorf("got %v, want %v", names, want)
	}
}

func TestDiskHealthRunsOneRoundAtATime(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	stubSmart(t, false, true, []string{"sda"}, func(context.Context, string) ([]byte, int, error) {
		close(started)
		<-release
		return nil, smartAsleepExit, nil
	})
	info := New(nil, nil)
	first := make(chan []any)
	go func() { first <- info.DiskHealth() }()
	<-started
	if got := info.DiskHealth(); got != nil {
		t.Errorf("a second round ran: %v", got)
	}
	close(release)
	if got := <-first; len(got) != 1 {
		t.Errorf("first round: %v", got)
	}
}

// fakeSmartctl puts a shell script in smartctl's place.
func fakeSmartctl(t *testing.T, script string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "smartctl")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	previous := lookPath
	t.Cleanup(func() { lookPath = previous })
	lookPath = func(string) (string, error) { return path, nil }
}

func TestRunSmartctl(t *testing.T) {
	fakeSmartctl(t, `echo "$@"; exit 88`)
	out, status, err := runSmartctl(context.Background(), "sda")
	if err != nil || status != 88 {
		t.Fatalf("status %d, err %v", status, err)
	}
	const want = "--json=c --nocheck=standby,3 --info --health --attributes --log=ssd /dev/sda\n"
	if string(out) != want {
		t.Errorf("arguments: %s", out)
	}
}

func TestRunSmartctlStopsAtTheDeadline(t *testing.T) {
	fakeSmartctl(t, `exec sleep 30`)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	begin := time.Now()
	if _, _, err := runSmartctl(ctx, "sda"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
	if took := time.Since(begin); took > 10*time.Second {
		t.Errorf("took %s", took)
	}
}

func TestRunSmartctlStopsAtTooMuchOutput(t *testing.T) {
	fakeSmartctl(t, `exec yes`)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if out, _, err := runSmartctl(ctx, "sda"); !errors.Is(err, errSmartOutput) || out != nil {
		t.Errorf("%d bytes, err = %v", len(out), err)
	}
}

func TestRunSmartctlMissing(t *testing.T) {
	previous := lookPath
	t.Cleanup(func() { lookPath = previous })
	lookPath = func(string) (string, error) { return "", os.ErrNotExist }
	if _, _, err := runSmartctl(context.Background(), "sda"); err == nil {
		t.Error("a missing smartctl is not an error")
	}
	if _, ok := readSmart(context.Background(), "sda"); ok {
		t.Error("a missing smartctl reported a disk")
	}
}
