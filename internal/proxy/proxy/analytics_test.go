package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"odac/internal/proxy/analytics"
	"odac/internal/proxy/config"
	"odac/internal/proxysig"
)

// recordSink hands each record, with the site the aggregator resolved, to the test.
type recordSink chan analytics.Record

func (s recordSink) Observe(ev *analytics.Event) {
	r := *ev.Record
	r.Site = ev.Site
	s <- r
}

func (s recordSink) next(t *testing.T) analytics.Record {
	t.Helper()
	select {
	case r := <-s:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("no record")
		return analytics.Record{}
	}
}

func newCaptureSink(t *testing.T, sites analytics.SiteResolver) (*analytics.Capture, recordSink) {
	t.Helper()
	c := analytics.NewCapture(64)
	sink := make(recordSink, 64)
	a := analytics.NewAggregator(c, analytics.Deps{Sites: sites, Sink: sink, Logf: t.Logf})
	a.Start()
	t.Cleanup(a.Stop)
	return c, sink
}

// newCapturedFront stacks the handlers the way cmd/odac-proxy does: capture, firewall,
// proxy. altsvc.test has a certificate configured, so plain HTTP is redirected.
func newCapturedFront(t *testing.T) (*Proxy, http.Handler, recordSink) {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app.js":
			w.Header().Set("Content-Type", "application/javascript")
			w.Header().Set("ETag", `"v1"`)
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
		}
		io.WriteString(w, "body")
	}))
	t.Cleanup(backend.Close)
	port := backend.Listener.Addr().(*net.TCPAddr).Port

	p := NewProxy()
	t.Cleanup(p.Cache().Stop)
	cert := config.Cert{SSL: config.SSL{Key: "unused.key", Cert: "unused.crt"}}
	p.UpdateConfig(map[string]config.Website{
		altSvcTestHost: {Domain: altSvcTestHost, Port: port, Cert: cert},
		"*.wild.test":  {Domain: "*.wild.test", Port: port, Cert: cert},
	}, nil, nil, nil)

	fw := NewFirewall(config.Firewall{Enabled: true, Blacklist: []string{"192.0.2.66"}})
	t.Cleanup(func() { close(fw.stopCleanup) })
	c, sink := newCaptureSink(t, p)
	p.SetCapture(c)
	return p, c.Wrap(fw.Check(p)), sink
}

func TestCaptureSeesEveryProxyAnswer(t *testing.T) {
	_, front, sink := newCapturedFront(t)
	serve := func(r *http.Request) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		front.ServeHTTP(rec, r)
		return rec
	}

	t.Run("proxied page", func(t *testing.T) {
		if rec := serve(altSvcRequest("/page", true)); rec.Code != http.StatusOK {
			t.Fatalf("status %d", rec.Code)
		}
		r := sink.next(t)
		if r.Site != altSvcTestHost || r.Status != http.StatusOK || r.ContentType != "text/html; charset=utf-8" || r.Bytes != 4 {
			t.Fatalf("record %+v", r)
		}
		if !analytics.IsPageview(&r, false, true) {
			t.Fatal("a proxied HTML page is not a pageview")
		}
	})

	t.Run("asset cache hit", func(t *testing.T) {
		serve(altSvcRequest("/app.js", true))
		sink.next(t)
		rec := serve(altSvcRequest("/app.js", true))
		if rec.Header().Get("X-Odac-Cache") != "HIT" {
			t.Fatal("second request did not hit the asset cache")
		}
		r := sink.next(t)
		if r.Site != altSvcTestHost || r.Status != http.StatusOK || r.Path != "/app.js" || r.Bytes != 4 {
			t.Fatalf("record %+v", r)
		}
	})

	t.Run("redirect to HTTPS", func(t *testing.T) {
		r := altSvcRequest("/page?x=1", false)
		r.Host = "WWW.Altsvc.Test"
		if rec := serve(r); rec.Code != http.StatusMovedPermanently {
			t.Fatalf("status %d", rec.Code)
		}
		got := sink.next(t)
		if got.Site != altSvcTestHost || got.Status != http.StatusMovedPermanently || got.RawQuery != "x=1" {
			t.Fatalf("record %+v", got)
		}
	})

	t.Run("firewall refusal", func(t *testing.T) {
		r := altSvcRequest("/page", true)
		r.RemoteAddr = "192.0.2.66:4000"
		if rec := serve(r); rec.Code != http.StatusForbidden {
			t.Fatalf("status %d", rec.Code)
		}
		got := sink.next(t)
		if got.Site != altSvcTestHost || got.Status != http.StatusForbidden ||
			got.ClientAddr() != netip.MustParseAddr("192.0.2.66") {
			t.Fatalf("record %+v", got)
		}
	})

	t.Run("wildcard record", func(t *testing.T) {
		r := altSvcRequest("/", true)
		r.Host = "a.wild.test"
		serve(r)
		if got := sink.next(t); got.Site != "*.wild.test" {
			t.Fatalf("site %q", got.Site)
		}
	})

	t.Run("unknown host without a hijackable connection", func(t *testing.T) {
		r := altSvcRequest("/", true)
		r.Host = "scanner.test"
		serve(r)
		if got := sink.next(t); got.Site != "" || got.Status != analytics.StatusDropped {
			t.Fatalf("record %+v", got)
		}
	})
}

func TestCaptureSeesDroppedConnections(t *testing.T) {
	_, front, sink := newCapturedFront(t)
	srv := httptest.NewServer(front)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
	req.Host = "scanner.test"
	if resp, err := srv.Client().Do(req); err == nil {
		resp.Body.Close()
		t.Fatalf("unknown host answered %d instead of a closed connection", resp.StatusCode)
	}
	if got := sink.next(t); got.Status != analytics.StatusDropped || got.Host != "scanner.test" {
		t.Fatalf("record %+v", got)
	}
}

func TestCaptureSeesTunnelRequests(t *testing.T) {
	c, sink := newCaptureSink(t, nil)
	client := tunnelVia(t, "app-key", c, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, "tunnel")
	})

	req, _ := http.NewRequest(http.MethodGet, "http://t.test/docs?utm_source=x", nil)
	req.Header.Set(proxysig.HeaderRemoteAddress, "198.51.100.7")
	req.Header.Set("User-Agent", "UA/1")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	got := sink.next(t)
	if !got.Tunnel || got.Site != "t.test" || got.Status != http.StatusAccepted || got.Bytes != 6 ||
		got.Path != "/docs" || got.UserAgent != "UA/1" || got.ContentType != "text/html" {
		t.Fatalf("record %+v", got)
	}
	if got.ClientAddr() != netip.MustParseAddr("198.51.100.7") {
		t.Fatalf("visitor %v", got.ClientAddr())
	}
}

// HTTP/3 shares the public handler: the capture must record it and leave flushing and
// the stream's deadlines working.
func TestCaptureOverHTTP3(t *testing.T) {
	c, sink := newCaptureSink(t, nil)
	read := make(chan struct{})
	srv := h3TestServer(t, c.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute)); err != nil {
			t.Errorf("SetWriteDeadline over HTTP/3: %v", err)
		}
		if _, _, err := w.(http.Hijacker).Hijack(); err == nil {
			t.Error("an HTTP/3 stream was hijacked")
		}
		if _, ok := w.(interface{ Unwrap() http.ResponseWriter }).Unwrap().(http3.HTTPStreamer); !ok {
			t.Error("the HTTP/3 stream is not reachable through Unwrap")
		}
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		select {
		case <-read:
		case <-time.After(5 * time.Second):
			t.Error("the flushed chunk never reached the client")
		}
		io.WriteString(w, "second\n")
	})))
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go ServeHTTP3(srv, udp, nil)
	transport := &http3.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: h3TestHost},
		Dial: func(ctx context.Context, _ string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
			return dialH3(ctx, t, udp.LocalAddr().String(), tlsCfg, cfg)
		},
	}
	t.Cleanup(func() {
		transport.Close()
		srv.Close()
		udp.Close()
	})

	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	resp, err := client.Get("https://" + h3TestHost + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	if line, err := br.ReadString('\n'); err != nil || line != "first\n" {
		t.Fatalf("first chunk %q, %v", line, err)
	}
	close(read)
	io.Copy(io.Discard, br)

	got := sink.next(t)
	if got.Status != http.StatusOK || got.Bytes != 13 || got.ContentType != "text/html" || got.Host != h3TestHost {
		t.Fatalf("record %+v", got)
	}
}
