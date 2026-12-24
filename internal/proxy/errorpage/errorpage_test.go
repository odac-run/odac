package errorpage

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const browserAccept = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"

func write(method, accept string, kind Kind, opts Options) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://x.test/", nil)
	if accept != "" {
		r.Header.Set("Accept", accept)
	}
	rec := httptest.NewRecorder()
	Write(rec, r, kind, opts)
	return rec
}

func TestEveryKindHasACompletePage(t *testing.T) {
	want := map[Kind]int{
		Unavailable: 503, Timeout: 504, BadGateway: 502, UnknownDomain: 404,
		Blocked: 403, CertificateRequired: 403, RateLimited: 429,
	}
	if len(want) != int(kinds) {
		t.Fatalf("%d kinds tested, %d defined", len(want), kinds)
	}
	for kind, status := range want {
		for _, id := range []string{"", "abc-123"} {
			rec := write(http.MethodGet, browserAccept, kind, Options{RequestID: id})
			body := rec.Body.String()
			d := definitions[kind]
			if rec.Code != status || d.title == "" || d.message == "" {
				t.Fatalf("kind %d: status %d, definition %+v", kind, rec.Code, d)
			}
			if !strings.Contains(body, "<h1>") || !strings.Contains(body, Parse("{{title}}").Render(d.values("", ""))) {
				t.Errorf("kind %d: page without its title", kind)
			}
			if strings.Contains(body, "{{") || strings.Contains(body, "<!--") {
				t.Errorf("kind %d: unrendered template: %s", kind, body)
			}
			if got := strings.Contains(body, "Request ID"); got != (id != "") {
				t.Errorf("kind %d, id %q: request ID shown = %v", kind, id, got)
			}
			if got := strings.Contains(body, "Try again</a>"); got != d.retry {
				t.Errorf("kind %d: retry shown = %v", kind, got)
			}
		}
	}
}

func TestHeadersKeepThePageOutOfCaches(t *testing.T) {
	rec := write(http.MethodGet, browserAccept, Unavailable, Options{})
	for name, want := range map[string]string{
		"Cache-Control": "no-store", "Content-Type": "text/html; charset=utf-8",
		"Retry-After": "10", "Server": "ODAC", "Vary": "Accept", "X-Content-Type-Options": "nosniff",
	} {
		if got := rec.Header().Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Error("page without a content policy")
	}
	if got := write(http.MethodGet, "", RateLimited, Options{RetryAfter: 1500 * time.Millisecond}).Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want the wait rounded up", got)
	}
	if got := write(http.MethodGet, "", Blocked, Options{}).Header().Get("Retry-After"); got != "" {
		t.Errorf("Retry-After = %q on a refusal", got)
	}
}

func TestOnlyANavigationGetsHTML(t *testing.T) {
	for accept, want := range map[string]bool{
		browserAccept: true, "TEXT/HTML": true, "application/json, text/html;q=0.5": true,
		"": false, "*/*": false, "application/json": false, "text/html;q=0, */*": false,
		"text/html; q=0.0": false, "image/avif,image/webp,*/*;q=0.8": false,
	} {
		rec := write(http.MethodGet, accept, Unavailable, Options{})
		if got := strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html"); got != want {
			t.Errorf("Accept %q: html = %v, want %v", accept, got, want)
		}
		if !want && strings.Contains(rec.Body.String(), "<") {
			t.Errorf("Accept %q: markup in a text answer", accept)
		}
	}

	r := httptest.NewRequest(http.MethodGet, "http://x.test/", nil)
	r.Header.Set("Accept", browserAccept)
	r.Header.Set("Upgrade", "websocket")
	if AcceptsHTML(r) {
		t.Error("a WebSocket handshake would get a page")
	}
}

func TestHeadHasTheHeadersOnly(t *testing.T) {
	get := write(http.MethodGet, browserAccept, BadGateway, Options{})
	head := write(http.MethodHead, browserAccept, BadGateway, Options{})
	if head.Body.Len() != 0 || head.Header().Get("Content-Length") != get.Header().Get("Content-Length") {
		t.Fatalf("HEAD: %d bytes, headers %v", head.Body.Len(), head.Header())
	}
}

func TestAForgedRequestIDIsNotShown(t *testing.T) {
	for _, id := range []string{"<script>", "call +1 555", strings.Repeat("a", 65), "a\nb"} {
		if body := write(http.MethodGet, browserAccept, Timeout, Options{RequestID: id}).Body.String(); strings.Contains(body, "Request ID") {
			t.Errorf("request ID %q reached the page", id)
		}
	}
}

func TestTemplate(t *testing.T) {
	v := Values{Domain: "x.test", Message: "m", RequestID: `"><b>`, Status: "503", Title: "a & b"}
	for src, want := range map[string]string{
		"":                          "",
		"plain":                     "plain",
		"{{status}}":                "503",
		"{{domain}}":                "x.test",
		"<{{ title }}|{{message}}>": "<a &amp; b|m>",
		"{{request_id}}":            "&#34;&gt;&lt;b&gt;",
		"a{{x}}b{{status}}c":        "a{{x}}b503c",
		"@media{a{{color:red}}}":    "@media{a{{color:red}}}",
		"{{ {{status}} }}":          "{{ 503 }}",
		"open {{status":             "open {{status",
		"{{{status}}}":              "{503}",
		"{{status}}{{status}}":      "503503",
	} {
		if got := Parse(src).Render(v); got != want {
			t.Errorf("%q rendered %q, want %q", src, got, want)
		}
	}
}

func BenchmarkStaticPage(b *testing.B) {
	r := httptest.NewRequest(http.MethodGet, "http://x.test/", nil)
	r.Header.Set("Accept", browserAccept)
	b.ReportAllocs()
	for b.Loop() {
		Write(httptest.NewRecorder(), r, RateLimited, Options{})
	}
}
