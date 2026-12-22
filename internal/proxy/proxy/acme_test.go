package proxy

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
)

const acmePath = "/.well-known/acme-challenge/"

// The host requires a client certificate, so these also pin that a token is
// answered before that gate and that nothing else is.
func TestACMEChallengeOverTLS(t *testing.T) {
	fx := newAuthFixture(t, newTestCA(t, "ca"), nil, nil)
	fx.proxy.SetACMEChallenge("tok", "auth-value")

	serve := func(target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		if req.TLS != nil {
			req.TLS.ServerName = req.Host
		}
		fx.proxy.ServeHTTP(rec, req)
		return rec
	}

	for _, scheme := range []string{"http", "https"} {
		rec := serve(scheme + "://x.com" + acmePath + "tok")
		if rec.Code != http.StatusOK || rec.Body.String() != "auth-value" {
			t.Fatalf("%s: %d %q", scheme, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("%s: Cache-Control = %q", scheme, got)
		}
		for _, path := range []string{"unknown", ""} {
			if rec := serve(scheme + "://x.com" + acmePath + path); rec.Code == http.StatusOK {
				t.Fatalf("%s: token %q passed the client certificate gate", scheme, path)
			}
		}
	}
	if fx.backendHits.Load() != 0 {
		t.Fatal("a challenge request reached the app")
	}

	fx.proxy.DeleteACMEChallenge("tok")
	if rec := serve("https://x.com" + acmePath + "tok"); rec.Code == http.StatusOK {
		t.Fatal("a deleted token is still served")
	}
}

// A CDN that redirects visitors to HTTPS and reaches the origin on 443 only,
// as Cloudflare does with "Always Use HTTPS" in Full mode.
func TestACMEChallengeThroughRedirectingCDN(t *testing.T) {
	fx := newAuthFixture(t, newTestCA(t, "ca"), nil, nil)
	fx.proxy.SetACMEChallenge("tok", "auth-value")

	origin, err := url.Parse(fx.front.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: "pub.com"}}
	t.Cleanup(transport.CloseIdleConnections)
	edge := httptest.NewTLSServer(&httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(origin)
			r.Out.Host = "pub.com"
		},
	})
	t.Cleanup(edge.Close)
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, edge.URL+r.URL.RequestURI(), http.StatusMovedPermanently)
	}))
	t.Cleanup(plain.Close)

	res, err := edge.Client().Get(plain.URL + acmePath + "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK || string(body) != "auth-value" {
		t.Fatalf("through the CDN: %d %q", res.StatusCode, body)
	}
	if fx.backendHits.Load() != 0 {
		t.Fatal("the challenge reached the app")
	}
}
