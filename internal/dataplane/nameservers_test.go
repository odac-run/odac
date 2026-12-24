package dataplane

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"odac/internal/api"
	dnsconfig "odac/internal/dns/config"
)

func pub(addr, ptr string) IPEntry { return IPEntry{Address: addr, PTR: ptr, Public: true} }

func setIPs(d *DNS, v4, v6 []IPEntry) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ipv4, d.ipv6, d.primary = v4, v6, "127.0.0.1"
	if len(v4) > 0 {
		d.primary = v4[0].Address
	}
}

func TestDefaultNameserverAddress(t *testing.T) {
	private := IPEntry{Address: "10.0.0.2", PTR: "ns1.example.com"}
	for name, tc := range map[string]struct {
		v4, v6 []IPEntry
		want   string
	}{
		"first public":               {v4: []IPEntry{private, pub("203.0.113.1", ""), pub("203.0.113.2", "")}, want: "203.0.113.1"},
		"PTR in the zone":            {v4: []IPEntry{pub("203.0.113.1", "vps.host.net"), pub("203.0.113.2", "Mail.Example.com")}, want: "203.0.113.2"},
		"PTR of the host itself":     {v4: []IPEntry{pub("203.0.113.1", "mail.example.com"), pub("203.0.113.2", "ns1.example.com")}, want: "203.0.113.2"},
		"PTR of a lookalike":         {v4: []IPEntry{pub("203.0.113.1", ""), pub("203.0.113.2", "notexample.com")}, want: "203.0.113.1"},
		"IPv4 beats a matching IPv6": {v4: []IPEntry{pub("203.0.113.1", "")}, v6: []IPEntry{pub("2001:db8::1", "ns1.example.com")}, want: "203.0.113.1"},
		"IPv6 without public IPv4":   {v4: []IPEntry{private}, v6: []IPEntry{pub("2001:db8::1", ""), pub("2001:db8::2", "example.com")}, want: "2001:db8::2"},
		"nothing public":             {v4: []IPEntry{private}},
	} {
		if got := defaultNameserverAddress("ns1.example.com", "example.com", ipConfig(tc.v4, tc.v6, "")); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

func storedNS(t *testing.T, d *DNS, domain string) dnsconfig.Nameservers {
	t.Helper()
	raw, _ := json.Marshal(zoneOf(t, d, domain)["ns"])
	var ns dnsconfig.Nameservers
	if err := json.Unmarshal(raw, &ns); err != nil {
		t.Fatal(err)
	}
	return ns
}

func autos(ns dnsconfig.Nameservers) string {
	var out []string
	for _, h := range ns.Hosts {
		out = append(out, h.Auto)
	}
	return strings.Join(out, ",")
}

// An existing zone keeps the address it has been served with, whatever PTR
// records say now, and keeps it across later detections.
func TestSettleKeepsWorkingAddress(t *testing.T) {
	d := newZoneDNS(t, newControlServer(t))
	d.cfg.Set("dns", map[string]any{"example.com": map[string]any{
		"soa": map[string]any{"serial": float64(1)}, "records": []any{},
	}})
	first, second := pub("203.0.113.1", ""), pub("203.0.113.2", "mail.example.com")

	setIPs(d, []IPEntry{first, second}, nil)
	d.settleNameservers()
	if got := autos(storedNS(t, d, "example.com")); got != "203.0.113.1,203.0.113.1" {
		t.Fatalf("existing zone = %s, want the address served so far", got)
	}
	if soa := zoneOf(t, d, "example.com")["soa"].(map[string]any); soa["serial"] != float64(1) {
		t.Errorf("storing the served address changed the serial: %v", soa["serial"])
	}

	first.PTR, second.PTR = "", "ns1.example.com"
	setIPs(d, []IPEntry{first, second}, nil)
	d.settleNameservers()
	if got := autos(storedNS(t, d, "example.com")); got != "203.0.113.1,203.0.113.1" {
		t.Errorf("a new PTR moved the address: %s", got)
	}

	// IPv4 detection failed once: nothing moves to IPv6.
	setIPs(d, nil, []IPEntry{pub("2001:db8::1", "")})
	d.settleNameservers()
	if got := autos(storedNS(t, d, "example.com")); got != "203.0.113.1,203.0.113.1" {
		t.Errorf("a failed detection moved the address: %s", got)
	}

	// The address left the server.
	setIPs(d, []IPEntry{second}, nil)
	d.settleNameservers()
	if got := autos(storedNS(t, d, "example.com")); got != "203.0.113.2,203.0.113.2" {
		t.Errorf("a gone address was kept: %s", got)
	}
}

func TestNewZoneUsesPTR(t *testing.T) {
	d := newZoneDNS(t, newControlServer(t))
	d.Record(map[string]any{"name": "early.com", "type": "A"})
	setIPs(d, []IPEntry{pub("203.0.113.1", ""), pub("203.0.113.2", "mail.example.com"), pub("203.0.113.3", "ns2.example.com")}, nil)
	d.Record(map[string]any{"name": "example.com", "type": "A"})
	if got := autos(storedNS(t, d, "example.com")); got != "203.0.113.2,203.0.113.3" {
		t.Errorf("new zone = %s", got)
	}
	d.settleNameservers()
	if got := autos(storedNS(t, d, "early.com")); got != "203.0.113.1,203.0.113.1" {
		t.Errorf("zone created before detection = %s", got)
	}
}

func host(label string, ip ...string) map[string]any {
	m := map[string]any{"label": label}
	if len(ip) > 0 {
		m["ip"] = ip[0]
	}
	return m
}

func codeOf(r api.Result) string {
	m, _ := r.Data.(map[string]any)
	return str(m["code"])
}

func TestSetNameservers(t *testing.T) {
	d := newZoneDNS(t, newControlServer(t))
	setIPs(d, []IPEntry{pub("203.0.113.1", ""), pub("203.0.113.2", ""), {Address: "10.0.0.2"}}, []IPEntry{pub("2001:db8::1", "")})
	d.Record(
		map[string]any{"name": "example.com", "type": "A"},
		map[string]any{"name": "www.example.com", "type": "CNAME", "value": "example.com"},
	)
	before, _ := json.Marshal(zoneOf(t, d, "example.com"))

	for name, tc := range map[string]struct {
		domain, hosts any
		code          string
	}{
		"no zone":      {"example.org", []any{host("ns1"), host("ns2")}, "no_zone"},
		"one host":     {"example.com", []any{host("ns1")}, "invalid"},
		"not a list":   {"example.com", "ns1", "invalid"},
		"ip type":      {"example.com", []any{map[string]any{"label": "ns1", "ip": float64(4)}, host("ns2")}, "invalid"},
		"dotted":       {"example.com", []any{host("a.b"), host("ns2")}, "label"},
		"empty":        {"example.com", []any{host(""), host("ns2")}, "label"},
		"wildcard":     {"example.com", []any{host("*"), host("ns2")}, "label"},
		"same twice":   {"example.com", []any{host("ns1"), host("NS1")}, "duplicate"},
		"taken":        {"example.com", []any{host("www"), host("ns2")}, "taken"},
		"private ip":   {"example.com", []any{host("ns1", "10.0.0.2"), host("ns2")}, "address"},
		"stranger's":   {"example.com", []any{host("ns1"), host("ns2", "8.8.8.8")}, "address"},
		"not even one": {"example.com", []any{host("ns1", "x"), host("ns2")}, "address"},
	} {
		if r := d.SetNameservers(tc.domain, tc.hosts); r.Status || codeOf(r) != tc.code {
			t.Errorf("%s: status=%v code=%q, want %q", name, r.Status, codeOf(r), tc.code)
		}
	}
	if after, _ := json.Marshal(zoneOf(t, d, "example.com")); string(after) != string(before) {
		t.Fatalf("a refusal changed the zone:\n%s\n%s", before, after)
	}

	// Saving what is there changes nothing, not even the serial.
	if r := d.SetNameservers("example.com", []any{host("ns1", ""), host("ns2")}); !r.Status {
		t.Fatalf("no-op refused: %v", r.Message)
	}
	if after, _ := json.Marshal(zoneOf(t, d, "example.com")); string(after) != string(before) {
		t.Errorf("a no-op changed the zone:\n%s\n%s", before, after)
	}

	if r := d.SetNameservers("Example.com", []any{host("dns1"), host("ns2", "203.0.113.2")}); !r.Status {
		t.Fatalf("refused: %v", r.Message)
	}
	want := dnsconfig.Nameservers{
		Hosts: []dnsconfig.Nameserver{
			{Label: "dns1", Auto: "203.0.113.1"},
			{Label: "ns2", IP: "203.0.113.2", Auto: "203.0.113.1"},
		},
		Retired: []dnsconfig.Nameserver{{Label: "ns1", Auto: "203.0.113.1"}},
	}
	if got := storedNS(t, d, "example.com"); !reflect.DeepEqual(got, want) {
		t.Errorf("stored = %+v\nwant %+v", got, want)
	}
	soa := zoneOf(t, d, "example.com")["soa"].(map[string]any)
	if soa["primary"] != "dns1.example.com" || soa["serial"] != float64(2026070803) {
		t.Errorf("soa = %v", soa)
	}

	// Back to ns1: it is no longer retired, dns1 is.
	d.SetNameservers("example.com", []any{host("ns1"), host("ns2", "")})
	got := storedNS(t, d, "example.com")
	if len(got.Retired) != 1 || got.Retired[0].Label != "dns1" || got.Hosts[1].IP != "" {
		t.Errorf("after going back = %+v", got)
	}

	d.Record(map[string]any{"name": "example.com", "type": "NS", "value": "ns.provider.net"})
	if r := d.SetNameservers("example.com", []any{host("a"), host("b")}); codeOf(r) != "ns_records" {
		t.Errorf("own NS records: %+v", r)
	}
}

func TestRetiredNameserversAreBounded(t *testing.T) {
	d := newZoneDNS(t, newControlServer(t))
	setIPs(d, []IPEntry{pub("203.0.113.1", "")}, nil)
	d.Record(map[string]any{"name": "example.com", "type": "A"})
	for _, l := range strings.Split("abcdefghijklm", "") {
		if r := d.SetNameservers("example.com", []any{host(l), host("ns2")}); !r.Status {
			t.Fatal(r.Message)
		}
	}
	got := storedNS(t, d, "example.com").Retired
	if len(got) != maxRetiredNameservers || got[len(got)-1].Label != "l" {
		t.Errorf("retired = %+v", got)
	}
}

// A record the operator wrote for a host decides its address, survives a
// change to the other host, and follows a choice made for its own.
func TestNameserverHostRecord(t *testing.T) {
	d := newZoneDNS(t, newControlServer(t))
	setIPs(d, []IPEntry{pub("203.0.113.1", ""), pub("203.0.113.2", "")}, []IPEntry{pub("2001:db8::1", "")})
	d.cfg.Set("dns", map[string]any{"example.com": map[string]any{
		"soa": map[string]any{"serial": float64(1), "primary": "ns1.example.com"},
		"records": []any{
			map[string]any{"id": "1", "name": "ns1.example.com", "type": "A", "value": "198.51.100.9", "ttl": float64(60)},
			map[string]any{"id": "2", "name": "ns1.example.com", "type": "AAAA"},
		},
	}})

	d.SetNameservers("example.com", []any{host("ns1"), host("ns2", "203.0.113.2")})
	if got := recordsOf(t, d, "example.com"); len(got) != 2 {
		t.Fatalf("changing ns2 touched the ns1 records: %v", got)
	}
	d.SetNameservers("example.com", []any{host("ns1", "2001:db8::1"), host("ns2")})
	got := recordsOf(t, d, "example.com")
	if len(got) != 1 || got[0]["type"] != "AAAA" || got[0]["value"] != "2001:db8::1" || got[0]["ttl"] != float64(60) {
		t.Fatalf("records after a choice = %v", got)
	}
	d.SetNameservers("example.com", []any{host("ns1", ""), host("ns2")})
	if got := recordsOf(t, d, "example.com"); len(got) != 0 {
		t.Fatalf("automatic left the record: %v", got)
	}

	// Renaming carries the recorded address over; the old name keeps its record.
	d.Record(map[string]any{"name": "ns1.example.com", "type": "A", "value": "198.51.100.9"})
	d.SetNameservers("example.com", []any{host("dns1"), host("ns2")})
	if ns := storedNS(t, d, "example.com"); ns.Hosts[0].IP != "198.51.100.9" || len(recordsOf(t, d, "example.com")) != 1 {
		t.Errorf("rename = %+v %v", ns, recordsOf(t, d, "example.com"))
	}
}

func TestListReportsNameservers(t *testing.T) {
	d := newZoneDNS(t, newControlServer(t))
	setIPs(d, []IPEntry{pub("203.0.113.1", "a.host.net"), {Address: "10.0.0.2"}}, []IPEntry{pub("2001:db8::1", "")})
	d.cfg.Set("dns", map[string]any{
		"example.com": map[string]any{"soa": map[string]any{}, "records": []any{
			map[string]any{"id": "1", "name": "ns2.example.com", "type": "A", "value": "198.51.100.9"},
		}},
		"example.org": map[string]any{"soa": map[string]any{}, "records": []any{
			map[string]any{"id": "2", "name": "example.org", "type": "NS", "value": "NS.Provider.net."},
		}},
	})
	raw, _ := json.Marshal(d.List(nil).Data)
	var zones map[string]struct {
		NS json.RawMessage `json:"ns"`
	}
	if err := json.Unmarshal(raw, &zones); err != nil {
		t.Fatal(err)
	}
	addresses := `{"addresses":[{"address":"203.0.113.1","ptr":"a.host.net"},{"address":"2001:db8::1","ptr":""}],`
	for zone, want := range map[string]string{
		"example.com": addresses + `"editable":true,"hosts":[{"ip":"203.0.113.1","label":"ns1","name":"ns1.example.com","source":"auto"},{"ip":"198.51.100.9","label":"ns2","name":"ns2.example.com","source":"record"}]}`,
		"example.org": addresses + `"editable":false,"hosts":[{"ip":"","label":"","name":"ns.provider.net","source":"record"}]}`,
	} {
		if got := string(zones[zone].NS); got != want {
			t.Errorf("%s:\n%s\nwant\n%s", zone, got, want)
		}
	}
	if zoneOf(t, d, "example.com")["ns"] != nil {
		t.Error("List wrote into the config")
	}
}
