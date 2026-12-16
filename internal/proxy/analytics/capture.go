package analytics

import (
	"bufio"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"sync/atomic"
	"time"

	"odac/internal/netutil"
	"odac/internal/proxysig"
)

const (
	// DefaultQueueSize is how many records may wait for the aggregator's next drain. A
	// record is under 300 bytes, so a full queue costs about 2.4 MB; past it records
	// are dropped and counted rather than slowing a request down.
	DefaultQueueSize = 8192

	// StatusDropped is recorded for a request the proxy refused by closing the
	// connection (unknown host, client certificate gate), nginx's convention.
	StatusDropped = 444

	// maxUnwrap bounds the walk MarkDropped makes through writer wrappers.
	maxUnwrap = 16
)

// Record is what the proxy saw of one request and its response. Its strings point into
// the request, so producing one costs no copy. RemoteAddr and UserAgent are raw personal
// data: they exist only between the capture and the aggregator and must never be
// buffered, logged or sent anywhere (§9.2).
type Record struct {
	Start    time.Time
	Duration time.Duration

	// TTFB is how long the client waited for the answer: until the final status was
	// written or the connection was hijacked (a WebSocket's 101), the whole Duration when
	// neither happened. Health latency reads it, because Duration of a WebSocket, an SSE
	// stream or a download is the connection's lifetime and ranked those as the slowest
	// paths of a site.
	TTFB time.Duration

	Bytes int64 // response body bytes written to the client, after compression

	// Status is the final status the client got: StatusDropped for a refused
	// connection, 101 for a protocol switch, 0 when the handler died before any
	// response (an aborted proxy copy).
	Status int

	// Tunnel marks a request that arrived through an ODAC Cloud tunnel, whose
	// RemoteAddr is the visitor address the Cloud reported, not a socket address.
	Tunnel bool

	// Site is the configured domain key the request belongs to. A tunnel knows it
	// up front; for a direct request the aggregator resolves it from Host.
	Site string

	Host           string
	Method         string
	Path           string // r.URL.Path, percent-decoded once by net/http
	RawQuery       string
	RemoteAddr     string
	UserAgent      string
	Referer        string
	AcceptLanguage string
	SecFetchDest   string
	Accept         string
	ContentType    string // response Content-Type at the time the final status was written

	// Signals holds the prefetch, fragment and soft navigation headers of the request
	// and its response (§9.1a), reduced to bits.
	Signals Signals
}

// ClientAddr parses the visitor address: a socket address for a direct request, the
// Cloud's report for a tunnel. It returns the zero Addr when there is none.
func (r *Record) ClientAddr() netip.Addr {
	var addr netip.Addr
	if r.Tunnel {
		a, err := netip.ParseAddr(r.RemoteAddr)
		if err != nil || a.Zone() != "" {
			return netip.Addr{}
		}
		addr = a
	} else {
		ap, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil {
			return netip.Addr{}
		}
		addr = ap.Addr().WithZone("")
	}
	return addr.Unmap()
}

// Capture records every request a wrapped handler answers and hands the records to the
// aggregator through a bounded queue. The request goroutine never waits: a full queue
// drops the record and counts it.
type Capture struct {
	records chan Record
	dropped atomic.Uint64
}

// NewCapture creates a capture whose queue holds size records (DefaultQueueSize when
// size is not positive).
func NewCapture(size int) *Capture {
	if size <= 0 {
		size = DefaultQueueSize
	}
	return &Capture{records: make(chan Record, size)}
}

// Dropped returns how many records were lost to a full queue since the start.
func (c *Capture) Dropped() uint64 {
	if c == nil {
		return 0
	}
	return c.dropped.Load()
}

// Wrap captures the requests next answers on the public listeners. It belongs around the
// outermost handler (the firewall), so cache hits, redirects, firewall answers and
// dropped connections are seen too. A nil Capture returns next unchanged.
func (c *Capture) Wrap(next http.Handler) http.Handler {
	if c == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.serve(w, r, next, "", false)
	})
}

// WrapTunnel captures the requests of one tunnel. They skip the firewall and the
// proxy, so the site is the tunnel's domain and the visitor address is the one ODAC
// Cloud reports in the connection header, the same value the tunnel signs for the app.
// A nil Capture returns next unchanged.
func (c *Capture) WrapTunnel(site string, next http.Handler) http.Handler {
	if c == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.serve(w, r, next, site, true)
	})
}

func (c *Capture) serve(w http.ResponseWriter, r *http.Request, next http.Handler, site string, tunnel bool) {
	cw := &captureWriter{w: w}
	rec := &cw.rec
	rec.Start = time.Now()
	rec.Site = site
	rec.Tunnel = tunnel
	rec.Host = r.Host
	rec.Method = r.Method
	if r.URL != nil {
		rec.Path = r.URL.Path
		rec.RawQuery = r.URL.RawQuery
	}
	h := r.Header
	if tunnel {
		rec.RemoteAddr = first(h, cloudRemoteAddressKey)
	} else {
		rec.RemoteAddr = r.RemoteAddr
	}
	rec.UserAgent = first(h, "User-Agent")
	rec.Referer = first(h, "Referer")
	rec.AcceptLanguage = first(h, "Accept-Language")
	rec.SecFetchDest = first(h, "Sec-Fetch-Dest")
	rec.Accept = first(h, "Accept")
	rec.Signals = requestSignals(h)

	defer c.finish(cw)
	next.ServeHTTP(cw, r)
	cw.returned = true
}

// finish runs deferred so a handler that panics (ReverseProxy aborts a broken copy with
// http.ErrAbortHandler) is still recorded; the panic continues afterwards.
func (c *Capture) finish(cw *captureWriter) {
	rec := &cw.rec
	rec.Duration = time.Since(rec.Start)
	if rec.Status == 0 && !cw.hijacked {
		rec.TTFB = rec.Duration
	}
	switch {
	case cw.dropped:
		rec.Status = StatusDropped
	case rec.Status != 0:
	case cw.hijacked:
		rec.Status = http.StatusSwitchingProtocols
	case cw.returned:
		rec.Status = http.StatusOK
	}
	select {
	case c.records <- *rec:
	default:
		c.dropped.Add(1)
	}
}

// cloudRemoteAddressKey is the map key of the visitor address ODAC Cloud sends a tunnel.
// The constant is not in canonical form, so it is canonicalized once here rather than
// on every request.
var cloudRemoteAddressKey = textproto.CanonicalMIMEHeaderKey(proxysig.HeaderRemoteAddress)

// first is Header.Get for a canonical key, without canonicalizing it again.
func first(h http.Header, key string) string {
	if v := h[key]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// MarkDropped tells the capture that the proxy is refusing the request by closing the
// connection, so it is recorded as StatusDropped whatever the fallback answer is (HTTP/2
// and HTTP/3 cannot hijack and get a 404). w is the writer the proxy was handed.
func MarkDropped(w http.ResponseWriter) {
	for range maxUnwrap {
		if cw, ok := w.(*captureWriter); ok {
			cw.dropped = true
			return
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = u.Unwrap()
	}
}

// captureWriter observes the response on its way to the client. It implements
// Hijacker and Flusher itself, because the proxy asserts them directly (dropConnection),
// and Unwrap, so http.ResponseController still reaches deadlines, full duplex and the
// HTTP/3 stream of the writer underneath.
type captureWriter struct {
	w        http.ResponseWriter
	rec      Record
	hijacked bool
	dropped  bool
	returned bool
}

func (cw *captureWriter) Header() http.Header {
	return cw.w.Header()
}

func (cw *captureWriter) WriteHeader(code int) {
	if cw.rec.Status == 0 && !netutil.IsInterimStatus(code) {
		cw.final(code)
	}
	cw.w.WriteHeader(code)
}

func (cw *captureWriter) Write(b []byte) (int, error) {
	if cw.rec.Status == 0 {
		cw.final(http.StatusOK)
	}
	n, err := cw.w.Write(b)
	cw.rec.Bytes += int64(n)
	return n, err
}

func (cw *captureWriter) Flush() {
	_ = cw.FlushError()
}

// FlushError flushes through http.ResponseController so a writer underneath that only
// flushes behind its own Unwrap still does. A flush before any header sends 200, as
// every server does, so that is what gets recorded.
func (cw *captureWriter) FlushError() error {
	pending := cw.rec.Status == 0
	err := http.NewResponseController(cw.w).Flush()
	if err == nil && pending {
		cw.final(http.StatusOK)
	}
	return err
}

// Hijack reports http.ErrNotSupported (wrapped) on a writer that cannot hijack, such as
// HTTP/2 and HTTP/3 streams, the answer the caller would have had without the capture.
func (cw *captureWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(cw.w).Hijack()
	if err == nil && !cw.hijacked {
		if cw.rec.Status == 0 {
			cw.rec.TTFB = time.Since(cw.rec.Start)
		}
		cw.hijacked = true
	}
	return conn, brw, err
}

func (cw *captureWriter) Unwrap() http.ResponseWriter {
	return cw.w
}

func (cw *captureWriter) final(code int) {
	h := cw.w.Header()
	cw.rec.TTFB = time.Since(cw.rec.Start)
	cw.rec.Status = code
	cw.rec.ContentType = first(h, "Content-Type")
	cw.rec.Signals = responseSignals(cw.rec.Signals, h)
}
