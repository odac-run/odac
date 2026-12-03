package analytics

import "net/http"

// Signals is what the capture keeps of the request and response headers that decide a
// soft navigation, a fragment or a prefetch (§9.1a). The headers are reduced to bits on
// the request goroutine so a Record holds no header strings beyond the ones it already
// had and the capture still allocates nothing but its writer.
//
// Every header name and value below was read in the library's own source, at the
// version noted next to it. A rule is added only after that check: a header taken
// from memory or a blog is how a wrong rule inflates or hides a customer's traffic.
type Signals uint16

const (
	// SignalPrefetch marks a request made ahead of a navigation that may never happen.
	// Never a pageview, whatever it returns.
	SignalPrefetch Signals = 1 << iota
	// SignalFragment marks a request for part of a page (an htmx swap, a Turbo frame).
	// Never a pageview, even as a 2xx text/html answer.
	SignalFragment
	// SignalOdacAjaxload marks an ODAC framework navigation request (X-Odac: ajaxload).
	SignalOdacAjaxload
	// SignalOdacPage marks a response carrying X-Odac-Page, which the ODAC framework
	// sends only for a rendered navigation the browser applies in place.
	SignalOdacPage
	// SignalInertia marks an Inertia request (X-Inertia).
	SignalInertia
	// SignalInertiaResponse marks a response carrying X-Inertia, the page object answer.
	SignalInertiaResponse
	// SignalInertiaPartial marks an Inertia partial reload, which refreshes props of the
	// page already shown.
	SignalInertiaPartial
)

// Canonical header keys, so a lookup is one map access without canonicalizing again.
// TestSignalKeysAreCanonical pins them.
const (
	// Prefetch markers: requests that fire without a click (page load, viewport) or
	// whose response a click never uses, so counting them would count every link.
	//
	// Sec-Purpose: prefetch, Chromium (third_party/blink/public/common/navigation/
	// preloading_headers.h at e255065e828c: "prefetch", "prefetch;prerender", ...) and
	// Firefox since 115 (gecko-dev uriloader/prefetch/nsPrefetchService.cpp, Bug 1836328).
	keySecPurpose = "Sec-Purpose"
	// Purpose: prefetch, Chromium's legacy header (already in §9.1). Inertia sends it
	// too, but its prefetch is excluded only without X-Inertia: see requestSignals.
	keyPurpose = "Purpose"
	// X-Moz: prefetch, Firefox before 115 (gecko-dev 5e31225558e0, uriloader/prefetch/
	// nsPrefetchService.cpp; replaced by Sec-Purpose in 3269fe43a826).
	keyXMoz = "X-Moz"
	// Next-Router-Prefetch: 1|2|3, Next.js App Router prefetches (vercel/next.js v16.4.6,
	// packages/next/src/client/components/app-router-headers.ts).
	keyNextRouterPrefetch = "Next-Router-Prefetch"
	// HX-Preloaded: true, the htmx 2 preload extension (bigskysoftware/htmx-extensions
	// 135823253877, src/preload/preload.js, default trigger mousedown). It throws the
	// response away (processResponse) and the click sends its own request, which the
	// browser may answer from its HTTP cache, so counting the preload would count a click
	// twice. htmx 4's hx-preload sends no marker and its prefetch is the request the
	// click uses, so it counts once.
	keyHXPreloaded = "Hx-Preloaded"
	//
	// Deliberately not a marker (§9.1a, overcount over undercount): Turbo 8 sends
	// X-Sec-Purpose: prefetch (hotwired/turbo v8.0.23) on its hover prefetch
	// (src/observers/link_prefetch_observer.js, after 100 ms of hover), and a click on
	// that link uses the prefetched response without a request of its own
	// (#tryToUsePrefetchedRequest). Excluding it lost most desktop Turbo visits; counting
	// it also counts a hover that is not clicked. data-turbo-preload (src/core/drive/
	// preloader.js, on page load) sends the same header but only fills the snapshot cache:
	// the visit still sends its own request (src/core/drive/visit.js issueRequest), so a
	// preloaded link that is clicked counts twice. No header tells the two apart.

	// Fragment markers.
	//
	// htmx sends HX-Request: true on every request and HX-Boosted: true only for a
	// boosted link or form, which swaps the whole body as a navigation (bigskysoftware/
	// htmx v2.0.11 getHeaders and v4.0.2 __createCoreHeaders, src/htmx.js). A history
	// restore after a cache miss (HX-History-Restore-Request: true, same files) fetches
	// the full page for a back navigation, so it is not a fragment either.
	keyHXRequest        = "Hx-Request"
	keyHXBoosted        = "Hx-Boosted"
	keyHXHistoryRestore = "Hx-History-Restore-Request"
	// Turbo-Frame: <frame id>, every request a <turbo-frame> makes (hotwired/turbo
	// v8.0.23, src/core/frames/frame_controller.js prepareRequest). Turbo Drive's own
	// page visits carry no such header and answer text/html, so §9.1 counts them.
	keyTurboFrame = "Turbo-Frame"

	// ODAC framework (odac.js v1.8.6 with FW3): client/odac.js sends X-Odac: ajaxload for
	// Odac.load navigations (X-Odac: lazy and X-Odac: token are not navigations), and
	// src/View.js sets X-Odac-Page (possibly empty) only on a rendered navigation, never
	// on a skeleton change, which the browser follows with a full load.
	keyOdac        = "X-Odac"
	keyOdacPage    = "X-Odac-Page"
	odacNavigation = "ajaxload"

	// Inertia (inertiajs/inertia v3.11.0 packages/core/src/request.ts and
	// requestParams.ts, same names in v2.3.29 and v1.3.0): every visit sends X-Inertia,
	// a partial reload (only, except, reset) adds X-Inertia-Partial-Component and the
	// Data or Except list. The server answers a page object with X-Inertia: true
	// (inertia-laravel v3.8.0 src/Response.php), which the client requires
	// (packages/core/src/response.ts isInertiaResponse).
	keyInertia                 = "X-Inertia"
	keyInertiaPartialComponent = "X-Inertia-Partial-Component"
	keyInertiaPartialData      = "X-Inertia-Partial-Data"
	keyInertiaPartialExcept    = "X-Inertia-Partial-Except"
)

// requestSignals reduces the request headers to Signals. It runs on the request goroutine
// for every request: map lookups only, no allocation.
func requestSignals(h http.Header) Signals {
	var s Signals
	inertia := has(h, keyInertia)
	// An Inertia prefetch (Purpose: prefetch with X-Inertia; inertiajs/inertia v3.11.0
	// packages/core/src/router.ts) is the response a click on the link uses without a
	// request of its own (prefetched.ts get/use, called from router.ts sendRequest), so
	// it is a navigation by the Inertia rule. Link triggers: prefetch (true) is 'hover',
	// also 'mount' and 'click' (packages/vue3/src/link.ts, packages/react/src/Link.ts).
	if containsFold(first(h, keySecPurpose), "prefetch") ||
		!inertia && containsFold(first(h, keyPurpose), "prefetch") ||
		containsFold(first(h, keyXMoz), "prefetch") ||
		has(h, keyNextRouterPrefetch) || has(h, keyHXPreloaded) {
		s |= SignalPrefetch
	}
	if has(h, keyHXRequest) && !has(h, keyHXBoosted) && !has(h, keyHXHistoryRestore) ||
		has(h, keyTurboFrame) {
		s |= SignalFragment
	}
	if first(h, keyOdac) == odacNavigation {
		s |= SignalOdacAjaxload
	}
	if inertia {
		s |= SignalInertia
		if has(h, keyInertiaPartialComponent) || has(h, keyInertiaPartialData) || has(h, keyInertiaPartialExcept) {
			s |= SignalInertiaPartial
		}
	}
	return s
}

// responseSignals adds what the response headers confirm. It looks only for the answer
// the request asked for, so an ordinary request pays nothing here.
func responseSignals(s Signals, h http.Header) Signals {
	if s&SignalOdacAjaxload != 0 && has(h, keyOdacPage) {
		s |= SignalOdacPage
	}
	if s&SignalInertia != 0 && has(h, keyInertia) {
		s |= SignalInertiaResponse
	}
	return s
}

// has reports a header that is present, even with an empty value: X-Odac-Page is empty
// on a page without a name, and presence is the signal.
func has(h http.Header, key string) bool {
	_, ok := h[key]
	return ok
}
