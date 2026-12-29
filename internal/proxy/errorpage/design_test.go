package errorpage

import (
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// maxPageBytes keeps a page inside the first round trip of a new connection.
const maxPageBytes = 14 << 10

func TestPageIsSelfContainedAndSmall(t *testing.T) {
	for kind := range kinds {
		body := strings.Join(page(kind, strings.Repeat("a", 253), strings.Repeat("a", maxRequestIDLen)), "")
		if len(body) > maxPageBytes {
			t.Errorf("kind %d: %d bytes, limit %d", kind, len(body), maxPageBytes)
		}
		for _, ref := range regexp.MustCompile(`(?:href|src)="([^"]*)"|url\(([^)]*)\)`).FindAllStringSubmatch(body, -1) {
			if target := ref[1] + ref[2]; target != "" && !strings.HasPrefix(target, "data:") {
				t.Errorf("kind %d: loads or links to %s", kind, target)
			}
		}
		if strings.Contains(body, "<script") {
			t.Errorf("kind %d: the content policy blocks scripts", kind)
		}
	}
}

func TestPageNamesTheDomainWhenItKnowsIt(t *testing.T) {
	with := write(http.MethodGet, browserAccept, UnknownDomain, Options{Domain: "shop.example.com"}).Body.String()
	if !strings.Contains(with, `<p class="domain">shop.example.com</p>`) || strings.Contains(with, "Request ID") {
		t.Error("the page does not name the domain alone")
	}
	if strings.Contains(strings.Join(page(UnknownDomain, "", ""), ""), `class="domain"`) {
		t.Error("an empty domain line")
	}
}

// The embedded font has only the characters its comment names. A title outside them
// would mix two typefaces in one line.
func TestTitlesStayInsideTheEmbeddedFont(t *testing.T) {
	for kind, d := range definitions {
		if s := strings.Trim(d.title, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789 '.,-"); s != "" {
			t.Errorf("kind %d: %q is not in the font", kind, s)
		}
	}
}

func TestPageStructureIsAccessible(t *testing.T) {
	for kind, d := range definitions {
		body := strings.Join(page(Kind(kind), "x.test", "abc"), "")
		for part, want := range map[string]int{
			`<html lang="en">`: 1, "<title>": 1, "<main>": 1, "<h1>": 1, "<h2": 0, "<h3": 0,
			`name="viewport"`: 1, "maximum-scale": 0, "user-scalable": 0,
			`<span class="sr">Error </span>` + strconv.Itoa(d.status): 1,
			`role="img" aria-label="ODAC"`:                            1,
			":focus-visible":                                          1,
		} {
			if got := strings.Count(body, part); got != want {
				t.Errorf("kind %d: %q appears %d times, want %d", kind, part, got, want)
			}
		}
	}
	// Motion is opt-in, so nothing moves for a visitor who asked for less of it.
	still, _, found := strings.Cut(defaultHTML, "@media (prefers-reduced-motion:no-preference){")
	if !found || strings.Contains(still, "animation") || strings.Contains(still, "transition") {
		t.Error("motion outside prefers-reduced-motion:no-preference")
	}
}

// TestContrast checks WCAG AA for normal text (4.5:1) in both themes, against every
// stop of the background, since the text moves over it with the window height.
func TestContrast(t *testing.T) {
	light, dark, ok := strings.Cut(defaultHTML, "@media (prefers-color-scheme:dark)")
	if !ok {
		t.Fatal("no dark theme")
	}
	for theme, css := range map[string]string{"light": light, "dark": dark} {
		lum := func(name string) float64 {
			m := regexp.MustCompile(`--` + name + `:#([0-9a-f]{6});`).FindStringSubmatch(css)
			if m == nil {
				t.Fatalf("%s: no --%s", theme, name)
			}
			return luminance(m[1])
		}
		for _, pair := range [][2]string{
			{"text", "bg-top"}, {"text", "bg-mid"}, {"text", "bg-end"},
			{"mute", "bg-top"}, {"mute", "bg-mid"}, {"mute", "bg-end"},
			{"button-text", "button"}, {"button-text", "button-hover"},
		} {
			a, b := lum(pair[0]), lum(pair[1])
			if ratio := (max(a, b) + .05) / (min(a, b) + .05); ratio < 4.5 {
				t.Errorf("%s: %s on %s is %.2f:1", theme, pair[0], pair[1], ratio)
			}
		}
	}
}

func luminance(hex string) float64 {
	rgb, _ := strconv.ParseUint(hex, 16, 32)
	channel := func(shift uint) float64 {
		c := float64(rgb>>shift&0xff) / 255
		if c <= .04045 {
			return c / 12.92
		}
		return math.Pow((c+.055)/1.055, 2.4)
	}
	return .2126*channel(16) + .7152*channel(8) + .0722*channel(0)
}
