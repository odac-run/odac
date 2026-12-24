package proxy

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"odac/internal/proxy/config"
)

// setOffline pushes the fixture's record as odac-server sends it for a stopped app. The
// port stays, unlike in a real push, so a request that is forwarded anyway is counted.
func setOffline(p *Proxy, port int, offline bool, ssl *config.SSL) {
	p.UpdateConfig(map[string]config.Website{altSvcTestHost: {
		Domain: altSvcTestHost, Port: port, Offline: offline,
	}}, ssl, nil, nil)
}

func TestOfflineRecordNeverReachesABackend(t *testing.T) {
	var hits atomic.Int64
	p, backend := newAltSvcProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		io.WriteString(w, "from the app")
	})
	port := backend.Listener.Addr().(*net.TCPAddr).Port

	// Fill the asset cache first: a stopped app is not served from it either.
	if rec := serveAltSvc(p, browserRequest("/app.js")); rec.Body.String() != "from the app" {
		t.Fatalf("running: %d %s", rec.Code, rec.Body)
	}
	before := hits.Load()

	setOffline(p, port, true, nil)
	for _, path := range []string{"/", "/page?x=1", "/app.js"} {
		rec := serveAltSvc(p, browserRequest(path))
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" ||
			rec.Header().Get("Strict-Transport-Security") == "" || !strings.Contains(rec.Body.String(), "<h1>") {
			t.Fatalf("%s: %d %v %s", path, rec.Code, rec.Header(), rec.Body)
		}
	}
	if got := hits.Load(); got != before {
		t.Fatalf("the backend was asked %d times while offline", got-before)
	}

	setOffline(p, port, false, nil)
	if rec := serveAltSvc(p, browserRequest("/")); rec.Code != http.StatusOK {
		t.Fatalf("started again: %d", rec.Code)
	}
}

func TestOfflineRecordStillRedirectsToHTTPS(t *testing.T) {
	p, _ := newAltSvcProxy(t, func(http.ResponseWriter, *http.Request) {})
	setOffline(p, 0, true, &config.SSL{Key: "k", Cert: "c"})
	r := altSvcRequest("/x", false)
	r.Header.Set("Accept", "text/html")
	if rec := serveAltSvc(p, r); rec.Code != http.StatusMovedPermanently ||
		rec.Header().Get("Location") != "https://"+altSvcTestHost+"/x" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
}

// A proxy from before the field reads the record without it: port 0 and no address.
func TestOfflineRecordIsHarmlessToAnOlderProxy(t *testing.T) {
	p, _ := newAltSvcProxy(t, func(http.ResponseWriter, *http.Request) {})
	setOffline(p, 0, false, nil)
	if rec := serveAltSvc(p, browserRequest("/")); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want a failed connection", rec.Code)
	}
}

func TestOfflineTunnelAnswersWithoutABackend(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer backend.Close()

	addr := backend.Listener.Addr().(*net.TCPAddr)
	tc := &tunnelConn{domain: "t.test", host: "127.0.0.1", port: addr.Port, offline: true, stopCh: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveTunnel(tc, l)
	}()

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + l.Addr().String() + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || hits.Load() != 0 {
		t.Fatalf("status %d with %d backend requests", resp.StatusCode, hits.Load())
	}
	close(tc.stopCh)
	l.Close()
	<-done
}

func TestOfflineRecordKeepsItsClientCertificatePolicy(t *testing.T) {
	ca := newTestCA(t, "ca")
	cert := ca.issue(t, "ali", time.Now().Add(time.Hour))
	certs := map[string][]string{fingerprintOf(cert): {"x.com"}}
	fx := newAuthFixture(t, ca, certs, func(w *config.Website) { w.Offline = true })

	if _, _, err := fx.get(t, authClient{sni: "x.com"}, "x.com", "/", nil); err == nil {
		t.Fatal("a stopped app let a client in without a certificate")
	}
	resp, _, err := fx.get(t, authClient{sni: "x.com", cert: &cert}, "x.com", "/", nil)
	wantStatus(t, "with a certificate", resp, err, http.StatusServiceUnavailable)
	if fx.backendHits.Load() != 0 {
		t.Fatal("backend was reached")
	}
}
