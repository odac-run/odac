package analytics

import (
	"net/http"
	"testing"
)

func TestIsPageview(t *testing.T) {
	page := func(mod func(*Record)) Record {
		r := Record{Method: http.MethodGet, Status: http.StatusOK, ContentType: "text/html; charset=utf-8"}
		if mod != nil {
			mod(&r)
		}
		return r
	}
	cases := []struct {
		name    string
		rec     Record
		bot     bool
		enabled bool
		want    bool
	}{
		{"html 200", page(nil), false, true, true},
		{"html 2xx other than 200", page(func(r *Record) { r.Status = 203 }), false, true, true},
		{"content type case and spacing", page(func(r *Record) { r.ContentType = "  Text/HTML ;charset=UTF-8" }), false, true, true},
		{"bare text/html", page(func(r *Record) { r.ContentType = "text/html" }), false, true, true},
		{"site disabled or paused", page(nil), false, false, false},
		{"bot", page(nil), true, true, false},
		{"HEAD", page(func(r *Record) { r.Method = http.MethodHead }), false, true, false},
		{"POST", page(func(r *Record) { r.Method = http.MethodPost }), false, true, false},
		{"lowercase get is not GET", page(func(r *Record) { r.Method = "get" }), false, true, false},
		{"json", page(func(r *Record) { r.ContentType = "application/json" }), false, true, false},
		{"xhtml is not text/html", page(func(r *Record) { r.ContentType = "application/xhtml+xml" }), false, true, false},
		{"text/html prefix of another type", page(func(r *Record) { r.ContentType = "text/htmlx" }), false, true, false},
		{"no content type", page(func(r *Record) { r.ContentType = "" }), false, true, false},
		{"redirect", page(func(r *Record) { r.Status = http.StatusMovedPermanently }), false, true, false},
		{"not found html", page(func(r *Record) { r.Status = http.StatusNotFound }), false, true, false},
		{"server error html", page(func(r *Record) { r.Status = http.StatusInternalServerError }), false, true, false},
		{"dropped", page(func(r *Record) { r.Status = StatusDropped }), false, true, false},
		{"no response", page(func(r *Record) { r.Status = 0 }), false, true, false},
		{"switching protocols", page(func(r *Record) { r.Status = http.StatusSwitchingProtocols }), false, true, false},
		{"prefetch", page(func(r *Record) { r.Signals = SignalPrefetch }), false, true, false},
		{"fragment", page(func(r *Record) { r.Signals = SignalFragment }), false, true, false},
		{"other signals leave an HTML page alone", page(func(r *Record) { r.Signals = SignalOdacPage | SignalInertiaResponse }), false, true, true},
		{"304 navigation by Sec-Fetch-Dest", page(func(r *Record) {
			r.Status, r.ContentType, r.SecFetchDest = http.StatusNotModified, "", "document"
		}), false, true, true},
		{"304 navigation by Accept", page(func(r *Record) {
			r.Status, r.ContentType, r.Accept = http.StatusNotModified, "", "TEXT/HTML,application/xhtml+xml;q=0.9"
		}), false, true, true},
		{"304 for an image", page(func(r *Record) {
			r.Status, r.SecFetchDest, r.Accept = http.StatusNotModified, "image", "image/avif,image/*"
		}), false, true, false},
		{"304 without hints", page(func(r *Record) { r.Status = http.StatusNotModified }), false, true, false},
		{"304 navigation but prefetch", page(func(r *Record) {
			r.Status, r.SecFetchDest, r.Signals = http.StatusNotModified, "document", SignalPrefetch
		}), false, true, false},
		{"304 navigation by a bot", page(func(r *Record) {
			r.Status, r.SecFetchDest = http.StatusNotModified, "document"
		}), true, true, false},
		{"304 fragment", page(func(r *Record) {
			r.Status, r.SecFetchDest, r.Accept, r.Signals = http.StatusNotModified, "", "text/html", SignalFragment
		}), false, true, false},
		{"304 inertia visit is never counted", page(func(r *Record) {
			r.Status, r.Accept, r.Signals = http.StatusNotModified, "text/html, application/xhtml+xml", SignalInertia
		}), false, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsPageview(&tc.rec, tc.bot, tc.enabled); got != tc.want {
				t.Fatalf("IsPageview = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestContainsFold(t *testing.T) {
	cases := []struct {
		s, needle string
		want      bool
	}{
		{"", "prefetch", false},
		{"prefetch", "prefetch", true},
		{"PREFETCH", "prefetch", true},
		{"x, PreFetch;y", "prefetch", true},
		{"prefetc", "prefetch", false},
		{"pre fetch", "prefetch", false},
	}
	for _, tc := range cases {
		if got := containsFold(tc.s, tc.needle); got != tc.want {
			t.Errorf("containsFold(%q, %q) = %v, want %v", tc.s, tc.needle, got, tc.want)
		}
	}
}
