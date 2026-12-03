package analytics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"testing"
)

func TestSignalKeysAreCanonical(t *testing.T) {
	for _, k := range []string{
		keySecPurpose, keyPurpose, keyXMoz, keyNextRouterPrefetch, keyHXPreloaded,
		keyHXRequest, keyHXBoosted, keyHXHistoryRestore, keyTurboFrame, keyOdac, keyOdacPage,
		keyInertia, keyInertiaPartialComponent, keyInertiaPartialData, keyInertiaPartialExcept,
	} {
		if c := textproto.CanonicalMIMEHeaderKey(k); c != k {
			t.Errorf("key %q is not canonical (%q)", k, c)
		}
	}
}

// TestSoftNavigationRules runs each §9.1a rule from real header spellings through the
// capture's reduction and IsPageview, positive and negative.
func TestSoftNavigationRules(t *testing.T) {
	type tc struct {
		name    string
		method  string // GET when empty
		status  int    // 200 when zero
		ctype   string
		req     map[string]string
		resp    map[string]string
		referer string
		target  string // /next when empty
		bot     bool
		off     bool
		want    bool
	}
	const (
		html = "text/html; charset=utf-8"
		json = "application/json"
	)
	odacReq := map[string]string{"X-Odac": "ajaxload", "X-Odac-Load": "content", "X-Odac-Skeleton": "main"}
	odacResp := map[string]string{"X-Odac-Page": "docs"}
	inertiaReq := map[string]string{"X-Inertia": "true", "X-Requested-With": "XMLHttpRequest", "X-Inertia-Version": "abc"}
	inertiaResp := map[string]string{"X-Inertia": "true", "Vary": "X-Inertia"}
	merge := func(ms ...map[string]string) map[string]string {
		out := map[string]string{}
		for _, m := range ms {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}
	from := "https://shop.test/previous"
	cases := []tc{
		// Plain §9.1 baseline.
		{name: "html page", ctype: html, want: true},
		{name: "json api", ctype: json},

		// Prefetch markers: never a pageview, whatever else is set.
		{name: "Sec-Purpose prefetch", ctype: html, req: map[string]string{"Sec-Purpose": "prefetch;prerender"}},
		{name: "Purpose prefetch", ctype: html, req: map[string]string{"Purpose": "prefetch"}},
		{name: "Turbo hover prefetch counts by the HTML rule", ctype: html, req: map[string]string{"X-Sec-Purpose": "prefetch"}, want: true},
		{name: "Turbo prefetch answered with an error", status: http.StatusNotFound, ctype: html, req: map[string]string{"X-Sec-Purpose": "prefetch"}},
		{name: "Turbo prefetch of a frame", ctype: html, req: map[string]string{"X-Sec-Purpose": "prefetch", "Turbo-Frame": "list"}},
		{name: "old Firefox X-Moz prefetch", ctype: html, req: map[string]string{"X-Moz": "Prefetch"}},
		{name: "X-Moz other value", ctype: html, req: map[string]string{"X-Moz": "microsummary"}, want: true},
		{name: "Next-Router-Prefetch", ctype: html, req: map[string]string{"RSC": "1", "Next-Router-Prefetch": "1"}},
		{name: "htmx 2 preload", ctype: html, req: map[string]string{"HX-Preloaded": "true"}},
		{name: "unverified X-Purpose preview is not a rule", ctype: html, req: map[string]string{"X-Purpose": "preview"}, want: true},
		{name: "Inertia prefetch counts by the Inertia rule", ctype: json, req: merge(inertiaReq, map[string]string{"Purpose": "prefetch"}), resp: inertiaResp, referer: from, want: true},
		{name: "Inertia prefetch of the current page", ctype: json, req: merge(inertiaReq, map[string]string{"Purpose": "prefetch"}), resp: inertiaResp, referer: "https://shop.test/next"},
		{name: "Inertia prefetch of a partial reload", ctype: json, req: merge(inertiaReq, map[string]string{"Purpose": "prefetch", "X-Inertia-Partial-Data": "users"}), resp: inertiaResp, referer: from},
		{name: "Inertia prefetch without the Inertia answer", ctype: html, req: merge(inertiaReq, map[string]string{"Purpose": "prefetch"}), referer: from},
		{name: "Inertia header with a browser Sec-Purpose prefetch", ctype: json, req: merge(inertiaReq, map[string]string{"Sec-Purpose": "prefetch"}), resp: inertiaResp, referer: from},
		{name: "ODAC ajaxload with a prefetch marker", ctype: json, req: merge(odacReq, map[string]string{"Sec-Purpose": "prefetch"}), resp: odacResp},

		// Fragments.
		{name: "htmx swap", ctype: html, req: map[string]string{"HX-Request": "true", "HX-Target": "list"}},
		{name: "htmx boosted navigation", ctype: html, req: map[string]string{"HX-Request": "true", "HX-Boosted": "true"}, want: true},
		{name: "htmx history restore", ctype: html, req: map[string]string{"HX-Request": "true", "HX-History-Restore-Request": "true"}, want: true},
		{name: "htmx boosted preload", ctype: html, req: map[string]string{"HX-Request": "true", "HX-Boosted": "true", "HX-Preloaded": "true"}},
		{name: "Turbo frame", ctype: html, req: map[string]string{"Turbo-Frame": "messages"}},
		{name: "Turbo Drive visit", ctype: html, req: map[string]string{"Accept": "text/html, application/xhtml+xml"}, want: true},
		{name: "fragment marker on an ODAC navigation", ctype: json, req: merge(odacReq, map[string]string{"Turbo-Frame": "x"}), resp: odacResp},

		// ODAC ajaxload.
		{name: "ODAC navigation", ctype: json, req: odacReq, resp: odacResp, want: true},
		{name: "ODAC navigation to an unnamed page", ctype: json, req: odacReq, resp: map[string]string{"X-Odac-Page": ""}, want: true},
		{name: "ODAC skeleton change", ctype: json, req: odacReq},
		{name: "ODAC ajaxload spoofed without X-Odac-Page", ctype: json, req: odacReq, resp: map[string]string{"X-Odac": "x"}},
		{name: "ODAC ajaxload answered with HTML", ctype: html, req: odacReq},
		{name: "ODAC lazy part", ctype: json, req: map[string]string{"X-Odac": "lazy"}, resp: odacResp},
		{name: "ODAC token refresh", ctype: json, req: map[string]string{"X-Odac": "token"}, resp: odacResp},
		{name: "ODAC value is case sensitive", ctype: json, req: map[string]string{"X-Odac": "AjaxLoad"}, resp: odacResp},
		{name: "X-Odac-Page without the request header", ctype: json, resp: odacResp},
		{name: "ODAC POST", method: http.MethodPost, ctype: json, req: odacReq, resp: odacResp},
		{name: "ODAC redirect", status: http.StatusFound, ctype: json, req: odacReq, resp: odacResp},
		{name: "ODAC not modified", status: http.StatusNotModified, req: odacReq, resp: odacResp},
		{name: "ODAC not found", status: http.StatusNotFound, ctype: json, req: odacReq, resp: odacResp},
		{name: "ODAC by a bot", ctype: json, req: odacReq, resp: odacResp, bot: true},
		{name: "ODAC on a site not counting", ctype: json, req: odacReq, resp: odacResp, off: true},

		// Inertia.
		{name: "Inertia visit", ctype: json, req: inertiaReq, resp: inertiaResp, referer: from, want: true},
		{name: "Inertia visit with a query", ctype: json, req: inertiaReq, resp: inertiaResp, referer: "https://shop.test/next", target: "/next?page=2", want: true},
		{name: "Inertia reload or poll", ctype: json, req: inertiaReq, resp: inertiaResp, referer: "https://shop.test/next"},
		{name: "Inertia reload, escaped referer", ctype: json, req: inertiaReq, resp: inertiaResp, referer: "https://shop.test/caf%C3%A9?q=a%20b", target: "/caf%C3%A9?q=a%20b"},
		{name: "Inertia reload of the root", ctype: json, req: inertiaReq, resp: inertiaResp, referer: "https://shop.test", target: "/"},
		{name: "Inertia without a referer", ctype: json, req: inertiaReq, resp: inertiaResp},
		{name: "Inertia with an unparsable referer", ctype: json, req: inertiaReq, resp: inertiaResp, referer: "/previous"},
		{name: "Inertia partial reload", ctype: json, req: merge(inertiaReq, map[string]string{"X-Inertia-Partial-Component": "Users/Index", "X-Inertia-Partial-Data": "users"}), resp: inertiaResp, referer: from},
		{name: "Inertia partial except", ctype: json, req: merge(inertiaReq, map[string]string{"X-Inertia-Partial-Except": "stats"}), resp: inertiaResp, referer: from},
		{name: "Inertia request answered without X-Inertia", ctype: html, req: inertiaReq, referer: from},
		{name: "X-Inertia response without the request header", ctype: json, resp: inertiaResp, referer: from},
		{name: "Inertia version conflict", status: http.StatusConflict, req: inertiaReq, resp: map[string]string{"X-Inertia-Location": "/next"}, referer: from},
		{name: "Inertia POST", method: http.MethodPost, ctype: json, req: inertiaReq, resp: inertiaResp, referer: from},
		{name: "Inertia by a bot", ctype: json, req: inertiaReq, resp: inertiaResp, referer: from, bot: true},

		// Left out on purpose: Next.js App Router RSC navigations.
		{name: "Next.js RSC navigation is not counted", ctype: "text/x-component", req: map[string]string{"RSC": "1", "Next-Router-State-Tree": "%5B%5D"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(orDefault(c.method, http.MethodGet), "http://shop.test"+orDefault(c.target, "/next"), nil)
			for k, v := range c.req {
				req.Header.Set(k, v)
			}
			if c.referer != "" {
				req.Header.Set("Referer", c.referer)
			}
			capture := NewCapture(1)
			status := c.status
			if status == 0 {
				status = http.StatusOK
			}
			capture.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if c.ctype != "" {
					w.Header().Set("Content-Type", c.ctype)
				}
				for k, v := range c.resp {
					w.Header().Set(k, v)
				}
				w.WriteHeader(status)
				io.WriteString(w, "{}")
			})).ServeHTTP(httptest.NewRecorder(), req)
			rec := nextRecord(t, capture)
			if got := IsPageview(&rec, c.bot, !c.off); got != c.want {
				t.Fatalf("IsPageview = %v, want %v (signals %07b)", got, c.want, rec.Signals)
			}
		})
	}
}

func orDefault(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

func TestRefersElsewhere(t *testing.T) {
	cases := []struct {
		referer, path, query string
		want                 bool
	}{
		{"https://shop.test/a", "/a", "", false},
		{"https://shop.test/a", "/b", "", true},
		{"https://shop.test/a?x=1", "/a", "x=1", false},
		{"https://shop.test/a?x=1", "/a", "x=2", true},
		{"https://shop.test/a", "/a", "x=1", true},
		{"https://shop.test", "/", "", false},
		{"https://shop.test?x=1", "/", "x=1", false},
		{"https://shop.test/", "/a", "", true},
		{"https://shop.test/a#top", "/a", "", false},
		{"https://shop.test/caf%c3%a9", "/café", "", false},
		{"https://shop.test/100%", "/100%", "", false},
		{"https://shop.test/a%2", "/a%2", "", false},
		{"https://shop.test/ab", "/a", "", true},
		{"https://shop.test/a", "/ab", "", true},
		{"", "/a", "", false},
		{"shop.test/a", "/b", "", false},
		{"://x/a", "/b", "", false},
	}
	for _, c := range cases {
		if got := refersElsewhere(c.referer, c.path, c.query); got != c.want {
			t.Errorf("refersElsewhere(%q, %q, %q) = %v, want %v", c.referer, c.path, c.query, got, c.want)
		}
	}
}

func TestSignalsDoNotAllocate(t *testing.T) {
	h := http.Header{
		"Sec-Purpose": {"prefetch"}, "Hx-Request": {"true"}, "X-Odac": {"ajaxload"}, "X-Inertia": {"true"},
		"X-Inertia-Partial-Data": {"a"},
	}
	resp := http.Header{"X-Odac-Page": {""}, "X-Inertia": {"true"}}
	rec := Record{Method: http.MethodGet, Status: http.StatusOK, Referer: "https://shop.test/a%20b?x=1", Path: "/c", RawQuery: "x=1"}
	if n := testing.AllocsPerRun(100, func() {
		rec.Signals = responseSignals(requestSignals(h), resp)
		IsPageview(&rec, false, true)
		refersElsewhere(rec.Referer, rec.Path, rec.RawQuery)
	}); n != 0 {
		t.Fatalf("%v allocations", n)
	}
}
