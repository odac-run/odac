package domains

import (
	"os"
	"strings"
	"testing"

	"odac/internal/api"
	"odac/internal/proxy/errorpage"
)

func errorPageFixture(t *testing.T) *fixture {
	t.Helper()
	fx := newFixture(t)
	fx.setDomains(map[string]any{
		"example.com":     map[string]any{"appId": "myapp", "subdomain": []any{"www", "shop"}},
		"api.example.com": map[string]any{"appId": "otherapp", "subdomain": []any{}},
		"*.wild.com":      map[string]any{"appId": "myapp", "subdomain": []any{}},
	})
	return fx
}

func pageOf(r api.Result) string {
	data, _ := r.Data.(map[string]any)
	html, _ := data["html"].(string)
	return html
}

func TestErrorPageSetShowReset(t *testing.T) {
	fx := errorPageFixture(t)
	for _, name := range []string{"example.com", "api.example.com", "*.wild.com"} {
		path := errorpage.Path(fx.cfg.BaseDir(), name)
		if r := fx.d.ShowErrorPage(name); !r.Status || pageOf(r) != "" {
			t.Fatalf("%s before: %+v", name, r)
		}
		for _, html := range []string{"<h1>first</h1>", "<h1>second</h1>"} {
			before := fx.proxy.syncCount()
			if r := fx.d.SetErrorPage(" https://"+strings.ToUpper(name), html); !r.Status {
				t.Fatalf("%s set: %+v", name, r)
			}
			if got := pageOf(fx.d.ShowErrorPage(name)); got != html {
				t.Fatalf("%s shows %q, want %q", name, got, html)
			}
			if fx.domain(name)["errorPage"] != true || fx.proxy.syncCount() != before+1 {
				t.Fatalf("%s: the proxy was not told: %v", name, fx.domain(name))
			}
		}
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", path, st, err)
		}
		if r := fx.d.ResetErrorPage(name); !r.Status {
			t.Fatalf("%s reset: %+v", name, r)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) || hasKey(fx.domain(name), "errorPage") {
			t.Fatalf("%s: the page is still there: %v %v", name, err, fx.domain(name))
		}
		before := fx.proxy.syncCount()
		if r := fx.d.ResetErrorPage(name); !r.Status || fx.proxy.syncCount() != before {
			t.Fatalf("%s: a second reset: %+v", name, r)
		}
	}
}

func TestErrorPageRefusals(t *testing.T) {
	fx := errorPageFixture(t)
	for name, c := range map[string]struct {
		domain, html any
		want         string
	}{
		"empty":        {"example.com", "  \n", "empty"},
		"no html":      {"example.com", nil, "empty"},
		"not a string": {"example.com", map[string]any{"a": 1}, "empty"},
		"not UTF-8":    {"example.com", "\xe7", "UTF-8"},
		"too large":    {"example.com", strings.Repeat("a", errorpage.MaxPageBytes+1), "256 KB"},
		"unknown":      {"nobody.com", "x", "not found"},
		"unlisted":     {"foo.example.com", "x", "not found"},
		"subdomain":    {"shop.example.com", "x", "uses the error page of example.com"},
		"path":         {"../../etc/passwd", "x", "Invalid domain"},
		"no domain":    {nil, "x", "required"},
	} {
		r := fx.d.SetErrorPage(c.domain, c.html)
		if msg, _ := r.Message.(string); r.Status || !strings.Contains(msg, c.want) {
			t.Errorf("%s: %+v, want %q", name, r, c.want)
		}
	}
	for _, domain := range []string{"nobody.com", "shop.example.com"} {
		if fx.d.ShowErrorPage(domain).Status || fx.d.ResetErrorPage(domain).Status {
			t.Errorf("%s was accepted", domain)
		}
	}
	if fx.proxy.syncCount() != 0 {
		t.Error("a refusal reached the proxy")
	}
	if entries, _ := os.ReadDir(fx.cfg.BaseDir() + "/" + errorpage.Dir); len(entries) != 0 {
		t.Errorf("a refusal left %v", entries)
	}
}

func TestDeletingADomainDeletesItsErrorPage(t *testing.T) {
	fx := errorPageFixture(t)
	exists := func(name string) bool {
		_, err := os.Stat(errorpage.Path(fx.cfg.BaseDir(), name))
		return err == nil
	}
	for _, name := range []string{"example.com", "api.example.com", "*.wild.com"} {
		if r := fx.d.SetErrorPage(name, "x"); !r.Status {
			t.Fatalf("%s: %+v", name, r)
		}
	}
	if r := fx.d.Delete(api.Operator, "shop.example.com", false); !r.Status || !exists("example.com") {
		t.Fatalf("deleting a subdomain took the page: %+v", r)
	}
	if r := fx.d.Delete(api.Operator, "api.example.com", false); !r.Status || exists("api.example.com") || !exists("example.com") {
		t.Fatalf("delete: %+v", r)
	}
	// Deleting an app deletes its domains.
	if err := fx.d.DeleteByApp("myapp"); err != nil || exists("example.com") || exists("*.wild.com") {
		t.Fatalf("delete by app: %v", err)
	}
	// A domain added again starts with the default page.
	fx.d.Add(api.Operator, "example.com", "myapp")
	if r := fx.d.ShowErrorPage("example.com"); !r.Status || pageOf(r) != "" {
		t.Fatalf("added again: %+v", r)
	}
}

func TestShowReportsADamagedErrorPage(t *testing.T) {
	fx := errorPageFixture(t)
	fx.d.SetErrorPage("example.com", "x")
	os.WriteFile(errorpage.Path(fx.cfg.BaseDir(), "example.com"), nil, 0o600)
	if r := fx.d.ShowErrorPage("example.com"); r.Status {
		t.Fatalf("a damaged page was shown as fine: %+v", r)
	}
	if r := fx.d.ResetErrorPage("example.com"); !r.Status {
		t.Fatalf("reset: %+v", r)
	}
}
