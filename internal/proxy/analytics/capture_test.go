package analytics

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"odac/internal/proxysig"
)

func nextRecord(t *testing.T, c *Capture) Record {
	t.Helper()
	select {
	case r := <-c.records:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("no record")
		return Record{}
	}
}

// unwrapper stands in for the proxy's own writer wrappers (compression, cache recording).
type unwrapper struct{ http.ResponseWriter }

func (u unwrapper) Unwrap() http.ResponseWriter { return u.ResponseWriter }

func TestCaptureRecordsRequestAndResponse(t *testing.T) {
	c := NewCapture(4)
	h := c.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusCreated)
		w.Header().Set("Content-Type", "application/json") // after the fact, not sent
		io.WriteString(w, "hello")
		io.WriteString(w, " world")
	}))
	r := httptest.NewRequest(http.MethodGet, "http://Shop.Test:8080/caf%C3%A9?utm_source=x&token=y", nil)
	r.RemoteAddr = "[::ffff:198.51.100.9]:5555"
	for k, v := range map[string]string{
		"User-Agent": "UA/1", "Referer": "https://ref.test/", "Accept-Language": "tr-TR",
		"Sec-Fetch-Dest": "document", "Accept": "text/html", "Sec-Purpose": "prefetch", "Purpose": "preview",
		proxysig.HeaderRemoteAddress: "203.0.113.1", // ignored on a direct request
	} {
		r.Header.Set(k, v)
	}
	h.ServeHTTP(httptest.NewRecorder(), r)

	rec := nextRecord(t, c)
	want := Record{
		Status: http.StatusCreated, Bytes: 11, Host: "Shop.Test:8080", Method: http.MethodGet,
		Path: "/café", RawQuery: "utm_source=x&token=y", RemoteAddr: "[::ffff:198.51.100.9]:5555",
		UserAgent: "UA/1", Referer: "https://ref.test/", AcceptLanguage: "tr-TR", SecFetchDest: "document",
		Accept: "text/html", ContentType: "text/html; charset=utf-8", Signals: SignalPrefetch,
	}
	if rec.Start.IsZero() || rec.TTFB < 0 || rec.Duration < rec.TTFB {
		t.Fatalf("timing %v %v %v", rec.Start, rec.TTFB, rec.Duration)
	}
	rec.Start, rec.Duration, rec.TTFB = time.Time{}, 0, 0
	if rec != want {
		t.Fatalf("record\n got %+v\nwant %+v", rec, want)
	}
	if got := rec.ClientAddr(); got != netip.MustParseAddr("198.51.100.9") {
		t.Fatalf("ClientAddr = %v", got)
	}
}

func TestCaptureImplicitStatus(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"nothing written": func(http.ResponseWriter, *http.Request) {},
		"body only":       func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "x") },
		"flush only":      func(w http.ResponseWriter, _ *http.Request) { w.(http.Flusher).Flush() },
	}
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			c := NewCapture(1)
			c.Wrap(handler).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
			if rec := nextRecord(t, c); rec.Status != http.StatusOK {
				t.Fatalf("status %d", rec.Status)
			}
		})
	}
}

func TestCaptureRecordsAbortedHandler(t *testing.T) {
	serve := func(h http.Handler) {
		defer func() {
			if r := recover(); r != http.ErrAbortHandler {
				t.Fatalf("panic %v did not continue", r)
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	}
	c := NewCapture(2)
	serve(c.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "part")
		panic(http.ErrAbortHandler)
	})))
	if rec := nextRecord(t, c); rec.Status != http.StatusOK || rec.Bytes != 4 {
		t.Fatalf("aborted after the header: status %d, %d bytes", rec.Status, rec.Bytes)
	}
	serve(c.Wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })))
	if rec := nextRecord(t, c); rec.Status != 0 {
		t.Fatalf("aborted before any response: status %d, want 0", rec.Status)
	}
}

// TTFB ends when the client has its answer, so a connection that stays open (WebSocket,
// SSE, a long download) is not ranked as a slow response; an interim 1xx is not the
// answer, and a handler that never answered waited the whole time.
func TestCaptureTTFBEndsAtTheAnswer(t *testing.T) {
	const hold = 100 * time.Millisecond
	upgrader := websocket.Upgrader{}
	cases := map[string]struct {
		handler http.HandlerFunc
		client  func(t *testing.T, url string)
		long    bool // TTFB covers the hold
	}{
		"stream": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				time.Sleep(hold)
				io.WriteString(w, "data: x\n\n")
			},
		},
		"websocket": {
			handler: func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				time.Sleep(hold)
			},
			client: func(t *testing.T, url string) {
				conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(url, "http"), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				conn.ReadMessage()
			},
		},
		"interim first": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusEarlyHints)
				time.Sleep(hold)
				w.WriteHeader(http.StatusOK)
			},
			long: true,
		},
		"no answer": {
			handler: func(http.ResponseWriter, *http.Request) {
				time.Sleep(hold)
				panic(http.ErrAbortHandler)
			},
			long: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := NewCapture(1)
			srv := httptest.NewServer(c.Wrap(tc.handler))
			defer srv.Close()
			if tc.client != nil {
				tc.client(t, srv.URL)
			} else if resp, err := srv.Client().Get(srv.URL); err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			rec := nextRecord(t, c)
			if rec.Duration < hold || rec.TTFB > rec.Duration {
				t.Fatalf("TTFB %v, duration %v", rec.TTFB, rec.Duration)
			}
			if tc.long != (rec.TTFB >= hold) {
				t.Fatalf("TTFB %v against a %v hold, want long=%v", rec.TTFB, hold, tc.long)
			}
		})
	}
}

func TestCaptureForwardsInterimResponses(t *testing.T) {
	c := NewCapture(1)
	srv := httptest.NewServer(c.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", "</a.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("Link")
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
	})))
	defer srv.Close()

	var hints atomic.Int32
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
			if code == http.StatusEarlyHints {
				hints.Add(1)
			}
			return nil
		},
	}))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || hints.Load() != 1 {
		t.Fatalf("client got %d after %d early hints", resp.StatusCode, hints.Load())
	}
	if rec := nextRecord(t, c); rec.Status != http.StatusNotFound || rec.ContentType != "text/html" {
		t.Fatalf("recorded %d %q, want the final status", rec.Status, rec.ContentType)
	}
}

func TestCaptureKeepsHijacker(t *testing.T) {
	t.Run("protocol switch", func(t *testing.T) {
		c := NewCapture(1)
		upgrader := websocket.Upgrader{}
		srv := httptest.NewServer(c.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			if mt, msg, err := conn.ReadMessage(); err == nil {
				conn.WriteMessage(mt, msg)
			}
		})))
		defer srv.Close()

		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		conn.WriteMessage(websocket.TextMessage, []byte("hi"))
		if _, msg, err := conn.ReadMessage(); err != nil || string(msg) != "hi" {
			t.Fatalf("echo %q, %v", msg, err)
		}
		conn.Close()
		if rec := nextRecord(t, c); rec.Status != http.StatusSwitchingProtocols {
			t.Fatalf("status %d, want 101", rec.Status)
		}
	})

	t.Run("dropped connection", func(t *testing.T) {
		c := NewCapture(1)
		srv := httptest.NewServer(c.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			inner := unwrapper{w}
			MarkDropped(inner)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			conn.Close()
		})))
		defer srv.Close()

		if resp, err := srv.Client().Get(srv.URL); err == nil {
			resp.Body.Close()
			t.Fatal("dropped request got a response")
		}
		if rec := nextRecord(t, c); rec.Status != StatusDropped {
			t.Fatalf("status %d, want %d", rec.Status, StatusDropped)
		}
	})
}

// HTTP/2 cannot hijack: the capture must answer as the stream would, so the proxy's
// dropConnection still falls back to its 404, recorded as a drop.
func TestCaptureOverHTTP2(t *testing.T) {
	c := NewCapture(1)
	srv := httptest.NewUnstartedServer(c.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		MarkDropped(w)
		if _, _, err := w.(http.Hijacker).Hijack(); !errors.Is(err, http.ErrNotSupported) {
			t.Errorf("hijack on HTTP/2: %v", err)
		}
		http.Error(w, "", http.StatusNotFound)
	})))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.ProtoMajor != 2 || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("HTTP/%d %d", resp.ProtoMajor, resp.StatusCode)
	}
	if rec := nextRecord(t, c); rec.Status != StatusDropped {
		t.Fatalf("status %d, want %d", rec.Status, StatusDropped)
	}
}

func TestCaptureKeepsFlush(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		name := "HTTP/1.1"
		if h2 {
			name = "HTTP/2"
		}
		t.Run(name, func(t *testing.T) {
			c := NewCapture(1)
			read := make(chan struct{})
			srv := httptest.NewUnstartedServer(c.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				io.WriteString(w, "first\n")
				w.(http.Flusher).Flush()
				select {
				case <-read:
				case <-time.After(5 * time.Second):
					t.Error("the flushed chunk never reached the client")
				}
				io.WriteString(w, "second\n")
			})))
			srv.EnableHTTP2 = h2
			srv.StartTLS()
			defer srv.Close()

			resp, err := srv.Client().Get(srv.URL)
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
			if rec := nextRecord(t, c); rec.Status != http.StatusOK || rec.Bytes != 13 {
				t.Fatalf("status %d, %d bytes", rec.Status, rec.Bytes)
			}
		})
	}
}

func TestCaptureKeepsResponseController(t *testing.T) {
	c := NewCapture(1)
	srv := httptest.NewServer(c.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.SetWriteDeadline(time.Now().Add(time.Minute)); err != nil {
			t.Errorf("SetWriteDeadline: %v", err)
		}
		if err := rc.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
			t.Errorf("SetReadDeadline: %v", err)
		}
		if err := rc.EnableFullDuplex(); err != nil {
			t.Errorf("EnableFullDuplex: %v", err)
		}
		if err := rc.Flush(); err != nil {
			t.Errorf("Flush: %v", err)
		}
	})))
	defer srv.Close()
	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	nextRecord(t, c)
}

func TestCaptureWrapTunnel(t *testing.T) {
	c := NewCapture(2)
	h := c.WrapTunnel("t.test", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	r := httptest.NewRequest(http.MethodGet, "http://t.test/x", nil)
	r.RemoteAddr = "10.0.0.2:4000" // the yamux stream, not the visitor
	r.Header.Set(proxysig.HeaderRemoteAddress, "198.51.100.7")
	h.ServeHTTP(httptest.NewRecorder(), r)

	rec := nextRecord(t, c)
	if !rec.Tunnel || rec.Site != "t.test" || rec.Status != http.StatusNoContent {
		t.Fatalf("record %+v", rec)
	}
	if got := rec.ClientAddr(); got != netip.MustParseAddr("198.51.100.7") {
		t.Fatalf("ClientAddr = %v", got)
	}

	r.Header.Set(proxysig.HeaderRemoteAddress, "198.51.100.7, 192.0.2.1")
	h.ServeHTTP(httptest.NewRecorder(), r)
	if rec := nextRecord(t, c); rec.ClientAddr().IsValid() {
		t.Fatalf("a list was taken as an address: %v", rec.ClientAddr())
	}
}

func TestClientAddr(t *testing.T) {
	cases := []struct {
		raw    string
		tunnel bool
		want   string
	}{
		{"192.0.2.1:80", false, "192.0.2.1"},
		{"[2001:db8::1]:443", false, "2001:db8::1"},
		{"[::ffff:192.0.2.1]:443", false, "192.0.2.1"},
		{"[fe80::1%eth0]:443", false, "fe80::1"},
		{"192.0.2.1", false, ""},
		{"garbage", false, ""},
		{"", false, ""},
		{"192.0.2.1", true, "192.0.2.1"},
		{"::ffff:192.0.2.1", true, "192.0.2.1"},
		{"fe80::1%eth0", true, ""},
		{"192.0.2.1:80", true, ""},
		{"", true, ""},
	}
	for _, tc := range cases {
		r := Record{RemoteAddr: tc.raw, Tunnel: tc.tunnel}
		got := r.ClientAddr()
		if (tc.want == "" && got.IsValid()) || (tc.want != "" && got != netip.MustParseAddr(tc.want)) {
			t.Errorf("ClientAddr(%q, tunnel %v) = %v, want %q", tc.raw, tc.tunnel, got, tc.want)
		}
	}
}

func TestCaptureDropsWhenTheQueueIsFull(t *testing.T) {
	c := NewCapture(1)
	h := c.Wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	done := make(chan struct{})
	go func() {
		for range 3 {
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a full queue blocked the request")
	}
	if got := c.Dropped(); got != 2 {
		t.Fatalf("dropped %d, want 2", got)
	}
}

func TestNilCaptureLeavesHandlersAlone(t *testing.T) {
	var c *Capture
	h := http.NotFoundHandler()
	if c.Wrap(h) == nil || c.WrapTunnel("x", h) == nil || c.Dropped() != 0 {
		t.Fatal("nil capture misbehaved")
	}
	MarkDropped(httptest.NewRecorder()) // no capture writer anywhere: a no-op
}
