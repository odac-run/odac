package errorpage

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCheckRefusesWhatCannotBeAPage(t *testing.T) {
	for name, c := range map[string]struct {
		src  string
		want error
	}{
		"page":           {"<h1>Çok yakında</h1>", nil},
		"with a BOM":     {"\ufeff<h1>x</h1>", nil},
		"at the limit":   {strings.Repeat("a", MaxPageBytes), nil},
		"past the limit": {strings.Repeat("a", MaxPageBytes+1), ErrTooLarge},
		"empty":          {"", ErrEmpty},
		"blank":          {" \r\n\t", ErrEmpty},
		"only a BOM":     {"\ufeff\n", ErrEmpty},
		"latin-1":        {"<h1>\xe7ok</h1>", ErrNotUTF8},
		"utf-16":         {"<\x00h\x001\x00>\x00", ErrNotUTF8},
		"through JSON":   {"<h1>\uFFFDok</h1>", ErrNotUTF8},
	} {
		if got := Check(c.src); !errors.Is(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func TestReadFileTakesOnlyAUsableRegularFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "page.html")
	for src, ok := range map[string]bool{"<h1>x</h1>": true, "": false, "\xff\xfe": false, strings.Repeat("a", MaxPageBytes+1): false} {
		os.WriteFile(path, []byte(src), 0o600)
		if got, err := ReadFile(path); (err == nil) != ok || (ok && got != src) {
			t.Errorf("%d bytes: %d read, %v", len(src), len(got), err)
		}
	}
	for _, p := range []string{dir, filepath.Join(dir, "missing")} {
		if _, err := ReadFile(p); err == nil {
			t.Errorf("%s was read", p)
		}
	}
}

func TestParseIsLinearInBraces(t *testing.T) {
	for name, src := range map[string]string{
		"far end":  strings.Repeat("{{", MaxPageBytes/2-8) + "}}{{title}}",
		"spaces":   strings.Repeat("{", MaxPageBytes/2) + strings.Repeat(" ", MaxPageBytes/2-16) + "}}{{title}}",
		"no end":   strings.Repeat("{{", MaxPageBytes/2),
		"adjacent": "{{{title}}} {{}} {{{{title}}}} {{x}}",
	} {
		start := time.Now()
		got := Parse(src).Render(Values{Title: "{{title}}"})
		if got != src {
			t.Errorf("%s: the text changed", name)
		}
		if took := time.Since(start); took > time.Second {
			t.Errorf("%s: %v", name, took)
		}
	}
}

func TestReadStoredRefusesASymlink(t *testing.T) {
	dir := t.TempDir()
	path, link := filepath.Join(dir, "page.html"), filepath.Join(dir, "link.html")
	os.WriteFile(path, []byte("secret"), 0o600)
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadStored(path); err != nil || got != "secret" {
		t.Fatalf("%q, %v", got, err)
	}
	if got, err := ReadStored(link); err == nil {
		t.Fatalf("read %q through a symlink", got)
	}
}

func TestCustomPageIsFilledAndEscaped(t *testing.T) {
	page := Parse("<p>{{status}}|{{ title }}|{{message}}|{{domain}}|{{request_id}}|{{other}}</p>")
	rec := write(http.MethodGet, browserAccept, Timeout, Options{Page: page, Domain: `<b>"x"</b>`, RequestID: "id-1"})
	d := definitions[Timeout]
	want := Parse("<p>504|{{title}}|{{message}}|&lt;b&gt;&#34;x&#34;&lt;/b&gt;|id-1|{{other}}</p>").Render(d.values("", ""))
	if got := rec.Body.String(); rec.Code != 504 || got != want {
		t.Fatalf("%d %s\nwant %s", rec.Code, got, want)
	}
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(want)) {
		t.Errorf("Content-Length %s, body %d", got, len(want))
	}
	if rec.Header().Get("Content-Security-Policy") != contentPolicy {
		t.Error("a domain's own page is not held to the content policy")
	}

	// The ID is the client's, and other clients still get the text.
	if got := write(http.MethodGet, browserAccept, Timeout, Options{Page: page, RequestID: "<script>"}).Body.String(); strings.Contains(got, "script") {
		t.Errorf("made up request ID on the page: %s", got)
	}
	if got := write(http.MethodGet, "*/*", Timeout, Options{Page: page}).Body.String(); got != d.title+"\n" {
		t.Errorf("an API client got %q", got)
	}
	if got := write(http.MethodHead, browserAccept, Timeout, Options{Page: page}); got.Body.Len() != 0 {
		t.Error("HEAD got a body")
	}
}
