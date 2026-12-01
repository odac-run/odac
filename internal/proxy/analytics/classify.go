package analytics

import (
	"net/http"
	"strings"
)

// IsPageview applies the pageview definition of the wire contract (§9.1): a GET whose
// final status is 2xx with a text/html response, or a 304 for a document navigation;
// never a bot, never a prefetch, and only on a site that counts pageviews (enabled).
// Everything else feeds only the health, 404 and bot counters.
func IsPageview(r *Record, bot, enabled bool) bool {
	if !enabled || bot || r.Method != http.MethodGet {
		return false
	}
	if containsFold(r.SecPurpose, "prefetch") || containsFold(r.Purpose, "prefetch") {
		return false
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
