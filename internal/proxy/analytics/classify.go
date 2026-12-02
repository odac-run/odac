package analytics

import (
	"net/http"
	"strings"
)

// IsPageview applies the pageview definition of the wire contract (§9.1 with the §9.1a
// soft navigation amendment): a GET whose final status is 2xx with a text/html response,
// or a 304 for a document navigation, or a 2xx answer to a soft navigation protocol that
// the response confirms (ODAC ajaxload, Inertia); never a bot, never a prefetch, never a
// fragment request, and only on a site that counts pageviews (enabled). Everything else
// feeds only the health, 404 and bot counters, which this decision never touches.
func IsPageview(r *Record, bot, enabled bool) bool {
	if !enabled || bot || r.Method != http.MethodGet {
		return false
	}
	if r.Signals&(SignalPrefetch|SignalFragment) != 0 {
		return false
	}
	// A soft navigation request is decided by its own protocol alone: an HTML or 304
	// answer to it is not a page the browser shows as a navigation (an Inertia client
	// opens a non-Inertia HTML answer in an error dialog, an ODAC ajaxload without
	// X-Odac-Page falls back to a full load, which is counted on its own).
	if r.Signals&(SignalOdacAjaxload|SignalInertia) != 0 {
		return r.Status >= 200 && r.Status < 300 && softNavigation(r)
	}
	switch {
	case r.Status >= 200 && r.Status < 300:
		return isHTML(r.ContentType)
	case r.Status == http.StatusNotModified:
		return strings.EqualFold(strings.TrimSpace(r.SecFetchDest), "document") ||
			containsFold(r.Accept, "text/html")
	}
	return false
}

// softNavigation reports a soft navigation that the response confirms (§9.1a.2).
func softNavigation(r *Record) bool {
	const odac = SignalOdacAjaxload | SignalOdacPage
	if r.Signals&odac == odac {
		return true
	}
	const inertia = SignalInertia | SignalInertiaResponse
	if r.Signals&inertia == inertia && r.Signals&SignalInertiaPartial == 0 {
		// router.reload() and router.poll() are full visits to window.location.href with
		// the headers of a navigation (inertiajs/inertia v3.11.0, packages/core/src/
		// router.ts doReload; the same in v2.3.29), so a poll every few seconds would
		// count as a page view each time. The one trace of a reload is a Referer naming
		// the URL it asks for (the document's own URL). Without a Referer a reload cannot
		// be told from a navigation, so the request is not counted.
		return refersElsewhere(r.Referer, r.Path, r.RawQuery)
	}
	return false
}

// refersElsewhere reports a Referer that is an absolute URL naming another path or query
// than the request's. path is the request path as net/http decoded it, so the Referer's
// path is compared percent-decoded. It does not allocate.
func refersElsewhere(referer, path, rawQuery string) bool {
	i := strings.Index(referer, "://")
	if i <= 0 {
		return false
	}
	rest := referer[i+3:]
	if j := strings.IndexByte(rest, '#'); j >= 0 {
		rest = rest[:j]
	}
	end := strings.IndexAny(rest, "/?")
	refPath, refQuery := "/", ""
	switch {
	case end < 0:
	case rest[end] == '?':
		refQuery = rest[end+1:]
	default:
		refPath, refQuery, _ = strings.Cut(rest[end:], "?")
	}
	return refQuery != rawQuery || !sameDecodedPath(refPath, path)
}

// sameDecodedPath compares an escaped URL path with a decoded one. A '%' that does not
// start a valid escape is compared as itself.
func sameDecodedPath(escaped, decoded string) bool {
	j := 0
	for i := 0; i < len(escaped); i++ {
		c := escaped[i]
		if c == '%' && i+2 < len(escaped) && isHex(escaped[i+1]) && isHex(escaped[i+2]) {
			c = unhex(escaped[i+1])<<4 | unhex(escaped[i+2])
			i += 2
		}
		if j >= len(decoded) || decoded[j] != c {
			return false
		}
		j++
	}
	return j == len(decoded)
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case '0' <= c && c <= '9':
		return c - '0'
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10
	}
	return c - 'A' + 10
}

// isHTML reports a text/html media type, whatever its parameters and case.
func isHTML(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "text/html")
}

// containsFold is an ASCII case-insensitive strings.Contains for a lowercase needle
// that does not allocate.
func containsFold(s, lowerNeedle string) bool {
	n := len(lowerNeedle)
	for i := 0; i+n <= len(s); i++ {
		match := true
		for j := 0; j < n; j++ {
			c := s[i+j]
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
