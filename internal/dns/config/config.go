// Package config defines the data structures for DNS zone configuration.
// These structs map directly to the JSON payload received from the Node.js
// control plane via the Unix socket API, enabling zero-copy deserialization.
package config

import "strings"

// Config represents the top-level DNS configuration payload sent by Node.js.
type Config struct {
	IPs   IPConfig        `json:"ips"`
	Zones map[string]Zone `json:"zones"`
}

// IPConfig holds the server's detected IP addresses for auto-populating
// A/AAAA records when explicit values resolve to loopback (127.0.0.1).
type IPConfig struct {
	IPv4 []IPEntry `json:"ipv4"`
	IPv6 []IPEntry `json:"ipv6"`
	// Primary is the preferred IPv4 address for backward compatibility.
	Primary string `json:"primary"`
}

// IPEntry represents a single detected IP address with optional PTR record.
type IPEntry struct {
	Address string `json:"address"`
	PTR     string `json:"ptr"`
	Public  bool   `json:"public"`
}

// Zone represents a DNS zone with its SOA record and resource records.
type Zone struct {
	// Nameservers is nil for a zone written before the setting existed; the
	// resolver then serves DefaultNameserverLabels.
	Nameservers *Nameservers `json:"ns,omitempty"`
	Records     []Record     `json:"records"`
	SOA         SOARecord    `json:"soa"`
}

// DefaultNameserverLabels are the in-zone hosts a zone is delegated to until
// its operator renames them. The first is also the SOA primary.
var DefaultNameserverLabels = [...]string{"ns1", "ns2"}

// Nameservers is a zone's own nameserver set. The orchestrator writes it,
// odac-dns answers from it.
type Nameservers struct {
	Hosts []Nameserver `json:"hosts"`
	// Retired hosts left the NS set but keep their addresses: the registrar
	// delegates to the old name until its owner changes it there, and an
	// NXDOMAIN for that name would take the whole zone down.
	Retired []Nameserver `json:"retired,omitempty"`
}

// Nameserver is one in-zone nameserver host.
type Nameserver struct {
	Label string `json:"label"`
	IP    string `json:"ip,omitempty"`   // the operator's choice; empty means automatic
	Auto  string `json:"auto,omitempty"` // the address chosen automatically, kept so it does not move by itself
}

// Address is the address the host is served with, "" when none is known yet.
func (n Nameserver) Address() string {
	if n.IP != "" {
		return n.IP
	}
	return n.Auto
}

// SOARecord holds the Start of Authority fields for a zone.
// Serial follows the YYYYMMDDNN convention and is managed by Node.js.
type SOARecord struct {
	Email   string `json:"email"`
	Expire  int    `json:"expire"`
	Minimum int    `json:"minimum"`
	Primary string `json:"primary"`
	Refresh int    `json:"refresh"`
	Retry   int    `json:"retry"`
	Serial  int    `json:"serial"`
	TTL     int    `json:"ttl"`
}

// Record represents a single DNS resource record within a zone.
// The Type field determines which response handler processes this record.
type Record struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Priority int    `json:"priority,omitempty"` // MX priority
	TTL      int    `json:"ttl"`
	Type     string `json:"type"` // A, AAAA, CNAME, MX, TXT, NS, CAA
	Value    string `json:"value"`
}

// AddressFor picks the server address that answers for name when a record
// carries none. family is "ipv4" or "ipv6". Priority: an address whose PTR is
// name, its parent or its child, then the first public one, then (IPv4 only)
// Primary.
func (c IPConfig) AddressFor(name, family string) string {
	list := c.IPv4
	if family == "ipv6" {
		list = c.IPv6
	}

	name = strings.ToLower(name)
	for _, entry := range list {
		ptr := strings.ToLower(entry.PTR)
		if ptr != "" && (ptr == name || strings.HasSuffix(name, "."+ptr) || strings.HasSuffix(ptr, "."+name)) {
			return entry.Address
		}
	}
	for _, entry := range list {
		if entry.Public {
			return entry.Address
		}
	}
	if family == "ipv4" {
		return c.Primary
	}
	return ""
}
