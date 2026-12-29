package main

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"odac/internal/apiproto"
	"odac/internal/lang"
	"odac/internal/proxy/errorpage"
)

func TestErrorPageCommands(t *testing.T) {
	reqs := make(chan apiproto.Request, 1)
	reply := `{"id":"e","result":true,"message":"done"}`
	addr := fakeServer(t, func(req apiproto.Request, conn net.Conn) {
		reqs <- req
		conn.Write([]byte(reply))
	})
	a, out, errOut := testApp(t, addr)
	file := filepath.Join(t.TempDir(), "page.html")
	os.WriteFile(file, []byte("<h1>ç</h1>"), 0o600)

	run := func(want string, args ...string) {
		t.Helper()
		out.Reset()
		if code := a.dispatch(append([]string{"domain", "error-page"}, args...)); code != 0 {
			t.Fatalf("%v: exit %d: %s", args, code, errOut)
		}
		req := <-reqs
		got, _ := json.Marshal(append([]any{req.Action}, req.Data...))
		var wantList any
		json.Unmarshal([]byte(want), &wantList)
		norm, _ := json.Marshal(wantList)
		if string(got) != string(norm) {
			t.Fatalf("%v sent %s, want %s", args, got, norm)
		}
	}
	run(`["domain.errorpage.set","x.com","<h1>ç</h1>"]`, "set", "-d", "x.com", "--file", file)
	run(`["domain.errorpage.reset","x.com"]`, "reset", "--domain", "x.com")
	run(`["domain.errorpage.show","x.com"]`, "show", "-d", "x.com")
	if !strings.Contains(out.String(), "done") {
		t.Fatalf("default page: %q", out)
	}
	reply = `{"id":"e","result":true,"message":"custom","data":{"domain":"x.com","html":"<p>\"a\"</p>"}}`
	run(`["domain.errorpage.show","x.com"]`, "show", "-d", "x.com")
	if got := out.String(); !strings.Contains(got, `<p>"a"</p>`) || strings.Contains(got, "custom") {
		t.Fatalf("show printed %q", got)
	}
}

func TestErrorPageSetRefusesAFileBeforeSendingIt(t *testing.T) {
	addr := fakeServer(t, func(apiproto.Request, net.Conn) { t.Error("a refused file reached the server") })
	a, _, errOut := testApp(t, addr)
	dir := t.TempDir()
	for name, c := range map[string][2]string{
		"empty":  {"", "the page is empty"},
		"binary": {"\xff\xfe", "not UTF-8"},
		"large":  {strings.Repeat("a", errorpage.MaxPageBytes+1), "larger than 256 KB"},
	} {
		file := filepath.Join(dir, name)
		os.WriteFile(file, []byte(c[0]), 0o600)
		errOut.Reset()
		if code := a.dispatch([]string{"domain", "error-page", "set", "-d", "x.com", "--file", file}); code != 1 || !strings.Contains(errOut.String(), c[1]) {
			t.Errorf("%s: exit %d, %q", name, code, errOut)
		}
	}
	if code := a.dispatch([]string{"domain", "error-page", "set", "-d", "x.com", "--file", dir + "/missing"}); code != 1 {
		t.Errorf("missing file: exit %d", code)
	}
}

// The reasons are looked up by their English text, so a reworded one loses its
// translations silently.
func TestErrorPageReasonsAreTranslated(t *testing.T) {
	lang.SetLocale("tr-TR")
	defer lang.SetLocale("en-US")
	for _, err := range []error{errorpage.ErrEmpty, errorpage.ErrNotUTF8, errorpage.ErrTooLarge} {
		if __(err.Error()) == err.Error() {
			t.Errorf("%q has no translation", err)
		}
	}
}
