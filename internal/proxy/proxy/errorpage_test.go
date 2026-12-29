package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"

	"odac/internal/proxy/errorpage"
)

func browserRequest(path string) *http.Request {
	r := altSvcRequest(path, true)
	r.Header.Set("Accept", "text/html,*/*;q=0.8")
	return r
}

func TestUpstreamFailureNamesTheCause(t *testing.T) {
	dial := func(err error) error { return &net.OpError{Op: "dial", Net: "tcp", Err: err} }
	read := func(err error) error { return &net.OpError{Op: "read", Net: "tcp", Err: err} }
	for name, c := range map[string]struct {
		err  error
		want errorpage.Kind
	}{
		"refused":          {dial(os.NewSyscallError("connect", syscall.ECONNREFUSED)), errorpage.Unavailable},
		"no route":         {dial(os.NewSyscallError("connect", syscall.EHOSTUNREACH)), errorpage.Unavailable},
		"dial timeout":     {dial(os.ErrDeadlineExceeded), errorpage.Unavailable},
		"unknown name":     {dial(&net.DNSError{Err: "no such host", IsNotFound: true}), errorpage.Unavailable},
		"read timeout":     {read(os.ErrDeadlineExceeded), errorpage.Timeout},
		"reset":            {read(os.NewSyscallError("read", syscall.ECONNRESET)), errorpage.BadGateway},
		"closed":           {io.EOF, errorpage.BadGateway},
		"invalid response": {errors.New("malformed HTTP response"), errorpage.BadGateway},
	} {
		if got := upstreamFailure(c.err); got != c.want {
			t.Errorf("%s: kind %d, want %d", name, got, c.want)
		}
	}
}

func TestStoppedAppGetsThePage(t *testing.T) {
	p, backend := newAltSvcProxy(t, func(http.ResponseWriter, *http.Request) {})
	backend.Close()

	for _, path := range []string{"/", "/page?x=1", "/app.js"} {
		rec := serveAltSvc(p, browserRequest(path))
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "Request ID: ") {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}

	if rec := serveAltSvc(p, altSvcRequest("/api", true)); strings.Contains(rec.Body.String(), "<") {
		t.Fatalf("an API client got %s", rec.Body)
	}
}

func TestSlowAppIsATimeout(t *testing.T) {
	release := make(chan struct{})
	p, _ := newAltSvcProxy(t, func(http.ResponseWriter, *http.Request) { <-release })
	defer close(release)
	transport := newUpstreamTransport()
	transport.ResponseHeaderTimeout = 50 * time.Millisecond
	p.reverseProxy.Transport = transport

	if rec := serveAltSvc(p, browserRequest("/")); rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status %d, want 504", rec.Code)
	}
}

// A backend reset used to return without writing, which the server sends as an empty 200.
func TestResetIsNotAnEmptySuccess(t *testing.T) {
	p, _ := newAltSvcProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		conn.(*net.TCPConn).SetLinger(0)
		conn.Close()
	})
	r := browserRequest("/")
	r.Method = http.MethodPost // not retried by the transport
	if rec := serveAltSvc(p, r); rec.Code != http.StatusBadGateway || rec.Body.Len() == 0 {
		t.Fatalf("status %d with %d bytes, want a 502 page", rec.Code, rec.Body.Len())
	}
}

func TestCanceledRequestIsNotAnswered(t *testing.T) {
	p, _ := newAltSvcProxy(t, func(http.ResponseWriter, *http.Request) {})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if rec := serveAltSvc(p, browserRequest("/").WithContext(ctx)); rec.Body.Len() != 0 {
		t.Fatalf("a client that left was answered %s", rec.Body)
	}
}

func TestAppErrorsPassThroughUntouched(t *testing.T) {
	for _, status := range []int{403, 404, 429, 500, 502, 503, 504} {
		p, _ := newAltSvcProxy(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(status)
			io.WriteString(w, "from the app")
		})
		if rec := serveAltSvc(p, browserRequest("/")); rec.Code != status || rec.Body.String() != "from the app" {
			t.Errorf("%d became %d %s", status, rec.Code, rec.Body)
		}

		silent, _ := newAltSvcProxy(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		if rec := serveAltSvc(silent, browserRequest("/")); rec.Code != status || rec.Body.Len() != 0 {
			t.Errorf("empty %d became %d %s", status, rec.Code, rec.Body)
		}
	}
}

func TestErrorPageIsNeverCached(t *testing.T) {
	var up atomic.Bool
	p, _ := newAltSvcProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		if !up.Load() {
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("Content-Type", "application/javascript")
		io.WriteString(w, "body")
	})
	if rec := serveAltSvc(p, browserRequest("/app.js")); rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", rec.Code)
	}
	up.Store(true)
	if rec := serveAltSvc(p, browserRequest("/app.js")); rec.Code != http.StatusOK || rec.Body.String() != "body" {
		t.Fatalf("after recovery: %d %s", rec.Code, rec.Body)
	}
}

func TestUnknownDomainAnswersOnlyABrowserOnARealName(t *testing.T) {
	p, _ := newAltSvcProxy(t, func(http.ResponseWriter, *http.Request) {})
	srv := httptest.NewServer(p)
	defer srv.Close()

	ask := func(host, accept string) (int, http.Header) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
		req.Host = host
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			return 0, nil
		}
		resp.Body.Close()
		return resp.StatusCode, resp.Header
	}

	for _, host := range []string{"unknown.test", "www.unknown.test", "UNKNOWN.test:80"} {
		status, header := ask(host, "text/html")
		if status != http.StatusNotFound || header.Get("Strict-Transport-Security") != "" {
			t.Errorf("%s: status %d, headers %v", host, status, header)
		}
	}
	for _, host := range []string{"203.0.113.9", "[2001:db8::1]", "[2001:db8::1]:80", "intranet", "a_b.test", "1.2.3.4.5"} {
		if status, _ := ask(host, "text/html"); status != 0 {
			t.Errorf("%s was answered %d instead of a closed connection", host, status)
		}
	}
	if status, _ := ask("unknown.test", "*/*"); status != 0 {
		t.Errorf("a scanner was answered %d", status)
	}
}

func TestFirewallRefusalsUseThePage(t *testing.T) {
	_, h := newRateLimitedFirewall(t, 1)
	serve := func(remote string) *httptest.ResponseRecorder {
		r := browserRequest("/")
		r.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	if rec := serve("192.0.2.7:1"); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "Access denied") {
		t.Fatalf("blacklist: %d %s", rec.Code, rec.Body)
	}
	serve("203.0.113.5:1")
	rec := serve("203.0.113.5:1")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "60" ||
		!strings.Contains(rec.Body.String(), "Too many requests") {
		t.Fatalf("rate limit: %d %v", rec.Code, rec.Header())
	}
}

func TestTunnelToAStoppedAppGetsThePage(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	handler, transport := newTunnelProxy(&tunnelConn{domain: "t.test", host: "127.0.0.1", port: port})
	defer transport.CloseIdleConnections()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, browserRequest("/"))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "<h1>") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

// A failed request leaves through the compressing writers, whose answer must decode to
// the same page and not keep the Content-Length of the plain one.
func TestPageIsCompressedOnTheWayOut(t *testing.T) {
	p, backend := newAltSvcProxy(t, func(http.ResponseWriter, *http.Request) {})
	backend.Close()
	decoders := map[string]func(io.Reader) (io.Reader, error){
		"gzip": func(r io.Reader) (io.Reader, error) { return gzip.NewReader(r) },
		"br":   func(r io.Reader) (io.Reader, error) { return brotli.NewReader(r), nil },
		"zstd": func(r io.Reader) (io.Reader, error) { return zstd.NewReader(r) },
	}
	for _, path := range []string{"/", "/page?x=1", "/app.js"} {
		request := func(encoding string) *httptest.ResponseRecorder {
			r := browserRequest(path)
			r.Header.Set("X-Request-ID", "abc-123")
			r.Header.Set("Accept-Encoding", encoding)
			return serveAltSvc(p, r)
		}
		plain := request("identity").Body.String()
		for encoding, decode := range decoders {
			rec := request(encoding)
			size, h := rec.Body.Len(), rec.Header()
			vary := strings.Join(h.Values("Vary"), ",")
			if rec.Code != http.StatusServiceUnavailable || h.Get("Content-Encoding") != encoding ||
				h.Get("Content-Length") != "" || !strings.Contains(vary, "Accept-Encoding") || size >= len(plain) {
				t.Fatalf("%s %s: %d, %d of %d bytes, %v", path, encoding, rec.Code, size, len(plain), h)
			}
			body, err := decode(rec.Body)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := io.ReadAll(body); err != nil || string(got) != plain {
				t.Fatalf("%s %s: decoded to %d bytes, want %d (%v)", path, encoding, len(got), len(plain), err)
			}
		}
	}
}

func TestUnknownDomainPageNamesTheDomain(t *testing.T) {
	p, _ := newAltSvcProxy(t, func(http.ResponseWriter, *http.Request) {})
	r := browserRequest("/")
	r.Host = "Shop.Unknown.test:80"
	if rec := serveAltSvc(p, r); !strings.Contains(rec.Body.String(), ">shop.unknown.test<") {
		t.Fatalf("%d without the domain", rec.Code)
	}
}
