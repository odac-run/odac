package domains

import (
	"net/netip"
	"strings"

	"golang.org/x/net/idna"

	"odac/internal/netutil"
)

const maxHostnameLen = 253

// hostnameValid reports whether domain (already lowercased) is a name ODAC
// can serve, and returns its ASCII form: an IPv4 literal, "localhost", or a
// hostname of LDH labels with an optional leading "*." wildcard label.
// Internationalized names are converted to punycode, since that is what DNS
// queries, SNI and ACME carry; a Unicode key would match none of them.
func hostnameValid(domain string) (string, bool) {
	if domain == "localhost" {
		return domain, true
	}
	if addr, err := netip.ParseAddr(domain); err == nil {
		return domain, addr.Is4()
	}

	name := domain
	wildcard := strings.HasPrefix(name, "*.")
	if wildcard {
		name = name[2:]
	}
	if !isASCII(name) {
		converted, err := idna.Lookup.ToASCII(name)
		if err != nil {
			return "", false
		}
		name = converted
	}

	limit := maxHostnameLen
	if wildcard {
		limit -= len("*.")
	}
	if len(name) > limit || !netutil.IsHostname(name) {
		return "", false
	}
	if wildcard {
		name = "*." + name
	}
	return name, true
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
