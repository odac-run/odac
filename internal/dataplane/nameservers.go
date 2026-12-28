package dataplane

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"odac/internal/api"
	dnsconfig "odac/internal/dns/config"
	"odac/internal/netutil"
)

// Per-zone nameserver settings: which in-zone hosts a zone is delegated to and
// which server address each one carries. They live in config.dns[zone].ns
// (dnsconfig.Nameservers) and odac-dns answers from them.

// maxRetiredNameservers bounds the old names a zone keeps answering for.
const maxRetiredNameservers = 8

// Refusal codes of SetNameservers, sent as data.code so the caller can tell
// them apart without reading the message.
const (
	nsCodeInvalid   = "invalid"
	nsCodeNoZone    = "no_zone"
	nsCodeLabel     = "label"
	nsCodeDuplicate = "duplicate"
	nsCodeTaken     = "taken"
	nsCodeAddress   = "address"
	nsCodeRecords   = "ns_records"
)

// ipConfig adapts the detected addresses to the shape odac-dns receives.
func ipConfig(v4, v6 []IPEntry, primary string) dnsconfig.IPConfig {
	convert := func(set []IPEntry) []dnsconfig.IPEntry {
		out := make([]dnsconfig.IPEntry, len(set))
		for i, e := range set {
			out[i] = dnsconfig.IPEntry(e)
		}
		return out
	}
	return dnsconfig.IPConfig{IPv4: convert(v4), IPv6: convert(v6), Primary: primary}
}

func publicEntries(set []dnsconfig.IPEntry) []dnsconfig.IPEntry {
	var out []dnsconfig.IPEntry
	for _, e := range set {
		if e.Public {
			out = append(out, e)
		}
	}
	return out
}

func isPublicOwn(addr string, ips dnsconfig.IPConfig) bool {
	addr = canonicalIP(addr)
	set := ips.IPv4
	if strings.Contains(addr, ":") {
		set = ips.IPv6
	}
	for _, e := range set {
		if e.Public && canonicalIP(e.Address) == addr {
			return true
		}
	}
	return false
}

// defaultNameserverAddress is the address a nameserver host gets when nobody
// chose one: the public address whose PTR is the host, then one whose PTR is
// in the zone, then the first public one. IPv6 is considered only on a server
// without a public IPv4, because many registrars refuse IPv6 nameservers.
func defaultNameserverAddress(host, zone string, ips dnsconfig.IPConfig) string {
	set := publicEntries(ips.IPv4)
	if len(set) == 0 {
		set = publicEntries(ips.IPv6)
	}
	if len(set) == 0 {
		return ""
	}
	for _, e := range set {
		if strings.EqualFold(e.PTR, host) {
			return e.Address
		}
	}
	zone = strings.ToLower(zone)
	for _, e := range set {
		if ptr := strings.ToLower(e.PTR); ptr == zone || strings.HasSuffix(ptr, "."+zone) {
			return e.Address
		}
	}
	return set[0].Address
}

// zoneNameservers reads a zone's setting. stored is false for a zone from
// before the setting existed (or a hand-edited one that lost its hosts): its
// hosts then carry the address odac-dns has been serving for them, because the
// registrar may already hold exactly that.
func zoneNameservers(domain string, zone map[string]any, ips dnsconfig.IPConfig) (ns dnsconfig.Nameservers, stored bool) {
	if raw, err := json.Marshal(zone["ns"]); err == nil {
		if json.Unmarshal(raw, &ns) == nil && len(ns.Hosts) > 0 {
			return ns, true
		}
	}
	ns = dnsconfig.Nameservers{}
	for _, label := range dnsconfig.DefaultNameserverLabels {
		host := label + "." + domain
		auto := ips.AddressFor(host, "ipv4")
		if !isPublicOwn(auto, ips) {
			auto = defaultNameserverAddress(host, domain, ips)
		}
		ns.Hosts = append(ns.Hosts, dnsconfig.Nameserver{Label: label, Auto: auto})
	}
	return ns, false
}

// nameserversValue converts the setting to the decoded-JSON shape the config
// store holds.
func nameserversValue(ns dnsconfig.Nameservers) map[string]any {
	raw, _ := json.Marshal(ns)
	var out map[string]any
	json.Unmarshal(raw, &out)
	return out
}

// newNameservers is the setting of a zone that is being created. Before the
// first address detection the hosts stay without one; settleNameservers fills
// them in.
func (d *DNS) newNameservers(domain string) map[string]any {
	ips := ipConfig(d.IPInfo())
	var ns dnsconfig.Nameservers
	for _, label := range dnsconfig.DefaultNameserverLabels {
		ns.Hosts = append(ns.Hosts, dnsconfig.Nameserver{
			Label: label, Auto: defaultNameserverAddress(label+"."+domain, domain, ips),
		})
	}
	return nameserversValue(ns)
}

// settleAuto gives a host its automatic address and otherwise leaves the one it
// has alone: a PTR record that appears later must not move a nameserver the
// registrar already points at. Only an address that left the server is
// replaced, and only by one of the same family: when the lookup of the external
// IPv4 fails once, the server looks like an IPv6-only one.
func settleAuto(host *dnsconfig.Nameserver, domain string, ips dnsconfig.IPConfig) {
	if host.Auto != "" && isPublicOwn(host.Auto, ips) {
		return
	}
	next := defaultNameserverAddress(host.Label+"."+domain, domain, ips)
	if next == "" {
		return
	}
	if host.Auto == "" || strings.Contains(next, ":") == strings.Contains(host.Auto, ":") {
		host.Auto = next
	}
}

// settleNameservers runs after every address detection and stores the automatic
// addresses of all zones.
func (d *DNS) settleNameservers() {
	ips := ipConfig(d.IPInfo())
	d.cfg.Mutate(func() {
		zones, _ := d.cfg.Get("dns").(map[string]any)
		changed := false
		for domain, z := range zones {
			zone, _ := z.(map[string]any)
			if zone == nil {
				continue
			}
			ns, stored := zoneNameservers(domain, zone, ips)
			for i := range ns.Hosts {
				settleAuto(&ns.Hosts[i], domain, ips)
			}
			for i := range ns.Retired {
				settleAuto(&ns.Retired[i], domain, ips)
			}
			value := nameserversValue(ns)
			if stored && reflect.DeepEqual(value, zone["ns"]) {
				continue
			}
			zone["ns"] = value
			if stored {
				d.updateSOASerial(zones, domain)
			}
			changed = true
		}
		if changed {
			d.cfg.Touch("dns")
		}
	})
}

// recordsNamed returns the zone's records of the given types on name.
func recordsNamed(zone map[string]any, name string, types ...string) []map[string]any {
	var out []map[string]any
	records, _ := zone["records"].([]any)
	for _, r := range records {
		rm, _ := r.(map[string]any)
		if rm == nil || !strings.EqualFold(str(rm["name"]), name) {
			continue
		}
		for _, t := range types {
			if rm["type"] == t {
				out = append(out, rm)
				break
			}
		}
	}
	return out
}

// nameserverReport describes a zone's nameservers for dns.list: the hosts with
// the address each is served with and where it comes from (auto, manual or
// record), and the addresses the operator can choose from. editable is false
// when NS records at the apex replace the setting. zone is a copy whose dynamic
// record values are already resolved.
func nameserverReport(domain string, zone map[string]any, ips dnsconfig.IPConfig) map[string]any {
	addresses := []any{}
	for _, e := range append(publicEntries(ips.IPv4), publicEntries(ips.IPv6)...) {
		addresses = append(addresses, map[string]any{"address": e.Address, "ptr": e.PTR})
	}

	hosts := []any{}
	own := recordsNamed(zone, domain, "NS")
	for _, r := range own {
		name := strings.ToLower(strings.TrimSuffix(str(r["value"]), "."))
		ip := ""
		if at := recordsNamed(zone, name, "A", "AAAA"); len(at) > 0 {
			ip = str(at[0]["value"])
		}
		hosts = append(hosts, map[string]any{"ip": ip, "label": "", "name": name, "source": "record"})
	}
	if len(own) == 0 {
		ns, _ := zoneNameservers(domain, zone, ips)
		for _, host := range ns.Hosts {
			name, ip, source := host.Label+"."+domain, host.Address(), "auto"
			if host.IP != "" {
				source = "manual"
			}
			if at := recordsNamed(zone, name, "A", "AAAA"); len(at) > 0 {
				if value := str(at[0]["value"]); value != host.IP {
					ip, source = value, "record"
				}
			}
			hosts = append(hosts, map[string]any{"ip": ip, "label": host.Label, "name": name, "source": source})
		}
	}
	return map[string]any{"addresses": addresses, "editable": len(own) == 0, "hosts": hosts}
}

// SetNameservers changes a zone's nameserver names and addresses. hostsArg is
// the full set in order, [{label, ip}]: an empty ip means automatic, a missing
// one leaves the address (and a record that decides it) as it is.
func (d *DNS) SetNameservers(domainArg, hostsArg any) api.Result {
	refuse := func(code, message string) api.Result {
		return api.Res(false, message, map[string]any{"code": code})
	}
	domain, _ := domainArg.(string)
	domain = strings.ToLower(strings.TrimSpace(domain))
	raw, _ := hostsArg.([]any)
	if domain == "" || len(raw) != len(dnsconfig.DefaultNameserverLabels) {
		return refuse(nsCodeInvalid, __("Invalid nameserver settings."))
	}
	if !isSafeKey(domain) {
		return refuse(nsCodeNoZone, __("No DNS zone found for domain %s.", domain))
	}

	wanted := make([]nameserverChange, len(raw))
	seen := map[string]bool{}
	for i, item := range raw {
		m, _ := item.(map[string]any)
		label, labelOK := m["label"].(string)
		ip, ipOK := m["ip"].(string)
		if !labelOK || (!ipOK && m["ip"] != nil) {
			return refuse(nsCodeInvalid, __("Invalid nameserver settings."))
		}
		label = strings.ToLower(strings.TrimSpace(label))
		if strings.Contains(label, ".") || !netutil.IsHostname(label+"."+domain) {
			return refuse(nsCodeLabel, __("%s is not a valid nameserver name.", label))
		}
		if seen[label] {
			return refuse(nsCodeDuplicate, __("The nameserver names must be different."))
		}
		seen[label] = true
		wanted[i] = nameserverChange{label: label, ip: strings.TrimSpace(ip), keepIP: !ipOK}
	}

	ips := ipConfig(d.IPInfo())
	var refused *api.Result
	changed := false
	d.cfg.Mutate(func() {
		zones, _ := d.cfg.Get("dns").(map[string]any)
		zone, _ := zones[domain].(map[string]any)
		if zone == nil {
			r := refuse(nsCodeNoZone, __("No DNS zone found for domain %s.", domain))
			refused = &r
			return
		}
		if len(recordsNamed(zone, domain, "NS")) > 0 {
			r := refuse(nsCodeRecords, __("The NS records of %s decide its nameservers. Delete them first.", domain))
			refused = &r
			return
		}
		next, r := d.applyNameservers(domain, zone, wanted, ips)
		if r != nil {
			res := refuse(r.code, r.message)
			refused = &res
			return
		}
		if changed = next; changed {
			d.updateSOASerial(zones, domain)
			d.cfg.Touch("dns")
		}
	})
	if refused != nil {
		return *refused
	}
	if changed {
		d.persistAndSync()
		d.log.Log(fmt.Sprintf("Nameservers of %s changed", domain))
	}
	return api.Res(true, __("Nameservers of %s saved.", domain))
}

type nsRefusal struct{ code, message string }

// nameserverChange is one host of a SetNameservers request.
type nameserverChange struct {
	label  string
	ip     string
	keepIP bool
}

// applyNameservers checks wanted against the zone and writes it, reporting
// whether anything changed. Nothing is written on a refusal. The caller holds
// cfg.Mutate.
func (d *DNS) applyNameservers(domain string, zone map[string]any, wanted []nameserverChange, ips dnsconfig.IPConfig) (bool, *nsRefusal) {
	current, _ := zoneNameservers(domain, zone, ips)
	byLabel := map[string]dnsconfig.Nameserver{}
	for _, host := range current.Hosts {
		byLabel[host.Label] = host
	}

	hosts := make([]dnsconfig.Nameserver, len(wanted))
	for i, want := range wanted {
		name := want.label + "." + domain
		old, same := byLabel[want.label]
		// A name that already means something else would lose that meaning, or
		// have its record rewritten when the address changes here.
		if !same && len(recordsNamed(zone, name, "A", "AAAA", "CNAME")) > 0 {
			return false, &nsRefusal{nsCodeTaken, __("%s already has a DNS record.", name)}
		}
		if !same && i < len(current.Hosts) {
			old = current.Hosts[i] // renamed: the address stays
		}
		host := dnsconfig.Nameserver{Label: want.label, IP: want.ip, Auto: old.Auto}
		if want.keepIP {
			host.IP = old.IP
			if at := recordsNamed(zone, old.Label+"."+domain, "A", "AAAA"); !same && len(at) > 0 && str(at[0]["value"]) != "" {
				host.IP = str(at[0]["value"])
			}
		} else if host.IP != "" && host.IP != old.IP && !isPublicOwn(host.IP, ips) {
			// An address in use may be missing from this start's detection.
			return false, &nsRefusal{nsCodeAddress, __("%s is not a public address of this server.", host.IP)}
		}
		settleAuto(&host, domain, ips)
		hosts[i] = host
	}

	next := dnsconfig.Nameservers{Hosts: hosts}
	inUse := map[string]bool{}
	for _, host := range hosts {
		inUse[host.Label] = true
	}
	for _, host := range append(append([]dnsconfig.Nameserver{}, current.Retired...), current.Hosts...) {
		if !inUse[host.Label] {
			inUse[host.Label] = true
			next.Retired = append(next.Retired, host)
		}
	}
	if extra := len(next.Retired) - maxRetiredNameservers; extra > 0 {
		next.Retired = next.Retired[extra:]
	}

	changed := false
	for i, want := range wanted {
		if !want.keepIP && setHostRecord(zone, want.label+"."+domain, hosts[i].IP) {
			changed = true
		}
	}
	if value := nameserversValue(next); !reflect.DeepEqual(value, zone["ns"]) {
		zone["ns"] = value
		changed = true
	}
	if soa, _ := zone["soa"].(map[string]any); soa != nil {
		if soa["primary"] == current.Hosts[0].Label+"."+domain && hosts[0].Label != current.Hosts[0].Label {
			soa["primary"] = hosts[0].Label + "." + domain
			changed = true
		}
	}
	return changed, nil
}

// setHostRecord brings an address record the operator wrote for a nameserver
// host in line with the choice made in the settings: records win over settings,
// so the choice would do nothing otherwise. Automatic (ip "") removes them.
func setHostRecord(zone map[string]any, name, ip string) bool {
	existing := recordsNamed(zone, name, "A", "AAAA")
	if len(existing) == 0 {
		return false
	}
	want := "A"
	if strings.Contains(ip, ":") {
		want = "AAAA"
	}
	if len(existing) == 1 && ip != "" && existing[0]["type"] == want && existing[0]["value"] == ip {
		return false
	}
	records, _ := zone["records"].([]any)
	kept := make([]any, 0, len(records))
	placed := ip == ""
	for _, r := range records {
		rm, _ := r.(map[string]any)
		if rm == nil || !strings.EqualFold(str(rm["name"]), name) || (rm["type"] != "A" && rm["type"] != "AAAA") {
			kept = append(kept, r)
			continue
		}
		if !placed {
			placed = true
			rm["type"], rm["value"] = want, ip
			kept = append(kept, rm)
		}
	}
	zone["records"] = kept
	return true
}
