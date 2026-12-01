package analytics

import (
	"net"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxPathBytes bounds a stored path (wire contract §9.2): long scanner paths would
	// otherwise dominate the pageview rows.
	MaxPathBytes = 512

	// MaxUTMBytes bounds each stored UTM value (wire contract §9.2).
	MaxUTMBytes = 128

	// maxHostBytes is the longest DNS name. A longer referrer cannot be a host, and a
	// longer request host is never looked up, since the parent walk is quadratic in it.
	maxHostBytes = 253

	// maxUTMKeyBytes is the longest raw query key that can still unescape to an
	// allowlisted name ("utm_campaign" fully percent-encoded is 36 bytes).
	maxUTMKeyBytes = 36
)

// UTM holds the campaign parameters kept from a query string, the only part of a query
// that may be stored: everything else can carry tokens or e-mail addresses.
type UTM struct {
	Source   string
	Medium   string
	Campaign string
	Term     string
	Content  string
}

// SanitizePath turns a request path (already percent-decoded once by net/http, and never
// decoded again here) into the form a pageview stores: control and format characters
// removed, invalid UTF-8 replaced, at most MaxPathBytes bytes cut on a rune boundary,
// always starting with "/" (an asterisk-form "*" becomes "/*", so it can never pass for
// the health counters' "*" row). An empty result is "/".
func SanitizePath(path string) string {
	p := cleanText(path, MaxPathBytes)
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = cleanText("/"+p, MaxPathBytes)
	}
	return p
}

// ParseUTM keeps only the allowlisted campaign parameters of a raw query string. The
// first non-empty occurrence of a key wins; ref, then source, stand in for utm_source
// when it is absent. Values that do not unescape are dropped.
func ParseUTM(rawQuery string) UTM {
	var u UTM
	var ref, source string
	for q := rawQuery; q != ""; {
		var pair string
		pair, q, _ = strings.Cut(q, "&")
		key, value, _ := strings.Cut(pair, "=")
		if key == "" || value == "" || len(key) > maxUTMKeyBytes {
			continue
		}
		if strings.ContainsAny(key, "%+") {
			k, err := url.QueryUnescape(key)
			if err != nil {
				continue
			}
			key = k
		}
		var slot *string
		switch key {
		case "utm_source":
			slot = &u.Source
		case "utm_medium":
			slot = &u.Medium
		case "utm_campaign":
			slot = &u.Campaign
		case "utm_term":
			slot = &u.Term
		case "utm_content":
			slot = &u.Content
		case "ref":
			slot = &ref
		case "source":
			slot = &source
		default:
			continue
		}
		if *slot != "" {
			continue
		}
		v, err := url.QueryUnescape(value)
		if err != nil {
			continue
		}
		*slot = strings.TrimSpace(cleanText(strings.TrimSpace(v), MaxUTMBytes))
	}
	if u.Source == "" {
		if ref != "" {
			u.Source = ref
		} else {
			u.Source = source
		}
	}
	return u
}

// SanitizeReferrer reduces a Referer header to its lowercased host without "www.", or ""
// when it names no host or names the visited site itself (host is the normalized request
// host, site the configured domain key). A path never survives, since it can carry PII.
func SanitizeReferrer(referer, host, site string) string {
	ref := referrerHost(referer)
	if ref == host || ref == site {
		return ""
	}
	return ref
}

// SelfReferrer is the 404 referrer of a link on the site itself (§9.6 amendment): a broken
// internal link is the one the owner can fix, so it must not read as direct traffic.
const SelfReferrer = "self"

// NotFoundReferrer is SanitizeReferrer for the 404 pairs: a referrer on the visited site
// becomes SelfReferrer instead of "". A foreign host literally named "self" becomes "", so
// the marker stays unambiguous.
func NotFoundReferrer(referer, host, site string) string {
	ref := referrerHost(referer)
	switch {
	case ref == "":
		return ""
	case ref == host || ref == site:
		return SelfReferrer
	case ref == SelfReferrer:
		return ""
	}
	return ref
}

// referrerHost returns the lowercased host of a Referer without "www.", or "" when it names
// none.
func referrerHost(referer string) string {
	scheme, rest, ok := strings.Cut(referer, "://")
	if !ok || !validScheme(scheme) {
		return ""
	}
	if end := strings.IndexAny(rest, "/?#\\"); end >= 0 {
		rest = rest[:end]
	}
	if at := strings.LastIndexByte(rest, '@'); at >= 0 {
		rest = rest[at+1:]
	}
	if strings.HasPrefix(rest, "[") {
		end := strings.IndexByte(rest, ']')
		if end < 0 {
			return ""
		}
		rest = rest[1:end]
		if !validHost(rest, true) {
			return ""
		}
	} else {
		if colon := strings.IndexByte(rest, ':'); colon >= 0 {
			rest = rest[:colon]
		}
		rest = strings.TrimSuffix(rest, ".")
		if !validHost(rest, false) {
			return ""
		}
	}
	return strings.TrimPrefix(strings.ToLower(rest), "www.")
}

// PrimaryLanguage returns the primary subtag of the first Accept-Language entry when it
// is two or three ASCII letters, lowercased, else "". The first entry, not the highest
// weighted one, is the contract (§9.2).
func PrimaryLanguage(acceptLanguage string) string {
	first, _, _ := strings.Cut(acceptLanguage, ",")
	first, _, _ = strings.Cut(first, ";")
	first = strings.TrimSpace(first)
	if i := strings.IndexAny(first, "-_"); i >= 0 {
		first = first[:i]
	}
	if len(first) < 2 || len(first) > 3 {
		return ""
	}
	for i := 0; i < len(first); i++ {
		c := first[i] | 0x20
		if c < 'a' || c > 'z' {
			return ""
		}
	}
	return strings.ToLower(first)
}

// NormalizeHost mirrors what Proxy.ServeHTTP does to a Host header before it resolves
// the site: lowercase, port removed, one leading "www." removed.
func NormalizeHost(host string) string {
	host = strings.ToLower(host)
	if strings.IndexByte(host, ':') >= 0 {
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
	}
	return strings.TrimPrefix(host, "www.")
}

func validScheme(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c|0x20 >= 'a' && c|0x20 <= 'z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}

func validHost(s string, ipv6 bool) bool {
	if s == "" || len(s) > maxHostBytes {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9', c == '.':
		case ipv6 && (c == ':' || c|0x20 >= 'a' && c|0x20 <= 'f'):
		case !ipv6 && (c|0x20 >= 'a' && c|0x20 <= 'z' || c == '-' || c == '_'):
		default:
			return false
		}
	}
	return true
}

// SanitizeText is the cleaning every free-text field gets before it is buffered: control
// and format characters removed, invalid UTF-8 replaced, cut to max bytes on a rune
// boundary, surrounding spaces trimmed. Collaborators (GeoIP names) use it on data that
// did not come from the request but still ends up on the wire.
func SanitizeText(s string, max int) string {
	return strings.TrimSpace(cleanText(s, max))
}

// cleanText removes control (Cc) and format (Cf: bidi overrides, zero-width) characters,
// replaces each run of invalid UTF-8 with one U+FFFD and cuts the result to at most max
// bytes on a rune boundary. Printable ASCII within the limit, the common case, is
// returned without allocating.
func cleanText(s string, max int) string {
	if len(s) <= max && printableASCII(s) {
		return s
	}
	var b strings.Builder
	b.Grow(min(len(s), max))
	invalid := false
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if r == utf8.RuneError && size == 1 {
			if invalid {
				continue
			}
			invalid = true
		} else {
			invalid = false
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
				continue
			}
		}
		if b.Len()+utf8.RuneLen(r) > max {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}
