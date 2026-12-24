package netutil

import "strings"

const (
	maxHostnameLen = 253
	maxLabelLen    = 63
)

// IsHostname reports whether name (lowercase ASCII) is a dotted name of RFC 1123 labels
// that could be registered: no address, no single label, no all-digit top-level label
// (RFC 3696 section 2, which also keeps 999.1.1.1 out).
func IsHostname(name string) bool {
	if len(name) > maxHostnameLen {
		return false
	}
	dots := 0
	for {
		label, rest, more := strings.Cut(name, ".")
		if !ldhLabel(label) {
			return false
		}
		if !more {
			return dots > 0 && strings.Trim(label, "0123456789") != ""
		}
		dots++
		name = rest
	}
}

// ldhLabel is RFC 1123: letters, digits and interior hyphens, 1 to 63 bytes.
// Underscores are refused because no public CA issues for them.
func ldhLabel(label string) bool {
	if label == "" || len(label) > maxLabelLen || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}
