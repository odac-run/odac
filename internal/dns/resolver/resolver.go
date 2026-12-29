// Package resolver implements the authoritative DNS query processing engine.
// It handles zone resolution, record lookup, and RFC-compliant response
// generation for all supported record types. Designed for O(1) zone lookups
// and minimal allocations per query using sync.Pool and pre-built zone maps.
package resolver

import (
	"log"
	"net"
	"strings"
	"sync"

	"github.com/miekg/dns"

	"odac/internal/dns/config"
)

// Resolver is the core DNS query handler. It maintains an in-memory zone
// database that is atomically swapped on config updates from Node.js.
type Resolver struct {
	ips   config.IPConfig
	mu    sync.RWMutex
	zones map[string]*zoneData // domain -> zone (read-heavy, write-rare)
}

// zoneData is the pre-processed zone optimized for query-time performance.
// Records are indexed by (lowercase name, type) for O(1) lookup per query.
// Name existence and wildcard matching are also pre-indexed for O(1) lookups.
type zoneData struct {
	domain    string
	names     map[string]struct{}           // unique record names for O(1) existence check
	records   map[recordKey][]config.Record // (name, type) -> records
	soa       config.SOARecord
	wildcards map[string]string // parent domain -> wildcard name (e.g. "b.com" -> "*.b.com")
}

// recordKey is the composite key for record indexing.
type recordKey struct {
	name  string
	rtype string
}

// maxUDPPayload is the EDNS(0) buffer size ODAC advertises and the most it
// sends over UDP whatever a client offers: 1232 bytes avoids IP
// fragmentation on any path (DNS Flag Day 2020). Larger answers set TC and
// the client retries over TCP.
const maxUDPPayload = 1232

// NewResolver creates a new DNS resolver with empty zone data.
func NewResolver() *Resolver {
	return &Resolver{
		zones: make(map[string]*zoneData),
	}
}

// UpdateConfig atomically replaces the entire zone database.
// Called when Node.js sends a POST /config with fresh zone data.
// Builds optimized lookup indices for O(1) per-query performance.
func (r *Resolver) UpdateConfig(cfg config.Config) {
	newZones := make(map[string]*zoneData, len(cfg.Zones))

	for domain, zone := range cfg.Zones {
		zd := &zoneData{
			domain:    strings.ToLower(domain),
			names:     make(map[string]struct{}),
			records:   make(map[recordKey][]config.Record),
			soa:       zone.SOA,
			wildcards: make(map[string]string),
		}

		// Build record index: group by (lowercase name, uppercase type)
		// Simultaneously build name existence set and wildcard index
		for _, rec := range zone.Records {
			name := strings.ToLower(rec.Name)
			key := recordKey{
				name:  name,
				rtype: strings.ToUpper(rec.Type),
			}
			zd.records[key] = append(zd.records[key], rec)
			zd.names[name] = struct{}{}

			// Index wildcards: "*.example.com" -> parent "example.com"
			if strings.HasPrefix(name, "*.") {
				zd.wildcards[name[2:]] = name
			}
		}
		addNameservers(zd, zone.Nameservers)

		newZones[zd.domain] = zd
	}

	r.mu.Lock()
	r.zones = newZones
	r.ips = cfg.IPs
	r.mu.Unlock()

	log.Printf("[DNS] Config updated: %d zones loaded", len(newZones))
}

// addNameservers makes a zone answer for the delegation its registrar holds.
// Resolvers that check the child side (many ISP resolvers do) ask the zone
// itself for its nameserver hosts; an NXDOMAIN there marks the server lame and
// every name in the zone stops resolving through them. Operator NS records
// win, and a host that already has an address or CNAME is left alone.
func addNameservers(zd *zoneData, ns *config.Nameservers) {
	apex := recordKey{name: zd.domain, rtype: "NS"}
	if len(zd.records[apex]) > 0 {
		return
	}
	if ns == nil || len(ns.Hosts) == 0 {
		ns = &config.Nameservers{}
		for _, label := range config.DefaultNameserverLabels {
			ns.Hosts = append(ns.Hosts, config.Nameserver{Label: label})
		}
	}
	for _, host := range ns.Hosts {
		name := strings.ToLower(host.Label) + "." + zd.domain
		zd.records[apex] = append(zd.records[apex], config.Record{Name: zd.domain, Type: "NS", Value: name})
		zd.addNameserverAddress(name, host)
	}
	for _, host := range ns.Retired {
		zd.addNameserverAddress(strings.ToLower(host.Label)+"."+zd.domain, host)
	}
}

// addNameserverAddress serves an address the operator chose alone. An
// automatic IPv4 host also answers with the server's IPv6, which makes the
// zone reachable for IPv6-only resolvers. An empty value is filled in per
// query from the detected addresses.
func (zd *zoneData) addNameserverAddress(name string, host config.Nameserver) {
	if zd.hasAddress(name) {
		return
	}
	zd.names[name] = struct{}{}
	add := func(rtype, value string) {
		zd.records[recordKey{name: name, rtype: rtype}] = []config.Record{{Name: name, Type: rtype, Value: value}}
	}
	address := host.Address()
	if strings.Contains(address, ":") {
		add("AAAA", address)
		return
	}
	add("A", address)
	if host.IP == "" {
		add("AAAA", "")
	}
}

func (zd *zoneData) hasAddress(name string) bool {
	for _, t := range [...]string{"A", "AAAA", "CNAME"} {
		if len(zd.records[recordKey{name: name, rtype: t}]) > 0 {
			return true
		}
	}
	return false
}

// ServeDNS implements the miekg/dns.Handler interface.
// This is the hot path — every DNS query hits this method.
func (r *Resolver) ServeDNS(w dns.ResponseWriter, req *dns.Msg) {
	msg := new(dns.Msg)
	msg.SetReply(req)
	msg.Authoritative = true
	msg.Compress = true

	// Validate request structure
	if len(req.Question) == 0 {
		msg.Rcode = dns.RcodeFormatError
		reply(w, req, msg)
		return
	}

	q := req.Question[0]
	qName := strings.ToLower(strings.TrimSuffix(q.Name, "."))
	qType := q.Qtype

	// Resolve zone: exact match first, then walk up the domain tree
	r.mu.RLock()
	zone, domain := r.resolveZone(qName)
	ips := r.ips
	r.mu.RUnlock()

	if zone == nil {
		// Not a zone we host. NXDOMAIN with AA would be an authoritative
		// claim that the name does not exist anywhere (and is cached as
		// such); an authoritative-only server answers REFUSED.
		msg.Authoritative = false
		msg.Rcode = dns.RcodeRefused
		reply(w, req, msg)
		return
	}

	// Determine the matched name (exact or wildcard fallback)
	exists, matchName := r.matchName(zone, qName, domain)
	if !exists {
		// Name does not exist → NXDOMAIN with SOA in authority (RFC 2308)
		msg.Rcode = dns.RcodeNameError
		r.addSOAAuthority(msg, zone, domain)
		reply(w, req, msg)
		return
	}

	// RFC 8482: Refuse ANY queries to prevent amplification attacks.
	// Return only SOA to minimize response size.
	if qType == dns.TypeANY {
		r.processSOA(msg, zone, domain)
		reply(w, req, msg)
		return
	}

	// RFC 1034: CNAME takes precedence. If a CNAME exists for this name,
	// return the CNAME first, then chase in-zone targets to include their
	// A/AAAA records in the same response. This prevents resolution failures
	// with recursive resolvers that fail to chase CNAMEs independently
	// (common with certain ISP resolvers).
	cnameKey := recordKey{name: matchName, rtype: "CNAME"}
	if cnameRecords, ok := zone.records[cnameKey]; ok && len(cnameRecords) > 0 {
		r.processCNAME(msg, cnameRecords, qName)
		r.chaseCNAME(msg, zone, cnameRecords, qType, ips)
		reply(w, req, msg)
		return
	}

	// Dispatch to the appropriate record type handler
	fqdn := dns.Fqdn(qName)

	switch qType {
	case dns.TypeA:
		r.processA(msg, zone, matchName, fqdn, ips)
	case dns.TypeAAAA:
		r.processAAAA(msg, zone, matchName, fqdn, ips)
	case dns.TypeCNAME:
		r.processCNAME(msg, zone.records[cnameKey], qName)
	case dns.TypeMX:
		r.processMX(msg, zone, matchName, fqdn)
	case dns.TypeTXT:
		r.processTXT(msg, zone, matchName, fqdn)
	case dns.TypeNS:
		r.processNS(msg, zone, matchName, fqdn, domain, ips)
	case dns.TypeSOA:
		r.processSOA(msg, zone, domain)
	case dns.TypeCAA:
		r.processCAA(msg, zone, matchName, fqdn)
	default:
		// Unknown type → NODATA (empty answer, no error)
	}

	// RFC 2308: a NODATA answer carries the SOA, or resolvers do not cache it.
	if len(msg.Answer) == 0 && len(msg.Ns) == 0 {
		r.addSOAAuthority(msg, zone, domain)
	}

	reply(w, req, msg)
}

// reply sizes msg for the transport the query came in on and writes it.
// Over UDP the limit is 512 bytes unless the query carried an EDNS(0) OPT
// record (RFC 6891), whose buffer size is honored up to maxUDPPayload; a
// response that does not fit is cut at a record boundary with TC set, so
// the client retries over TCP instead of receiving a datagram it may drop.
// A query with OPT gets OPT back, as RFC 6891 section 7 requires.
func reply(w dns.ResponseWriter, req, msg *dns.Msg) {
	_, overUDP := w.RemoteAddr().(*net.UDPAddr)
	size := dns.MaxMsgSize
	if overUDP {
		size = dns.MinMsgSize
	}
	if opt := req.IsEdns0(); opt != nil {
		if opt.Version() != 0 {
			// Only EDNS version 0 exists; anything else is BADVERS.
			msg.Answer, msg.Ns, msg.Extra = nil, nil, nil
			msg.Rcode = dns.RcodeBadVers
		}
		if overUDP {
			size = min(max(int(opt.UDPSize()), dns.MinMsgSize), maxUDPPayload)
		}
		// Pack moves the upper bits of an extended rcode into this OPT.
		msg.SetEdns0(maxUDPPayload, false)
	}
	msg.Truncate(size)
	w.WriteMsg(msg)
}

// resolveZone finds the authoritative zone for a query name.
// Walks up the domain tree: sub.example.com → example.com → com
// Returns nil if no zone is found.
func (r *Resolver) resolveZone(qName string) (*zoneData, string) {
	domain := qName
	for {
		if z, ok := r.zones[domain]; ok {
			return z, domain
		}
		idx := strings.IndexByte(domain, '.')
		if idx < 0 {
			break
		}
		domain = domain[idx+1:]
	}
	return nil, ""
}

// matchName checks if a name exists exactly, or via a wildcard fallback (*.parent).
// Uses pre-built indices for O(1) exact match and O(d) wildcard search where d is
// the domain depth (typically 2-4). No linear record scanning.
// Returns (bool exists, string matchedName).
func (r *Resolver) matchName(zone *zoneData, qName, domain string) (bool, string) {
	if qName == domain {
		return true, qName
	}

	// O(1) exact name lookup via pre-built name set
	if _, ok := zone.names[qName]; ok {
		return true, qName
	}

	// O(d) wildcard fallback with O(1) per level via pre-built wildcard index
	parts := strings.Split(qName, ".")
	for i := 1; i < len(parts); i++ {
		sub := strings.Join(parts[i:], ".")
		if wildcard, ok := zone.wildcards[sub]; ok {
			return true, wildcard
		}
		if sub == domain {
			break
		}
	}

	return false, ""
}

// addSOAAuthority appends the zone's SOA record to the Authority section.
// Used for NXDOMAIN responses per RFC 2308 (negative caching).
func (r *Resolver) addSOAAuthority(msg *dns.Msg, zone *zoneData, domain string) {
	soa := zone.soa
	ttl := uint32(soa.TTL)
	if ttl == 0 {
		ttl = 3600
	}
	minimum := uint32(soa.Minimum)
	if minimum == 0 {
		minimum = 3600
	}

	msg.Ns = append(msg.Ns, &dns.SOA{
		Hdr:     dns.RR_Header{Name: dns.Fqdn(domain), Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: ttl},
		Expire:  uint32(soa.Expire),
		Minttl:  minimum,
		Mbox:    dns.Fqdn(soa.Email),
		Ns:      dns.Fqdn(soa.Primary),
		Refresh: uint32(soa.Refresh),
		Retry:   uint32(soa.Retry),
		Serial:  uint32(soa.Serial),
	})
}

// chaseCNAME resolves in-zone CNAME targets and appends their A/AAAA records
// to the answer section. This is critical for resolvers that do not perform
// independent CNAME chasing (common with ISP recursive resolvers). Only chases
// up to 8 levels to prevent infinite CNAME loops. O(depth) per query.
func (r *Resolver) chaseCNAME(msg *dns.Msg, zone *zoneData, cnameRecords []config.Record, qType uint16, ips config.IPConfig) {
	if qType != dns.TypeA && qType != dns.TypeAAAA {
		return
	}

	const maxDepth = 8
	for i := 0; i < maxDepth; i++ {
		if len(cnameRecords) == 0 {
			return
		}

		target := strings.ToLower(strings.TrimSuffix(cnameRecords[0].Value, "."))
		fqdn := dns.Fqdn(target)

		// Check if target has another CNAME (chain)
		nextCNAME := recordKey{name: target, rtype: "CNAME"}
		if nextRecords, ok := zone.records[nextCNAME]; ok && len(nextRecords) > 0 {
			r.processCNAME(msg, nextRecords, target)
			cnameRecords = nextRecords
			continue
		}

		// Resolve terminal target's A or AAAA record
		switch qType {
		case dns.TypeA:
			r.processA(msg, zone, target, fqdn, ips)
		case dns.TypeAAAA:
			r.processAAAA(msg, zone, target, fqdn, ips)
		}
		return
	}
}
