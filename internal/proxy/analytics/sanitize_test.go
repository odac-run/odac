package analytics

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

func TestSanitizePath(t *testing.T) {
	long := "/" + strings.Repeat("x", 600)
	// 511 ASCII bytes then a 3 byte rune: the rune would cross the limit.
	straddle := "/" + strings.Repeat("a", 510) + "€"
	cases := []struct {
		name, in, want string
	}{
		{"plain", "/blog/x", "/blog/x"},
		{"empty", "", "/"},
		{"only controls", "\x00\x1f\x7f", "/"},
		{"controls removed", "/a\r\nb\tc\x00d\u0085e", "/abcde"},
		{"format characters removed", "/a\u202eb\u200bc\u200dd\u2066e\ufefff\u00adg", "/abcdefg"},
		{"only format characters", "\u202e\u200b", "/"},
		{"leading slash added", "*", "/*"},
		{"leading slash after stripping", "\u200b/x", "/x"},
		{"leading slash added to relative", "a/b", "/a/b"},
		{"unicode kept", "/café/日本", "/café/日本"},
		{"space kept", "/a b", "/a b"},
		{"literal percent not decoded again", "/a%41", "/a%41"},
		{"invalid utf-8 run replaced once", "/a\xff\xfe\xfdb", "/a\uFFFDb"},
		{"truncated", long, long[:MaxPathBytes]},
		{"truncated on a rune boundary", straddle, straddle[:511]},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizePath(tc.in); got != tc.want {
				t.Fatalf("SanitizePath(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSanitizePathMasksSecrets(t *testing.T) {
	hex64 := strings.Repeat("0123456789abcdef", 4)
	jwt := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIiwiaWF0IjoxNTE2MjM5MDIyfQ.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
	// A secret that crosses the byte limit is masked whole, never cut and kept.
	pad := "/" + strings.Repeat("x", 490)
	cases := []struct {
		name, in, want string
	}{
		// (a) hex digits and dashes, 16+ hex digits.
		{"hex webhook token", "/api/webhook/" + hex64, "/api/webhook/:id"},
		{"uppercase hex", "/k/0123456789ABCDEF", "/k/:id"},
		{"16 hex digits", "/k/0123456789abcdef", "/k/:id"},
		{"15 hex digits kept", "/k/0123456789abcde", "/k/0123456789abcde"},
		{"uuid", "/orders/550e8400-e29b-41d4-a716-446655440000/edit", "/orders/:id/edit"},
		{"long numeric id", "/status/1460323737035677698", "/status/:id"},
		{"date kept", "/archive/2024-12-01", "/archive/2024-12-01"},
		{"dashes do not count", "/k/0123-4567-89ab-cde", "/k/0123-4567-89ab-cde"},
		// (b) 24+ bytes of [A-Za-z0-9_-] mixing letters and digits, not a slug.
		{"api key", "/hook/sk_live_51HqLyjWDarjtT1zdp7dcXpB2", "/hook/:id"},
		{"github token", "/t/ghp_R2d2C3poX9yZ8wV7uT6sR5qP4oN3mL2kJ1", "/t/:id"},
		{"base64url with separators", "/reset/aB3x-Y9k2Lm_Np7Q-rS4tU1v", "/reset/:id"},
		{"base64url 43", "/s/q3Zr7v-K9mWpX2Lc_8TfYbN4hJ6dGs1eAuVo0iR5kQw", "/s/:id"},
		{"slug kept", "/blog/2024-annual-report-final", "/blog/2024-annual-report-final"},
		{"long slug kept", "/blog/how-to-install-docker-on-ubuntu-22-04", "/blog/how-to-install-docker-on-ubuntu-22-04"},
		{"product slug kept", "/p/iphone15-pro-max-256gb-blue-edition", "/p/iphone15-pro-max-256gb-blue-edition"},
		{"short mixed kept", "/products/abc123", "/products/abc123"},
		{"letters only kept", "/docs/getting_started_with_the_dashboard", "/docs/getting_started_with_the_dashboard"},
		{"23 bytes kept", "/k/a1b2c3d4e5f6g7h8i9j0k1z", "/k/a1b2c3d4e5f6g7h8i9j0k1z"},
		// (c) JWT.
		{"jwt", "/auth/" + jwt + "/done", "/auth/:id/done"},
		{"unsigned jwt", "/a/eyJhbGciOiJub25lIn0.eyJzdWIiOiIxIn0.", "/a/:id"},
		{"asset with dots kept", "/js/jquery.min.js", "/js/jquery.min.js"},
		{"versioned asset kept", "/static/main.0a1b2c3d.chunk", "/static/main.0a1b2c3d.chunk"},
		{"hex file name kept", "/f/" + hex64 + ".json", "/f/" + hex64 + ".json"},
		// Shape of the path.
		{"several secrets", "/" + hex64 + "/x/" + hex64, "/:id/x/:id"},
		{"trailing slash", "/api/webhook/" + hex64 + "/", "/api/webhook/:id/"},
		{"empty segments kept", "//" + hex64 + "//", "//:id//"},
		{"no leading slash", hex64, "/:id"},
		{"unicode around", "/café/" + hex64 + "/日本", "/café/:id/日本"},
		{"unicode inside kept", "/k/0123456789abcdefé", "/k/0123456789abcdefé"},
		{"format character inside removed first", "/k/0123456789\u200babcdef", "/k/:id"},
		{"masked before the cut", pad + "/" + hex64, pad + "/:id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizePath(tc.in); got != tc.want {
				t.Fatalf("SanitizePath(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSanitizePathDoesNotAllocateWithoutSecrets(t *testing.T) {
	for _, path := range []string{"/blog/2024-annual-report-final", "/" + strings.Repeat("abcdefgh/", 80)} {
		if n := testing.AllocsPerRun(100, func() { _ = SanitizePath(path) }); n != 0 {
			t.Fatalf("%v allocations for %q", n, path)
		}
	}
}

func TestSanitizePathDoesNotAllocateForCleanPaths(t *testing.T) {
	path := "/blog/2026/12/http-analytics"
	if n := testing.AllocsPerRun(100, func() { _ = SanitizePath(path) }); n != 0 {
		t.Fatalf("%v allocations for a clean path", n)
	}
}

func TestParseUTM(t *testing.T) {
	cases := []struct {
		name, in string
		want     UTM
	}{
		{"empty", "", UTM{}},
		{"all five", "utm_source=news&utm_medium=email&utm_campaign=launch&utm_term=go&utm_content=hero",
			UTM{"news", "email", "launch", "go", "hero"}},
		{"everything else dropped", "email=a%40b.c&token=secret&utm_source=x&session=1", UTM{Source: "x"}},
		{"unescaped", "utm_campaign=black+friday%202026", UTM{Campaign: "black friday 2026"}},
		{"encoded key", "utm%5Fsource=hn", UTM{Source: "hn"}},
		{"first non-empty wins", "utm_source=&utm_source=a&utm_source=b", UTM{Source: "a"}},
		{"ref stands in", "ref=producthunt", UTM{Source: "producthunt"}},
		{"source stands in", "source=twitter", UTM{Source: "twitter"}},
		{"ref beats source", "source=twitter&ref=hn", UTM{Source: "hn"}},
		{"utm_source beats ref", "ref=hn&utm_source=news", UTM{Source: "news"}},
		{"keys are exact", "UTM_SOURCE=x&utm_sourcex=y&xutm_source=z", UTM{}},
		{"bad escape dropped", "utm_source=%zz&utm_medium=ok", UTM{Medium: "ok"}},
		{"no value", "utm_source&utm_medium=", UTM{}},
		{"semicolon is not a separator", "utm_source=a;utm_medium=b", UTM{Source: "a;utm_medium=b"}},
		{"controls and spaces trimmed", "utm_source=%20%0Ahi%00%20", UTM{Source: "hi"}},
		{"format characters removed", "utm_campaign=sp%E2%80%AEring%E2%80%8B", UTM{Campaign: "spring"}},
		{"long value cut", "utm_term=" + strings.Repeat("x", 300), UTM{Term: strings.Repeat("x", MaxUTMBytes)}},
		{"invalid utf-8 replaced", "utm_source=%FF%FEa", UTM{Source: "\uFFFDa"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseUTM(tc.in); got != tc.want {
				t.Fatalf("ParseUTM(%q) = %+v, want %+v", tc.in, got, tc.want)
			}
		})
	}
}

func TestSanitizeReferrer(t *testing.T) {
	cases := []struct {
		name, referer, want string
	}{
		{"host only", "https://news.ycombinator.com/item?id=1", "news.ycombinator.com"},
		{"lowercased and www stripped", "https://WWW.Google.COM/search?q=x", "google.com"},
		{"port removed", "http://example.org:8080/a", "example.org"},
		{"userinfo removed", "https://user:pass@evil.test@example.org/", "example.org"},
		{"fragment and query", "https://a.test#x", "a.test"},
		{"backslash ends the host", `https://a.test\b.test/`, "a.test"},
		{"trailing dot", "https://a.test./", "a.test"},
		{"app scheme", "android-app://com.google.android.gm/", "com.google.android.gm"},
		{"ipv4", "http://192.0.2.1:80/", "192.0.2.1"},
		{"ipv6", "http://[2001:DB8::1]:8080/", "2001:db8::1"},
		{"ipv6 with zone", "http://[fe80::1%25eth0]/", ""},
		{"unclosed bracket", "http://[::1/", ""},
		{"same host", "https://www.mysite.test/other", ""},
		{"same site key", "https://example.test/", ""},
		{"relative", "/just/a/path", ""},
		{"no scheme", "example.org/a", ""},
		{"empty host", "https:///path", ""},
		{"bad scheme", "1http://a.test/", ""},
		{"non ascii host", "https://bücher.test/", ""},
		{"space in host", "https://a b.test/", ""},
		{"bidi override in host", "https://a\u202eb.test/", ""},
		{"zero width in host", "https://ex\u200bample.org/", ""},
		{"empty", "", ""},
		{"too long", "https://" + strings.Repeat("a", 254) + "/", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizeReferrer(tc.referer, "mysite.test", "example.test"); got != tc.want {
				t.Fatalf("SanitizeReferrer(%q) = %q, want %q", tc.referer, got, tc.want)
			}
		})
	}
}

func TestNotFoundReferrer(t *testing.T) {
	cases := []struct {
		name, referer, want string
	}{
		{"foreign host", "https://news.example.org/post?id=1", "news.example.org"},
		{"same host is self", "https://www.mysite.test/other", SelfReferrer},
		{"same site key is self", "https://example.test/", SelfReferrer},
		{"none", "", ""},
		{"malformed", "/just/a/path", ""},
		{"a host named self stays ambiguous-free", "http://self/", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NotFoundReferrer(tc.referer, "mysite.test", "example.test"); got != tc.want {
				t.Fatalf("NotFoundReferrer(%q) = %q, want %q", tc.referer, got, tc.want)
			}
		})
	}
}

func TestPrimaryLanguage(t *testing.T) {
	cases := map[string]string{
		"tr-TR,tr;q=0.9,en-US;q=0.8": "tr",
		"EN":                         "en",
		"en_GB":                      "en",
		"fil-PH":                     "fil",
		"  de ; q=1":                 "de",
		"de;q=0.1, en;q=1":           "de",
		"*":                          "",
		"":                           "",
		"e":                          "",
		"engl":                       "",
		"e1":                         "",
		"zh-Hant-TW":                 "zh",
		"\xff\xfe":                   "",
		"x-klingon":                  "",
	}
	for in, want := range cases {
		if got := PrimaryLanguage(in); got != want {
			t.Errorf("PrimaryLanguage(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeHost(t *testing.T) {
	cases := map[string]string{
		"Example.COM":      "example.com",
		"www.example.com":  "example.com",
		"WWW.a.test:8443":  "a.test",
		"www.www.a.test":   "www.a.test",
		"[2001:db8::1]:80": "2001:db8::1",
		"[2001:db8::1]":    "[2001:db8::1]",
		"":                 "",
	}
	for in, want := range cases {
		if got := NormalizeHost(in); got != want {
			t.Errorf("NormalizeHost(%q) = %q, want %q", in, got, want)
		}
	}
}

// checkClean is what every stored string must satisfy, whatever came in.
func checkClean(t *testing.T, label, s string, max int) {
	t.Helper()
	if len(s) > max {
		t.Fatalf("%s: %d bytes, limit %d", label, len(s), max)
	}
	if !utf8.ValidString(s) {
		t.Fatalf("%s: invalid UTF-8 %q", label, s)
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			t.Fatalf("%s: control or format character %U in %q", label, r, s)
		}
	}
}

func FuzzSanitizePath(f *testing.F) {
	for _, s := range []string{"", "/", "/a\x00b", "/caf\xc3\xa9", "\xff\xfe", strings.Repeat("€", 200), "*", "/a\u202eb\u200b",
		"/api/webhook/" + strings.Repeat("0123456789abcdef", 4), "/o/550e8400-e29b-41d4-a716-446655440000/",
		"/t/ghp_R2d2C3poX9yZ8wV7uT6sR5qP4oN3mL2kJ1", "/a/eyJhbGciOiJub25lIn0.eyJzdWIiOiIxIn0.", "/blog/2024-annual-report-final",
		"/k/0123456789\u200babcdef", "/" + strings.Repeat("x", 500) + "/" + strings.Repeat("ab12", 10)} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out := SanitizePath(in)
		if out == "" || out[0] != '/' {
			t.Fatalf("path %q does not start with /", out)
		}
		checkClean(t, "path", out, MaxPathBytes)
		// The last segment may be the cut end of a longer one, so only whole segments
		// are checked.
		segs := strings.Split(out, "/")
		for _, seg := range segs[:len(segs)-1] {
			if secretSegment(seg) {
				t.Fatalf("segment %q of %q left unmasked", seg, out)
			}
		}
		if len(in) < MaxPathBytes/3 && secretSegment(segs[len(segs)-1]) {
			t.Fatalf("last segment of %q left unmasked", out)
		}
	})
}

func FuzzParseUTM(f *testing.F) {
	for _, s := range []string{"", "utm_source=a&ref=b", "utm%5Fsource=%FF", "a=%", "&&==&", "source=%00x"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		u := ParseUTM(in)
		for _, v := range []string{u.Source, u.Medium, u.Campaign, u.Term, u.Content} {
			checkClean(t, "utm", v, MaxUTMBytes)
			if v != strings.TrimSpace(v) {
				t.Fatalf("untrimmed value %q", v)
			}
		}
	})
}

func FuzzSanitizeReferrer(f *testing.F) {
	for _, s := range []string{"", "https://a.test/x", "http://[::1]:80/", "a://@:", "x://[", "https://WWW.B.test."} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out := SanitizeReferrer(in, "self.test", "site.test")
		if len(out) > maxHostBytes {
			t.Fatalf("referrer of %d bytes", len(out))
		}
		if out == "self.test" || out == "site.test" {
			t.Fatalf("same-site referrer %q kept", out)
		}
		for i := 0; i < len(out); i++ {
			c := out[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_' || c == ':') {
				t.Fatalf("referrer %q holds %q", out, c)
			}
		}
	})
}

func FuzzPrimaryLanguage(f *testing.F) {
	for _, s := range []string{"", "en-US,en;q=0.9", "\xff", "abc-", ",,,"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out := PrimaryLanguage(in)
		if out == "" {
			return
		}
		if len(out) < 2 || len(out) > 3 {
			t.Fatalf("language %q", out)
		}
		for i := 0; i < len(out); i++ {
			if out[i] < 'a' || out[i] > 'z' {
				t.Fatalf("language %q", out)
			}
		}
	})
}

func FuzzNormalizeHost(f *testing.F) {
	for _, s := range []string{"", "a.test:1", "[::1]", "www.", ":::"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		_ = NormalizeHost(in)
	})
}

// BenchmarkSanitizePath covers the common clean path, a long clean path past the limit,
// a path with a secret segment and a path that needs cleaning.
func BenchmarkSanitizePath(b *testing.B) {
	cases := []struct{ name, path string }{
		{"clean", "/blog/2024-annual-report-final"},
		{"long", "/" + strings.Repeat("abcdefgh/", 80)},
		{"secret", "/api/webhook/" + strings.Repeat("0123456789abcdef", 4)},
		{"dirty", "/café/a​b/" + strings.Repeat("x", 40)},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = SanitizePath(c.path)
			}
		})
	}
}
