package dataplane

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/miekg/dns"

	"odac/internal/api"
	dnsconfig "odac/internal/dns/config"
	"odac/internal/dnsquery"
	"odac/internal/netutil"
)

// Nameserver delegation status values returned by CheckNameservers.
const (
	nsStatusOK       = "ok"
	nsStatusMissing  = "missing"
	nsStatusWrongIP  = "wrong_ip"
	nsStatusNoAnswer = "no_answer"
	nsStatusUnknown  = "unknown"
)

const (
	defaultNSCheckTimeout  = 10 * time.Second
	defaultNSCheckCacheTTL = 15 * time.Second
	defaultBGCheckInitial  = 2 * time.Minute
	defaultBGCheckInterval = 6 * time.Hour
	defaultBGCheckGap      = 30 * time.Second
	maxParentNSQueries     = 3
	maxParentNSNames       = 4
)

type nsCheckCacheEntry struct {
	res       api.Result
	expiresAt time.Time
}

type nsCheckCall struct {
	done chan struct{}
	res  api.Result
}

type nsHostCheck struct {
	Name   string
	Label  string
	IP     string
	Source string
	Status string
	Found  string
}

type parentDelegation struct {
	known bool
	ns    []string            // lowercased hostnames without trailing dot
	glue  map[string][]string // lowercased hostname -> canonical IP strings
}

func (d *DNS) checkExchanger() dnsquery.Exchanger {
	if d.nsExchange != nil {
		return d.nsExchange
	}
	return dnsquery.Net{FallbackTCP: true}
}

func (d *DNS) checkResolvers() []string {
	if d.nsResolvers != nil {
		return d.nsResolvers()
	}
	return dnsquery.Resolvers()
}

func (d *DNS) checkTimeout() time.Duration {
	if d.nsTimeout > 0 {
		return d.nsTimeout
	}
	return defaultNSCheckTimeout
}

func (d *DNS) checkCacheTTL() time.Duration {
	if d.nsCacheTTL > 0 {
		return d.nsCacheTTL
	}
	return defaultNSCheckCacheTTL
}

func (d *DNS) bgInitialDelay() time.Duration {
	if d.bgInitial > 0 {
		return d.bgInitial
	}
	return defaultBGCheckInitial
}

func (d *DNS) bgCheckEvery() time.Duration {
	if d.bgInterval > 0 {
		return d.bgInterval
	}
	return defaultBGCheckInterval
}

func (d *DNS) bgCheckStagger() time.Duration {
	if d.bgGap > 0 {
		return d.bgGap
	}
	return defaultBGCheckGap
}

// invalidateNSCheckCache drops cached delegation results after a zone change. A
// check still running saw the zone before it, so nobody may join it any more and
// its result is not kept.
func (d *DNS) invalidateNSCheckCache() {
	d.nsMu.Lock()
	d.nsCacheGen++
	clear(d.nsCache)
	clear(d.nsInflight)
	d.nsMu.Unlock()
}

// keepNSCheckLocked caches a check's result, unless a zone changed since the
// check started at gen. d.nsMu must be held.
func (d *DNS) keepNSCheckLocked(domain string, res api.Result, gen uint64) {
	if gen != d.nsCacheGen {
		return
	}
	now := d.now()
	if d.nsCache == nil {
		d.nsCache = map[string]nsCheckCacheEntry{}
	}
	d.nsCache[domain] = nsCheckCacheEntry{res: res, expiresAt: now.Add(d.checkCacheTTL())}
	if d.bgLastCheck == nil {
		d.bgLastCheck = map[string]time.Time{}
	}
	d.bgLastCheck[domain] = now
}

// CheckNameservers checks a zone's delegation at its parent zone and whether
// public resolvers can reach it. Results are briefly cached and concurrent
// checks for the same domain coalesce into a single query.
func (d *DNS) CheckNameservers(domainArg any) api.Result {
	refuse := func(code, message string) api.Result {
		return api.Res(false, message, map[string]any{"code": code})
	}
	domain, _ := domainArg.(string)
	domain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	if domain == "" {
		return refuse(nsCodeInvalid, __("Invalid domain."))
	}
	if !isSafeKey(domain) || !d.zoneExists(domain) {
		return refuse(nsCodeNoZone, __("No DNS zone found for domain %s.", domain))
	}

	d.nsMu.Lock()
	if entry, ok := d.nsCache[domain]; ok && d.now().Before(entry.expiresAt) {
		d.nsMu.Unlock()
		return entry.res
	}
	if call, ok := d.nsInflight[domain]; ok {
		d.nsMu.Unlock()
		<-call.done
		return call.res
	}
	call := &nsCheckCall{done: make(chan struct{})}
	if d.nsInflight == nil {
		d.nsInflight = map[string]*nsCheckCall{}
	}
	d.nsInflight[domain] = call
	gen := d.nsCacheGen
	d.nsMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), d.checkTimeout())
	defer cancel()

	res, ran := d.runSerializedNSCheck(ctx, domain)

	d.nsMu.Lock()
	if d.nsInflight[domain] == call {
		delete(d.nsInflight, domain)
	}
	if ran && res.Status {
		d.keepNSCheckLocked(domain, res, gen)
	}
	call.res = res
	d.nsMu.Unlock()
	close(call.done)
	return res
}

// runSerializedNSCheck ensures at most one delegation check hits the network at
// a time while still honoring ctx's deadline if another check is in flight. ran
// is false when the deadline passed before this one had its turn.
func (d *DNS) runSerializedNSCheck(ctx context.Context, domain string) (res api.Result, ran bool) {
	if d.nsCheckSem != nil {
		select {
		case d.nsCheckSem <- struct{}{}:
			defer func() { <-d.nsCheckSem }()
		case <-ctx.Done():
			return d.unknownCheckResult(domain), false
		}
	}
	return d.runNSCheck(ctx, domain), true
}

func (d *DNS) zoneExists(domain string) bool {
	found := false
	d.cfg.View(func() {
		zones, _ := d.cfg.Get("dns").(map[string]any)
		_, found = zones[domain].(map[string]any)
	})
	return found
}

// refreshLocalIPs picks up addresses added to local network interfaces since
// startup without making external HTTP requests.
func (d *DNS) refreshLocalIPs(ctx context.Context) {
	if d.detect == nil {
		return
	}
	locals := d.detect.localAddrs()
	if len(locals) == 0 {
		return
	}

	v4, v6, _ := d.IPInfo()
	var addV4, addV6 []IPEntry
	for _, la := range locals {
		if la.v6 {
			if strings.HasPrefix(strings.ToLower(la.addr), "fe80:") {
				continue
			}
			if !containsAddr(v6, la.addr) && !containsAddr(addV6, la.addr) {
				addV6 = append(addV6, IPEntry{Address: la.addr, Public: !isPrivateIPv6(la.addr)})
			}
		} else if !containsAddr(v4, la.addr) && !containsAddr(addV4, la.addr) {
			addV4 = append(addV4, IPEntry{Address: la.addr, Public: !isPrivateIPv4(la.addr)})
		}
	}
	if len(addV4) == 0 && len(addV6) == 0 {
		return
	}

	d.detect.lookupPTRs(ctx, d.log, addV4, addV6)

	changed := false
	d.mu.Lock()
	for _, e := range addV4 {
		if !containsAddr(d.ipv4, e.Address) {
			d.ipv4 = append(d.ipv4, e)
			changed = true
			if e.Public && (d.primary == "" || d.primary == "127.0.0.1" || isPrivateIPv4(d.primary)) {
				d.primary = e.Address
			}
		}
	}
	for _, e := range addV6 {
		if !containsAddr(d.ipv6, e.Address) {
			d.ipv6 = append(d.ipv6, e)
			changed = true
		}
	}
	d.mu.Unlock()

	if changed {
		go d.SyncConfig()
	}
}

func (d *DNS) expectedNameserverHosts(domain string, ips dnsconfig.IPConfig) (hosts []nsHostCheck, editable bool, exists bool) {
	d.cfg.View(func() {
		zones, _ := d.cfg.Get("dns").(map[string]any)
		if zone, _ := zones[domain].(map[string]any); zone != nil {
			exists = true
			hosts, editable = zoneHosts(domain, zone, ips)
		}
	})
	return hosts, editable, exists
}

// zoneHosts lists the nameservers a zone should be delegated to. editable is
// false when NS records at the apex decide them.
func zoneHosts(domain string, zone map[string]any, ips dnsconfig.IPConfig) (hosts []nsHostCheck, editable bool) {
	if own := recordsNamed(zone, domain, "NS"); len(own) > 0 {
		for _, r := range own {
			name := strings.ToLower(strings.TrimSuffix(str(r["value"]), "."))
			ip := ""
			if at := recordsNamed(zone, name, "A", "AAAA"); len(at) > 0 {
				ip = resolveRecordAddress(str(at[0]["value"]), str(at[0]["type"]), name, ips)
			}
			hosts = append(hosts, nsHostCheck{Name: name, IP: ip, Source: "record"})
		}
		return hosts, false
	}
	ns, _ := zoneNameservers(domain, zone, ips)
	for _, h := range ns.Hosts {
		name := h.Label + "." + domain
		ip := h.IP
		source := "manual"
		if ip == "" {
			ip = h.Auto
			source = "auto"
		}
		if at := recordsNamed(zone, name, "A", "AAAA"); len(at) > 0 {
			ip = resolveRecordAddress(str(at[0]["value"]), str(at[0]["type"]), name, ips)
			source = "record"
		}
		hosts = append(hosts, nsHostCheck{Name: name, Label: h.Label, IP: ip, Source: source})
	}
	return hosts, true
}

// sameHosts reports whether two lists name the same nameservers at the same
// addresses, whatever a check found out about them.
func sameHosts(a, b []nsHostCheck) bool {
	return slices.EqualFunc(a, b, func(x, y nsHostCheck) bool {
		return x.Name == y.Name && x.IP == y.IP && x.Source == y.Source
	})
}

// resolveRecordAddress is the address odac-dns answers with for a record: an
// empty or a loopback value stands for the server's own address. It is "" while
// the server knows no public one.
func resolveRecordAddress(val, rtype, name string, ips dnsconfig.IPConfig) string {
	loopback, family := "127.0.0.1", "ipv4"
	if rtype == "AAAA" {
		loopback, family = "::1", "ipv6"
	}
	if val != "" && val != loopback {
		return val
	}
	if addr := ips.AddressFor(name, family); isPublicOwn(addr, ips) {
		return addr
	}
	return ""
}

func (d *DNS) unknownCheckResult(domain string) api.Result {
	ips := ipConfig(d.IPInfo())
	hosts, editable, exists := d.expectedNameserverHosts(domain, ips)
	if !exists {
		return api.Res(false, __("No DNS zone found for domain %s.", domain), map[string]any{"code": nsCodeNoZone})
	}
	for i := range hosts {
		hosts[i].Status = nsStatusUnknown
	}
	return api.Res(true, "", d.formatCheckResult(domain, hosts, nil, editable, ips))
}

func (d *DNS) runNSCheck(ctx context.Context, domain string) api.Result {
	d.refreshLocalIPs(ctx)

	ips := ipConfig(d.IPInfo())
	hosts, editable, exists := d.expectedNameserverHosts(domain, ips)
	if !exists {
		return api.Res(false, __("No DNS zone found for domain %s.", domain), map[string]any{"code": nsCodeNoZone})
	}

	ex := d.checkExchanger()
	resolvers := d.checkResolvers()
	deleg := queryParentDelegation(ctx, ex, resolvers, domain, ips)
	if !deleg.known {
		for i := range hosts {
			hosts[i].Status = nsStatusUnknown
		}
		return api.Res(true, "", d.formatCheckResult(domain, hosts, nil, editable, ips))
	}

	foreign, anyOK := evaluateDelegation(domain, hosts, deleg, ips)
	if editable { // NS records at the apex retire nothing
		foreign = d.withoutRetired(domain, foreign)
	}
	if anyOK && resolversServfail(ctx, ex, resolvers, domain) {
		for i := range hosts {
			if hosts[i].Status == nsStatusOK {
				hosts[i].Status = nsStatusNoAnswer
			}
		}
	}

	if editable {
		if updated := d.reconcileNameservers(domain, hosts, deleg, ips); updated {
			// Refresh expected IPs in the response after automatic address updates.
			refreshed, _, _ := d.expectedNameserverHosts(domain, ips)
			for _, now := range refreshed {
				for i := range hosts {
					if hosts[i].Name == now.Name {
						hosts[i].IP = now.IP
					}
				}
			}
		}
	}

	return api.Res(true, "", d.formatCheckResult(domain, hosts, foreign, editable, ips))
}

// withoutRetired drops the zone's own former nameserver names. The registrar
// lists them until its owner updates it, and they are not another provider's.
func (d *DNS) withoutRetired(domain string, names []string) []string {
	retired := map[string]bool{}
	d.cfg.View(func() {
		zones, _ := d.cfg.Get("dns").(map[string]any)
		zone, _ := zones[domain].(map[string]any)
		ns, _ := zoneNameservers(domain, zone, dnsconfig.IPConfig{})
		for _, host := range ns.Retired {
			retired[host.Label+"."+domain] = true
		}
	})
	var out []string
	for _, name := range names {
		if !retired[name] {
			out = append(out, name)
		}
	}
	return out
}

func (d *DNS) formatCheckResult(domain string, hosts []nsHostCheck, foreign []string, editable bool, ips dnsconfig.IPConfig) map[string]any {
	hostList := make([]any, len(hosts))
	for i, h := range hosts {
		item := map[string]any{
			"name":   h.Name,
			"label":  h.Label,
			"ip":     h.IP,
			"source": h.Source,
			"status": h.Status,
		}
		if h.Found != "" {
			item["found"] = h.Found
		}
		hostList[i] = item
	}
	if foreign == nil {
		foreign = []string{}
	}
	addresses := []any{}
	for _, e := range append(publicEntries(ips.IPv4), publicEntries(ips.IPv6)...) {
		addresses = append(addresses, map[string]any{"address": e.Address, "ptr": e.PTR})
	}
	return map[string]any{
		"domain":    domain,
		"checkedAt": d.now().UTC().Format(time.RFC3339),
		"editable":  editable,
		"hosts":     hostList,
		"foreign":   foreign,
		"addresses": addresses,
	}
}

// evaluateDelegation fills each host's Status (and Found on wrong_ip) from the
// parent zone's NS list and glue, returning any unexpected NS names and whether
// at least one host matched its delegation.
func evaluateDelegation(domain string, hosts []nsHostCheck, deleg parentDelegation, ips dnsconfig.IPConfig) (foreign []string, anyOK bool) {
	parentSet := map[string]bool{}
	for _, n := range deleg.ns {
		parentSet[n] = true
	}
	expectedSet := map[string]bool{}
	for _, h := range hosts {
		expectedSet[h.Name] = true
	}
	for _, n := range deleg.ns {
		if !expectedSet[n] {
			foreign = append(foreign, n)
		}
	}
	sort.Strings(foreign)

	for i := range hosts {
		h := &hosts[i]
		if !parentSet[h.Name] {
			h.Status = nsStatusMissing
			continue
		}
		inBailiwick := h.Name == domain || strings.HasSuffix(h.Name, "."+domain)
		glue := deleg.glue[h.Name]
		if !inBailiwick {
			if h.IP != "" && len(glue) > 0 && !containsCanonicalIP(glue, h.IP) {
				h.Status = nsStatusWrongIP
				h.Found = glue[0]
				continue
			}
			h.Status = nsStatusOK
			anyOK = true
			continue
		}

		if len(glue) == 0 {
			h.Status = nsStatusWrongIP
			continue
		}
		if h.Source == "auto" || h.IP == "" {
			if bad := firstForeignIP(glue, ips); bad != "" {
				if addressUnknown(h.IP, bad, ips) {
					h.Status = nsStatusUnknown
					continue
				}
				h.Status = nsStatusWrongIP
				h.Found = bad
				continue
			}
			h.Status = nsStatusOK
			anyOK = true
			continue
		}

		want := canonicalIP(h.IP)
		if !containsCanonicalIP(glue, want) {
			h.Status = nsStatusWrongIP
			h.Found = glue[0]
			continue
		}
		if bad := firstForeignIPExcept(glue, ips, want); bad != "" {
			h.Status = nsStatusWrongIP
			h.Found = bad
			continue
		}
		h.Status = nsStatusOK
		anyOK = true
	}
	return foreign, anyOK
}

func resolversServfail(ctx context.Context, ex dnsquery.Exchanger, resolvers []string, domain string) bool {
	if len(resolvers) == 0 {
		return false
	}
	answers := dnsquery.Ask(ctx, ex, resolvers, domain, dns.TypeSOA)
	servfail := 0
	for _, a := range answers {
		if a.Servfail {
			servfail++
		}
	}
	return servfail >= dnsquery.Quorum(resolvers)
}

// reconcileNameservers applies what a definite check proved to a managed zone:
// pins an automatic address to the server's glue IP, re-picks an automatic
// address when the host is definitely missing at the parent, and drops retired
// names once every current host is ok. It leaves a zone alone that was changed
// while the check was on the network, since hosts then describe another setting.
func (d *DNS) reconcileNameservers(domain string, hosts []nsHostCheck, deleg parentDelegation, ips dnsconfig.IPConfig) bool {
	statusByName := map[string]string{}
	allOK := len(hosts) > 0
	for _, h := range hosts {
		statusByName[h.Name] = h.Status
		if h.Status != nsStatusOK {
			allOK = false
		}
	}
	parentSet := map[string]bool{}
	for _, n := range deleg.ns {
		parentSet[n] = true
	}

	changed := false
	d.cfg.Mutate(func() {
		zones, _ := d.cfg.Get("dns").(map[string]any)
		zone, _ := zones[domain].(map[string]any)
		if zone == nil || len(recordsNamed(zone, domain, "NS")) > 0 {
			return
		}
		if current, _ := zoneHosts(domain, zone, ips); !sameHosts(current, hosts) {
			return
		}
		ns, _ := zoneNameservers(domain, zone, ips)
		for i := range ns.Hosts {
			h := &ns.Hosts[i]
			fqdn := h.Label + "." + domain
			if h.IP != "" || len(recordsNamed(zone, fqdn, "A", "AAAA")) > 0 {
				continue
			}
			switch statusByName[fqdn] {
			case nsStatusOK, nsStatusNoAnswer:
				glue := deleg.glue[fqdn]
				if len(glue) > 0 && !containsCanonicalIP(glue, h.Auto) {
					if pinned := preferredOwnGlue(glue, ips); pinned != "" {
						h.Auto = pinned
					}
				}
			case nsStatusMissing:
				// A server that seems to have lost its IPv4 may only have failed
				// to look it up, see settleAuto.
				next := defaultNameserverAddress(fqdn, domain, ips)
				lostIPv4 := strings.Contains(next, ":") && h.Auto != "" && !strings.Contains(h.Auto, ":")
				if next != "" && !lostIPv4 {
					h.Auto = next
				}
			}
		}
		if allOK && len(ns.Retired) > 0 {
			var kept []dnsconfig.Nameserver
			for _, r := range ns.Retired {
				if parentSet[r.Label+"."+domain] {
					kept = append(kept, r)
				}
			}
			ns.Retired = kept
		}

		value := nameserversValue(ns)
		if !reflect.DeepEqual(value, zone["ns"]) {
			zone["ns"] = value
			d.updateSOASerial(zones, domain)
			d.cfg.Touch("dns")
			changed = true
		}
	})
	if changed {
		d.persistAndSync()
	}
	return changed
}

// preferredOwnGlue picks the own public IPv4 (else IPv6) from a host's glue.
func preferredOwnGlue(glue []string, ips dnsconfig.IPConfig) string {
	var v6 string
	for _, ip := range glue {
		if !isPublicOwn(ip, ips) {
			continue
		}
		if !strings.Contains(ip, ":") {
			return ip
		}
		if v6 == "" {
			v6 = ip
		}
	}
	return v6
}

// queryParentDelegation finds the parent zone's authoritative nameservers and
// reads the delegation NS records and glue for domain. ips tells which address
// family this server can be expected to reach them over.
func queryParentDelegation(ctx context.Context, ex dnsquery.Exchanger, resolvers []string, domain string, ips dnsconfig.IPConfig) parentDelegation {
	parentNS := findParentNS(ctx, ex, resolvers, domain)
	if len(parentNS) == 0 {
		return parentDelegation{}
	}
	onlyIPv6 := len(publicEntries(ips.IPv4)) == 0 && len(publicEntries(ips.IPv6)) > 0
	servers := resolveNSServers(ctx, ex, resolvers, parentNS, onlyIPv6)
	if len(servers) == 0 {
		return parentDelegation{}
	}

	q := dnsquery.Question(domain, dns.TypeNS, false)
	for _, server := range servers {
		in, err := ex.Exchange(ctx, server, q.Copy())
		if err != nil || in == nil {
			continue
		}
		if deleg, ok := parseParentReply(domain, in); ok {
			return deleg
		}
	}
	return parentDelegation{}
}

// findParentNS walks up the labels of domain until public resolvers return the
// parent zone's NS hostnames.
func findParentNS(ctx context.Context, ex dnsquery.Exchanger, resolvers []string, domain string) []string {
	if len(resolvers) == 0 {
		return nil
	}
	q := dnsquery.Quorum(resolvers)
	for parent := parentOf(domain); parent != ""; parent = parentOf(parent) {
		answers := dnsquery.Ask(ctx, ex, resolvers, parent, dns.TypeNS)
		fqdn := dns.Fqdn(parent)
		var found []string
		seen := map[string]bool{}
		answered, servfail := 0, 0
		for _, a := range answers {
			if a.Answered {
				answered++
			}
			if a.Servfail {
				servfail++
				continue
			}
			for _, rr := range a.RRs {
				ns, ok := rr.(*dns.NS)
				if !ok || !strings.EqualFold(ns.Hdr.Name, fqdn) {
					continue
				}
				host := strings.ToLower(strings.TrimSuffix(ns.Ns, "."))
				if host != "" && !seen[host] {
					seen[host] = true
					found = append(found, host)
				}
			}
		}
		if len(found) > 0 {
			sort.Strings(found)
			return found
		}
		if servfail >= q || answered < q {
			return nil
		}
	}
	return nil
}

// resolveNSServers turns parent NS hostnames into up to maxParentNSQueries
// host:53 addresses. The other family is looked up only when the preferred one
// does not fill the list: nearly every top level domain has enough IPv4
// nameservers to leave no room for an IPv6 one, which is all that a server
// without IPv4 can reach. Whoever owns the parent zone picks these addresses, so
// only public ones are asked: a private one would aim the queries at the
// internal network, and loopback at odac-dns, whose own answer would pass for
// the parent's.
func resolveNSServers(ctx context.Context, ex dnsquery.Exchanger, resolvers []string, names []string, preferIPv6 bool) []string {
	families := []uint16{dns.TypeA, dns.TypeAAAA}
	if preferIPv6 {
		families = []uint16{dns.TypeAAAA, dns.TypeA}
	}
	names = names[:min(len(names), maxParentNSNames)]
	var out []string
	for _, family := range families {
		for _, name := range names {
			rrs, _ := dnsquery.First(ctx, ex, resolvers, name, family)
			for _, rr := range rrs {
				var ip net.IP
				switch r := rr.(type) {
				case *dns.A:
					ip = r.A
				case *dns.AAAA:
					ip = r.AAAA
				}
				addr, ok := netip.AddrFromSlice(ip)
				if addr = addr.Unmap(); !ok || !netutil.IsPublicAddr(addr) {
					continue
				}
				server := netip.AddrPortFrom(addr, 53).String()
				if slices.Contains(out, server) {
					continue
				}
				if out = append(out, server); len(out) == maxParentNSQueries {
					return out
				}
			}
		}
	}
	return out
}

// parseParentReply validates one reply from a parent zone nameserver. A reply
// with RecursionAvailable set came from a recursive resolver (e.g. a network
// intercepting port 53) and is rejected, as is a truncated one, which may lack
// nameservers or glue.
func parseParentReply(domain string, in *dns.Msg) (parentDelegation, bool) {
	if in.RecursionAvailable || in.Truncated {
		return parentDelegation{}, false
	}
	if in.Rcode != dns.RcodeSuccess && in.Rcode != dns.RcodeNameError {
		return parentDelegation{}, false
	}

	fqdn := dns.Fqdn(domain)
	ns := extractNSNames(fqdn, in.Ns)
	if len(ns) == 0 && in.Authoritative {
		ns = extractNSNames(fqdn, in.Answer)
	}
	if len(ns) > 0 {
		return parentDelegation{
			known: true,
			ns:    ns,
			glue:  extractGlue(in.Extra),
		}, true
	}
	if in.Authoritative {
		return parentDelegation{known: true, glue: map[string][]string{}}, true
	}
	return parentDelegation{}, false
}

func extractNSNames(fqdn string, rrs []dns.RR) []string {
	var out []string
	seen := map[string]bool{}
	for _, rr := range rrs {
		ns, ok := rr.(*dns.NS)
		if !ok || !strings.EqualFold(ns.Hdr.Name, fqdn) {
			continue
		}
		host := strings.ToLower(strings.TrimSuffix(ns.Ns, "."))
		if host != "" && !seen[host] {
			seen[host] = true
			out = append(out, host)
		}
	}
	return out
}

func extractGlue(rrs []dns.RR) map[string][]string {
	glue := map[string][]string{}
	for _, rr := range rrs {
		var name, ip string
		switch r := rr.(type) {
		case *dns.A:
			if addr, ok := netip.AddrFromSlice(r.A.To4()); ok {
				name = strings.ToLower(strings.TrimSuffix(r.Hdr.Name, "."))
				ip = addr.String()
			}
		case *dns.AAAA:
			if addr, ok := netip.AddrFromSlice(r.AAAA.To16()); ok {
				name = strings.ToLower(strings.TrimSuffix(r.Hdr.Name, "."))
				ip = addr.Unmap().String()
			}
		}
		if name == "" || ip == "" {
			continue
		}
		if !containsCanonicalIP(glue[name], ip) {
			glue[name] = append(glue[name], ip)
		}
	}
	return glue
}

func parentOf(domain string) string {
	i := strings.IndexByte(domain, '.')
	if i < 0 || i == len(domain)-1 {
		return ""
	}
	return domain[i+1:]
}

func canonicalIP(ip string) string {
	if addr, err := netip.ParseAddr(ip); err == nil {
		return addr.Unmap().String()
	}
	return ip
}

func containsCanonicalIP(list []string, target string) bool {
	want := canonicalIP(target)
	for _, item := range list {
		if canonicalIP(item) == want {
			return true
		}
	}
	return false
}

// addressUnknown reports whether glue may be the server's own address after all:
// it is of the family the host is expected at, and the server knows no public
// address of that family. Behind NAT that is a failed lookup of the external
// address, not a wrong delegation.
func addressUnknown(expected, glue string, ips dnsconfig.IPConfig) bool {
	v6 := strings.Contains(glue, ":")
	if expected != "" && strings.Contains(expected, ":") != v6 {
		return false
	}
	set := ips.IPv4
	if v6 {
		set = ips.IPv6
	}
	return len(publicEntries(set)) == 0
}

func firstForeignIP(glue []string, ips dnsconfig.IPConfig) string {
	for _, ip := range glue {
		if !isPublicOwn(ip, ips) {
			return ip
		}
	}
	return ""
}

func firstForeignIPExcept(glue []string, ips dnsconfig.IPConfig, allowed string) string {
	for _, ip := range glue {
		if canonicalIP(ip) == allowed {
			continue
		}
		if !isPublicOwn(ip, ips) {
			return ip
		}
	}
	return ""
}

// maybeBackgroundNSCheck runs one due zone's delegation check in the background
// on a sparse, staggered cadence so automatic addresses settle and retired
// nameservers clear without bursting queries on startup or across many zones.
func (d *DNS) maybeBackgroundNSCheck(bgCtx context.Context, gen uint64) {
	now := d.now()
	d.nsMu.Lock()
	if d.bgRunning {
		d.nsMu.Unlock()
		return
	}
	if d.bgNextAt.IsZero() {
		d.bgNextAt = now.Add(d.bgInitialDelay())
		d.nsMu.Unlock()
		return
	}
	if now.Before(d.bgNextAt) {
		d.nsMu.Unlock()
		return
	}
	d.bgRunning = true
	d.nsMu.Unlock()

	go func() {
		nextDelay := d.bgCheckStagger()
		defer func() {
			d.nsMu.Lock()
			d.bgRunning = false
			d.bgNextAt = d.now().Add(nextDelay)
			d.nsMu.Unlock()
		}()

		domain := d.nextDueBGZone()
		if domain == "" {
			nextDelay = d.bgCheckStagger()
			return
		}

		d.mu.Lock()
		stillActive := d.active && d.gen == gen
		d.mu.Unlock()
		if !stillActive {
			return
		}

		parent := bgCtx
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithTimeout(parent, d.checkTimeout())
		defer cancel()

		d.nsMu.Lock()
		checkGen := d.nsCacheGen
		d.nsMu.Unlock()
		res, ran := d.runSerializedNSCheck(ctx, domain)
		switch {
		case !ran:
			d.nsMu.Lock()
			delete(d.bgLastCheck, domain) // it never had its turn, so it stays due
			d.nsMu.Unlock()
		case res.Status:
			d.nsMu.Lock()
			d.keepNSCheckLocked(domain, res, checkGen)
			d.nsMu.Unlock()
		default:
			d.log.Log(fmt.Sprintf("Background NS check for %s skipped: %s", domain, res.Message))
		}
	}()
}

// nextDueBGZone returns the zone that has waited longest past bgCheckEvery, or
// "" when every zone was checked recently.
func (d *DNS) nextDueBGZone() string {
	var zones []string
	d.cfg.View(func() {
		m, _ := d.cfg.Get("dns").(map[string]any)
		for name, z := range m {
			if _, ok := z.(map[string]any); ok {
				zones = append(zones, name)
			}
		}
	})
	if len(zones) == 0 {
		return ""
	}
	sort.Strings(zones)

	now := d.now()
	cutoff := now.Add(-d.bgCheckEvery())
	present := map[string]bool{}
	for _, z := range zones {
		present[z] = true
	}

	d.nsMu.Lock()
	defer d.nsMu.Unlock()
	for k := range d.bgLastCheck {
		if !present[k] {
			delete(d.bgLastCheck, k)
		}
	}
	var chosen string
	var oldest time.Time
	for _, z := range zones {
		last := d.bgLastCheck[z]
		if !last.IsZero() && last.After(cutoff) {
			continue
		}
		if chosen == "" || last.Before(oldest) {
			chosen = z
			oldest = last
		}
	}
	if chosen != "" {
		if d.bgLastCheck == nil {
			d.bgLastCheck = map[string]time.Time{}
		}
		// Mark immediately so a failed check still backs off for the interval.
		d.bgLastCheck[chosen] = now
	}
	return chosen
}
