package proxy

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"odac/internal/mtls"
	"odac/internal/proxy/config"
	"odac/internal/proxy/errorpage"
)

const ownPage = "<h1>own {{status}} {{domain}}</h1>"

func pageFile(t *testing.T, src string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "page.html")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func errorPageProxy(t *testing.T, domains map[string]config.Website) *Proxy {
	t.Helper()
	p := NewProxy()
	t.Cleanup(p.Cache().Stop)
	p.UpdateConfig(domains, nil, nil, nil)
	return p
}

func browse(h http.Handler, host string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "http://placeholder.test/", nil)
	r.Host = host
	r.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func TestOwnPageCoversTheDomainAndItsSubdomains(t *testing.T) {
	p := errorPageProxy(t, map[string]config.Website{
		"x.test":      {Domain: "x.test", Offline: true, Subdomains: []string{"www", "shop"}, ErrorPage: pageFile(t, ownPage)},
		"other.test":  {Domain: "other.test", Offline: true},
		"own.x.test":  {Domain: "own.x.test", Offline: true},
		"*.wild.test": {Domain: "*.wild.test", Offline: true, ErrorPage: pageFile(t, ownPage)},
	})
	for host, want := range map[string]string{
		"x.test":       "own 503 x.test<",
		"X.test:80":    "own 503 x.test<",
		"www.x.test":   "own 503 x.test<",
		"shop.x.test":  "own 503 shop.x.test<",
		"a.b.x.test":   "own 503 a.b.x.test<",
		"<i>.x.test":   "own 503 x.test<", // made up by the client, so the record's name stands in
		"a.wild.test":  "own 503 a.wild.test<",
		"other.test":   "temporarily unavailable",
		"own.x.test":   "temporarily unavailable", // a record of its own
		"unknown.test": "There is no site",
	} {
		if body := browse(p, host).Body.String(); !strings.Contains(body, want) {
			t.Errorf("%s: %.200s", host, body)
		}
	}
}

func TestOwnPageAnswersAFailedForward(t *testing.T) {
	backend := httptest.NewServer(http.NotFoundHandler())
	port := backend.Listener.Addr().(*net.TCPAddr).Port
	p := errorPageProxy(t, map[string]config.Website{"x.test": {Domain: "x.test", Port: port, ErrorPage: pageFile(t, "own {{status}} {{domain}} [{{request_id}}]")}})

	// What the app answers itself stays as it is.
	if rec := browse(p, "a.x.test"); rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "own") {
		t.Fatalf("the app's own 404: %d %s", rec.Code, rec.Body)
	}
	backend.Close()
	body := browse(p, "a.x.test").Body.String()
	if !strings.HasPrefix(body, "own 503 a.x.test [") || strings.Contains(body, "[]") {
		t.Fatalf("app down: %s", body)
	}
}

func TestDamagedPageFallsBackToTheDefault(t *testing.T) {
	path := pageFile(t, ownPage)
	domains := map[string]config.Website{"x.test": {Domain: "x.test", Offline: true, ErrorPage: path}}
	p := errorPageProxy(t, domains)
	body := func() string { return browse(p, "x.test").Body.String() }
	if !strings.Contains(body(), "own 503") {
		t.Fatalf("own page missing: %.200s", body())
	}

	// A request never reads the disk: without a push the file may even be gone.
	os.Remove(path)
	if !strings.Contains(body(), "own 503") {
		t.Fatal("a request read the file")
	}

	push := func() { p.UpdateConfig(domains, nil, nil, nil) }
	for name, damage := range map[string]func(){
		"missing":   func() {},
		"empty":     func() { os.WriteFile(path, nil, 0o600) },
		"binary":    func() { os.WriteFile(path, []byte("\xff\xfe\x00"), 0o600) },
		"too large": func() { os.WriteFile(path, make([]byte, errorpage.MaxPageBytes+1), 0o600) },
		"directory": func() { os.Mkdir(path, 0o700) },
	} {
		os.RemoveAll(path)
		damage()
		push()
		if got := body(); !strings.Contains(got, "temporarily unavailable") {
			t.Errorf("%s: %.200s", name, got)
		}
	}

	os.RemoveAll(path)
	os.WriteFile(path, []byte("repaired"), 0o600)
	push()
	if got := body(); got != "repaired" {
		t.Fatalf("after the repair: %.200s", got)
	}
	os.WriteFile(path, []byte("replaced"), 0o600)
	os.Chtimes(path, time.Now(), time.Now().Add(time.Minute))
	push()
	if got := body(); got != "replaced" {
		t.Fatalf("after a change of the same size: %.200s", got)
	}
}

// A restored backup can put a link to one of the server's secrets in a page's place.
func TestLinkedPageIsNeverPublished(t *testing.T) {
	link := filepath.Join(t.TempDir(), "link.html")
	if err := os.Symlink(pageFile(t, "secret"), link); err != nil {
		t.Fatal(err)
	}
	p := errorPageProxy(t, map[string]config.Website{"x.test": {Domain: "x.test", Offline: true, ErrorPage: link}})
	if body := browse(p, "x.test").Body.String(); strings.Contains(body, "secret") || !strings.Contains(body, "temporarily unavailable") {
		t.Fatalf("%.200s", body)
	}
}

func TestUnchangedPageIsNotReadAgain(t *testing.T) {
	domains := map[string]config.Website{"x.test": {Domain: "x.test", ErrorPage: pageFile(t, ownPage)}}
	first := loadErrorPages(domains, nil)
	second := loadErrorPages(domains, first)
	path := domains["x.test"].ErrorPage
	if first[path].template == nil || first[path].template != second[path].template {
		t.Fatal("a push read an unchanged page again")
	}
}

func TestFirewallRefusesWithTheDomainsPage(t *testing.T) {
	p := errorPageProxy(t, map[string]config.Website{
		"x.test":     {Domain: "x.test", ErrorPage: pageFile(t, ownPage)},
		"other.test": {Domain: "other.test"},
	})
	blocked := func(f config.Firewall) http.Handler {
		f.Enabled = true
		fw := NewFirewall(f)
		t.Cleanup(func() { close(fw.stopCleanup) })
		fw.SetErrorWriter(p.WriteError)
		return fw.Check(p)
	}
	black := blocked(config.Firewall{Blacklist: []string{"192.0.2.1"}}) // httptest's client
	limited := blocked(config.Firewall{RateLimit: config.RateLimit{Enabled: true, WindowMs: 60000, Max: 0}})

	for _, c := range []struct {
		h          http.Handler
		host, want string
		status     int
	}{
		{black, "www.X.test:443", "own 403 x.test<", 403},
		{black, "shop.x.test", "own 403 shop.x.test<", 403},
		{black, "other.test", "Access denied", 403},
		{black, "unknown.test", "Access denied", 403},
		{limited, "x.test", "own 429 x.test<", 429},
	} {
		rec := browse(c.h, c.host)
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%s: %d %.200s", c.host, rec.Code, rec.Body)
		}
	}
	if browse(limited, "x.test").Header().Get("Retry-After") != "60" {
		t.Error("the firewall's Retry-After is lost")
	}
}

func TestClientCertificateRefusalUsesTheDomainsPage(t *testing.T) {
	domains := map[string]config.Website{"x.test": {
		Domain: "x.test", Offline: true, Subdomains: []string{"www"}, ErrorPage: pageFile(t, ownPage),
		MTLS: &config.WebsiteMTLS{Mode: mtls.ModeRequired},
	}}
	p := errorPageProxy(t, domains)
	p.UpdateClientAuth(domains, &config.MTLS{})
	if rec := browse(p, "x.test"); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "own 403 x.test<") {
		t.Fatalf("%d %.200s", rec.Code, rec.Body)
	}

	// A host the policy hides must not be given away by the firewall's answer.
	r := httptest.NewRequest(http.MethodGet, "http://hidden.x.test/", nil)
	r.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	p.WriteError(rec, r, errorpage.Blocked, errorpage.Options{})
	if !strings.Contains(rec.Body.String(), "Access denied") {
		t.Fatalf("hidden host: %.200s", rec.Body)
	}
}
