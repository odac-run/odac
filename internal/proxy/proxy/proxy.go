package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/crypto/ocsp"
	"golang.org/x/net/http/httpguts"

	"odac/internal/mtls"
	"odac/internal/netutil"
	"odac/internal/proxy/analytics"
	"odac/internal/proxy/config"
	"odac/internal/proxy/errorpage"
	"odac/internal/proxysig"
)

const (
	// proxyBufferSize is the buffer size for proxying request/response bodies.
	// 32KB is the Go default for io.Copy, but we pool these to achieve zero-allocation.
	proxyBufferSize = 32 * 1024

	altSvcHTTP3 = `h3=":443"; ma=2592000`
)

// Define buffer pools to reduce GC pressure and memory allocation
var (
	gzipPool = sync.Pool{
		New: func() interface{} {
			return gzip.NewWriter(io.Discard)
		},
	}
	brotliPool = sync.Pool{
		New: func() interface{} {
			return brotli.NewWriterLevel(io.Discard, 4)
		},
	}
	zstdPool = sync.Pool{
		New: func() interface{} {
			w, _ := zstd.NewWriter(io.Discard, zstd.WithEncoderLevel(zstd.SpeedDefault))
			return w
		},
	}

	// proxyBufferPool is used by httputil.ReverseProxy for zero-allocation proxying.
	// This dramatically reduces GC pressure under high concurrency (10K+ connections).
	proxyBufferPool = sync.Pool{
		New: func() interface{} {
			return make([]byte, proxyBufferSize)
		},
	}
)

// debugMode enables verbose debug logging when PROXY_DEBUG environment variable is set
var debugMode = os.Getenv("PROXY_DEBUG") != ""

func debugLog(format string, args ...interface{}) {
	if !debugMode {
		return
	}
	// Debug logs carry remote-controlled strings (SNI, Host, URL paths); escape
	// line breaks so a crafted request cannot forge extra log entries. Only ever
	// runs with PROXY_DEBUG set, so the request path pays nothing for it.
	for i, a := range args {
		if s, ok := a.(string); ok {
			args[i] = logSafe(s)
		}
	}
	log.Printf(format, args...)
}

// logSafe escapes CR/LF so untrusted values stay on a single log line.
func logSafe(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return s
	}
	s = strings.ReplaceAll(s, "\r", "\\r")
	return strings.ReplaceAll(s, "\n", "\\n")
}

// bufferPool implements httputil.BufferPool interface for zero-allocation proxying.
// This is used by ReverseProxy to reuse buffers instead of allocating new ones per request.
type bufferPool struct{}

func (bufferPool) Get() []byte {
	return proxyBufferPool.Get().([]byte)
}

func (bufferPool) Put(buf []byte) {
	proxyBufferPool.Put(buf)
}

// pageRecordingKey marks a request whose response cacheRecordWriter will read as a page.
type pageRecordingKey struct{}

type Proxy struct {
	acmeChallenges map[string]string // ACME HTTP-01 challenge tokens: token -> keyAuthorization
	acmeMu         sync.RWMutex      // Separate mutex for ACME challenges to avoid contention
	cache          *CacheManager     // Smart adaptive asset cache
	clientAuth     atomic.Pointer[clientAuthTable]
	domains        map[string]config.Website
	errorPages     atomic.Pointer[map[string]customPage] // by path, replaced on every config push
	domainLabels   int                                   // most labels of any domains key, a "*." counted; under mu
	hints          *HintsStore                           // 103 Early Hints engine
	http3Available atomic.Bool
	liveAuth       map[*liveClientAuth]struct{}
	liveAuthMu     sync.Mutex
	pages          *PageCache // App-controlled HTML page cache
	sslCache       map[certID]*tls.Certificate
	ocspCache      map[certID]*ocspCacheEntry // OCSP response cache
	certGen        uint64                     // Moves on every config push, under mu
	certCalls      map[certID]*certCall       // Loads in flight, under certMu
	certMu         sync.Mutex
	verdicts       *verdictCache
	globalSSL      *config.SSL
	mu             sync.RWMutex
	reverseProxy   *httputil.ReverseProxy
	revalidator    *http.Client
	sockets        socketBackends
	tlsBase        *tls.Config
	tunnel         *TunnelManager
	httpClient     *http.Client // For OCSP requests
}

// ocspCacheEntry stores OCSP response with expiration
type ocspCacheEntry struct {
	response   []byte
	expiresAt  time.Time
	refreshing atomic.Bool // One refresh at a time, not one per handshake near expiry
}

func NewProxy() *Proxy {
	cm := NewCacheManager()
	p := &Proxy{
		acmeChallenges: make(map[string]string),
		cache:          cm,
		domains:        make(map[string]config.Website),
		hints:          NewHintsStore(),
		liveAuth:       make(map[*liveClientAuth]struct{}),
		pages:          NewPageCache(cm),
		sslCache:       make(map[certID]*tls.Certificate),
		ocspCache:      make(map[certID]*ocspCacheEntry),
		certCalls:      make(map[certID]*certCall),
		tunnel:         NewTunnelManager(),
		verdicts:       newVerdictCache(),
		httpClient: &http.Client{
			Timeout: 5 * time.Second, // OCSP requests should be fast
		},
	}
	transport := backendRouter{sockets: &p.sockets, tcp: newUpstreamTransport()}
	p.revalidator = newRevalidator(&p.sockets)

	p.reverseProxy = &httputil.ReverseProxy{
		// Rewrite, not Director: ReverseProxy drops every header the client names in
		// Connection after a Director returns, which let a client strip X-Real-IP or the
		// signed client certificate headers. Rewrite runs after that removal.
		Rewrite:       func(pr *httputil.ProxyRequest) { p.director(pr.Out) },
		Transport:     transport,
		BufferPool:    bufferPool{}, // Zero-allocation: reuse buffers from pool
		FlushInterval: -1,           // Flush every chunk immediately — critical for streaming/large files
		ErrorHandler:  p.errorHandler,
		ModifyResponse: func(r *http.Response) error {
			// Branding: Always force "ODAC" as the server header (User Rule: Server cannot be changed by upstream)
			r.Header.Set("Server", "ODAC")
			r.Header.Del("Alt-Svc")
			if r.Request != nil {
				p.setEdgeHeaders(r.Header, r.Request)
			}

			applySecurityDefaults(r.Header)

			// Security: Minimize information leakage from frameworks
			r.Header.Del("X-Powered-By")
			r.Header.Del("X-AspNet-Version")
			r.Header.Del("X-Runtime")

			// Learn Link:rel=preload headers for 103 Early Hints
			if r.Request != nil && !presentsClientCert(r.Request) {
				host := r.Request.Host
				if idx := strings.Index(host, ":"); idx != -1 {
					host = host[:idx]
				}
				if strings.HasPrefix(host, "www.") {
					host = host[4:]
				}
				p.hints.Learn(host, r.Request.URL.Path, r)
			}

			// Internal header, never exposed to clients. A recorded page keeps it for
			// cacheRecordWriter, the only place that can act on the TTL, which removes it.
			if r.Request == nil || r.Request.Context().Value(pageRecordingKey{}) == nil {
				r.Header.Del(pageCacheHeader)
			}

			return nil
		},
	}

	return p
}

// applySecurityDefaults fills in only what the app left unset, so an app can still
// override a default (e.g. allowing iframes via X-Frame-Options). Cache hits never pass
// through ModifyResponse, so they call this too.
func applySecurityDefaults(h http.Header) {
	if h.Get("X-Frame-Options") == "" {
		h.Set("X-Frame-Options", "SAMEORIGIN")
	}
	if h.Get("X-Content-Type-Options") == "" {
		h.Set("X-Content-Type-Options", "nosniff")
	}
	if h.Get("X-XSS-Protection") == "" {
		h.Set("X-XSS-Protection", "1; mode=block")
	}
	if h.Get("Referrer-Policy") == "" {
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	}
}

// SetHTTP3Available controls the Alt-Svc advertisement. Clients remember it for 30 days,
// so a process must not advertise a QUIC listener it does not hold: during an update the
// replacement serves TCP while it waits for the UDP port.
func (p *Proxy) SetHTTP3Available(available bool) {
	p.http3Available.Store(available)
}

// DeleteACMEChallenge removes an HTTP-01 ACME challenge token after validation completes.
func (p *Proxy) DeleteACMEChallenge(token string) {
	p.acmeMu.Lock()
	delete(p.acmeChallenges, token)
	p.acmeMu.Unlock()
	log.Printf("ACME HTTP-01 challenge token removed: %.8s...", token)
}

// SetACMEChallenge stores an HTTP-01 ACME challenge token for Let's Encrypt validation.
// The token is served at /.well-known/acme-challenge/{token} over HTTP and HTTPS.
func (p *Proxy) SetACMEChallenge(token, keyAuthorization string) {
	p.acmeMu.Lock()
	p.acmeChallenges[token] = keyAuthorization
	p.acmeMu.Unlock()
	log.Printf("ACME HTTP-01 challenge token set: %.8s...", token)
}

// SetSocketRoot names the directory that holds app sockets. Empty, the default,
// keeps every backend on TCP. Call it before the first UpdateConfig.
func (p *Proxy) SetSocketRoot(root string) {
	p.sockets.setRoot(root)
}

func (p *Proxy) UpdateConfig(domains map[string]config.Website, globalSSL *config.SSL, tunnels []config.Tunnel, memory *config.Memory) {
	p.sockets.update(domains)
	var known map[string]customPage
	if pages := p.errorPages.Load(); pages != nil {
		known = *pages
	}
	pages := loadErrorPages(domains, known)
	p.errorPages.Store(&pages)

	p.mu.Lock()
	p.domains = domains
	p.domainLabels = maxLabels(domains)
	p.globalSSL = globalSSL
	p.sslCache = make(map[certID]*tls.Certificate)
	p.ocspCache = make(map[certID]*ocspCacheEntry) // Clear OCSP cache on config update
	p.certGen++
	p.mu.Unlock()

	// Update tunnel connections outside main lock (TunnelManager has its own mutex)
	if tunnels != nil {
		p.tunnel.UpdateConfig(tunnels)
	}

	// Update cache memory limits from Node.js-provided host memory info
	if memory != nil && memory.Total > 0 {
		p.cache.UpdateMemory(memory.Total, memory.Used)
	}

	p.reauthorizeLive()
}

func (p *Proxy) director(req *http.Request) {
	stripForwardingHeaders(req.Header)

	host := req.Host
	if strings.Contains(host, ":") {
		host, _, _ = net.SplitHostPort(host)
	}

	p.mu.RLock()
	website, exists := p.resolveDomain(host)
	p.mu.RUnlock()

	if !exists {
		return
	}

	req.URL.Scheme = "http"
	req.URL.Host = backendAddr(website)

	remoteIP, _, err := net.SplitHostPort(req.RemoteAddr)
	if err != nil {
		remoteIP = ""
	}
	setConnectionHeaders(req, remoteIP, req.TLS != nil, website.Key)

	if state := clientAuthFrom(req); state != nil {
		applyClientAuthHeaders(req, state, time.Now())
	}
}

// stripForwardingHeaders removes everything an app could read as a statement
// about the connection, so only what setConnectionHeaders writes reaches it.
func stripForwardingHeaders(h http.Header) {
	for _, header := range mtls.Headers {
		h.Del(header)
	}
	for _, header := range proxysig.Headers {
		h.Del(header)
	}
	for _, header := range []string{
		"X-Odac-Websocket", "X-Forwarded-For", "X-Real-IP", "X-Forwarded-Proto", "Proxy",
		"Client-IP", "X-Remote-IP", "X-Remote-Addr", "X-Client-IP", "X-Originating-IP",
	} {
		h.Del(header)
	}

	if h.Get("X-Request-ID") == "" {
		uuid := make([]byte, 16)
		if _, err := rand.Read(uuid); err == nil {
			h.Set("X-Request-ID", hex.EncodeToString(uuid))
		}
	}
}

// setConnectionHeaders tells the app who is connecting, signed with its key.
// The proxy and the tunnel agent both forward through it, so an app sees one
// contract whichever way a request arrived. req.URL must already be final,
// since its request URI is signed.
func setConnectionHeaders(req *http.Request, remoteIP string, ssl bool, key string) {
	if _, ok := req.Header["User-Agent"]; !ok {
		req.Header.Set("User-Agent", "")
	}

	if remoteIP != "" {
		req.Header.Set("X-Forwarded-For", remoteIP)
		req.Header.Set(proxysig.HeaderRemoteAddress, remoteIP)
		req.Header.Set("X-Real-IP", remoteIP)
	}

	req.Header.Set("X-Forwarded-Host", req.Host)

	if ssl {
		req.Header.Set(proxysig.HeaderSSL, "true")
		req.Header.Set("X-Forwarded-Proto", "https")
	} else {
		req.Header.Set("X-Forwarded-Proto", "http")
	}

	if key != "" {
		req.Header.Set(proxysig.HeaderSignature, proxysig.Connection{
			Host:          req.Host,
			Method:        req.Method,
			RemoteAddress: remoteIP,
			SSL:           ssl,
			Timestamp:     time.Now().Unix(),
			URI:           req.URL.RequestURI(),
		}.Sign(key))
	}

	if isWebSocketUpgrade(req.Header) {
		req.Header.Set("X-Odac-Websocket", "true")
	}
}

// isWebSocketUpgrade reads Connection and Upgrade as token lists: Firefox sends
// "Connection: keep-alive, Upgrade", and a whole-value match sent it through the cache
// writers, which cannot switch protocols.
func isWebSocketUpgrade(h http.Header) bool {
	return httpguts.HeaderValuesContainsToken(h["Connection"], "upgrade") &&
		httpguts.HeaderValuesContainsToken(h["Upgrade"], "websocket")
}

func (p *Proxy) resolveDomain(host string) (config.Website, bool) {
	_, site, ok := p.lookupDomain(host)
	return site, ok
}

// maxHostBytes is the longest DNS name. No record key is longer, so a longer Host is
// refused before any lookup.
const maxHostBytes = 253

// maxLabels returns the most labels any key of domains has. A parent with more labels
// than that cannot be a key, nor can its "*." form.
func maxLabels(domains map[string]config.Website) int {
	n := 0
	for k := range domains {
		n = max(n, strings.Count(k, ".")+1)
	}
	return n
}

// lookupDomain is resolveDomain that also names the record it matched. p.mu must be held.
//
// It runs on every request with a Host the client chose, so it is linear in the host: the
// host is capped at maxHostBytes, parents are substrings rather than joined copies, and the
// walk starts at the first parent short enough to be a key. A 32 KB Host of single-letter
// labels used to cost tens of thousands of joins before the request was refused.
func (p *Proxy) lookupDomain(host string) (string, config.Website, bool) {
	if len(host) > maxHostBytes {
		return "", config.Website{}, false
	}
	if site, ok := p.domains[host]; ok {
		return host, site, true
	}

	if p.domainLabels == 0 {
		return "", config.Website{}, false
	}
	// Parent i (1-based) is host after its i-th dot and has labels-i labels.
	labels := strings.Count(host, ".") + 1
	i, rest := 1, host
	if first := labels - p.domainLabels; first > 1 {
		// The first parent worth a lookup is the last domainLabels labels.
		end := len(host)
		for range p.domainLabels {
			end = strings.LastIndexByte(host[:end], '.')
		}
		i, rest = first, host[end+1:]
	} else {
		dot := strings.IndexByte(host, '.')
		if dot < 0 {
			return "", config.Website{}, false
		}
		rest = host[dot+1:]
	}
	for ; ; i++ {
		parent := rest
		// A *.x record exists when x itself is not registered for the same app.
		// It covers one label, the same reach as its certificate.
		if i == 1 {
			if site, ok := p.domains["*."+parent]; ok {
				return "*." + parent, site, true
			}
		}
		if site, ok := p.domains[parent]; ok {
			return parent, site, true
		}
		dot := strings.IndexByte(rest, '.')
		if dot < 0 {
			return "", config.Website{}, false
		}
		rest = rest[dot+1:]
	}
}

// Site names the domain record a host routes to, "" when none does. host must be
// normalized as ServeHTTP normalizes it (analytics.NormalizeHost). It implements
// analytics.SiteResolver: analytics attributes a request to the record the proxy
// routed it by, and resolves it off the request goroutine.
func (p *Proxy) Site(host string) string {
	p.mu.RLock()
	key, _, _ := p.lookupDomain(host)
	p.mu.RUnlock()
	return key
}

// SetCapture makes tunnels connected from now on record their requests in c. The public
// listeners are wrapped by the caller (Capture.Wrap) instead, around the firewall. Call
// it before the first UpdateConfig.
func (p *Proxy) SetCapture(c *analytics.Capture) {
	p.tunnel.setCapture(c)
}

// setEdgeHeaders writes the headers that describe this proxy rather than the app, replacing
// whatever the app sent. It runs where a final response is produced: ReverseProxy clears the
// writer's headers after forwarding a backend 1xx, so setting them any earlier loses them.
func (p *Proxy) setEdgeHeaders(h http.Header, r *http.Request) {
	if r.TLS == nil {
		return
	}
	host := r.Host
	if strings.Contains(host, ":") {
		host, _, _ = net.SplitHostPort(host)
	}
	if net.ParseIP(host) == nil && host != "localhost" {
		h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains; preload")
	}
	if state := clientAuthFrom(r); p.http3Available.Load() && (state == nil || !state.tcpOnly) {
		h.Set("Alt-Svc", altSvcHTTP3)
	}
}

// errorHandler answers a request the app could not. It must always write something: a
// handler that returns silently is answered with an empty 200 by the server.
func (p *Proxy) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	revoked := errors.Is(context.Cause(r.Context()), errClientAuthEnded)
	if errors.Is(err, context.Canceled) && !revoked {
		return // the client is gone
	}

	id := r.Header.Get("X-Request-ID")
	log.Printf("Proxy error for %s (request %s): %v", logSafe(r.Host), logSafe(id), err)
	p.setEdgeHeaders(w.Header(), r)
	host := requestHost(r)
	p.mu.RLock()
	site, _ := p.resolveDomain(host)
	p.mu.RUnlock()
	kind := upstreamFailure(err)
	if revoked {
		kind = errorpage.CertificateRequired
	}
	p.writeError(w, r, host, site, kind, errorpage.Options{RequestID: id})
}

// upstreamFailure tells an app that cannot be reached from one that is too slow and one
// that broke the exchange. The dial is checked first because a dial can time out too,
// and an app nobody can connect to is down rather than slow.
func upstreamFailure(err error) errorpage.Kind {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return errorpage.Unavailable
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return errorpage.Timeout
	}
	return errorpage.BadGateway
}

// Tunnel returns the tunnel manager for lifecycle management.
func (p *Proxy) Tunnel() *TunnelManager {
	return p.tunnel
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.Host = strings.ToLower(r.Host)
	host := r.Host
	if strings.Contains(host, ":") {
		host, _, _ = net.SplitHostPort(host)
	}

	// 0-RTT (Early Data) Security Check
	// If the TLS handshake is not complete, this request was sent via 0-RTT (Early Data).
	// RFC 8446 states that 0-RTT data is subject to Replay Attacks.
	// Therefore, we MUST NOT allow non-idempotent methods (like POST, PUT, DELETE) over 0-RTT.
	if r.TLS != nil && !r.TLS.HandshakeComplete {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions, "QUERY":
			// Safe methods are allowed in 0-RTT.
			// QUERY (RFC 9789) is defined as safe and idempotent, so it is replay-safe
			// like GET despite carrying a request body. No http.Method* constant exists yet.
		default:
			// Risky methods MUST be rejected or retried with confirmed handshake (1-RTT)
			// HTTP 425 (Too Early) tells the client to retry after handshake completion.
			w.WriteHeader(http.StatusTooEarly)
			return
		}
	}

	// ACME HTTP-01 Challenge Intercept
	// Serve challenge responses BEFORE any redirect, host validation or client certificate check.
	// Let's Encrypt validates domain ownership via GET http://{domain}/.well-known/acme-challenge/{token}
	// and follows redirects. A CDN that upgrades visitors to HTTPS fetches the token from :443, so
	// TLS requests are answered too. Only a token ODAC is serving right now matches.
	if strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
		token := strings.TrimPrefix(r.URL.Path, "/.well-known/acme-challenge/")
		if token != "" {
			p.acmeMu.RLock()
			keyAuth, exists := p.acmeChallenges[token]
			p.acmeMu.RUnlock()
			if exists {
				w.Header().Set("Content-Type", "text/plain")
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(keyAuth))
				return
			}
		}
	}

	// Remove www.
	if strings.HasPrefix(host, "www.") {
		host = host[4:]
	}

	p.mu.RLock()
	website, exists := p.resolveDomain(host)
	// Check SSL availability (Site-specific or Global)
	hasSSL := (website.Cert.SSL.Key != "" && website.Cert.SSL.Cert != "") ||
		(p.globalSSL != nil && p.globalSSL.Key != "" && p.globalSSL.Cert != "")
	p.mu.RUnlock()

	// Security: Strict Host Validation
	// If the host is not in our configuration, drop the connection immediately (Status 444).
	// This prevents IP-based scanners from fingerprinting the server. The exception is a
	// browser opening a real domain name: its owner pointed DNS here, and a closed
	// connection would not tell them that no app is connected to it yet.
	if !exists {
		if netutil.IsHostname(host) && errorpage.AcceptsHTML(r) {
			// No edge headers: HSTS would set a policy for a domain ODAC does not serve.
			errorpage.Write(w, r, errorpage.UnknownDomain, errorpage.Options{Domain: host})
			return
		}
		debugLog("[SECURITY] Unknown host '%s' - rejecting request (anti-scan)", host)
		dropConnection(w)
		return
	}

	r, releaseClientAuth, handled := p.gateClientAuth(w, r, host, website, hasSSL)
	if handled {
		return
	}
	defer releaseClientAuth()
	identified := presentsClientCert(r)

	// Security: Prevent Domain Fronting (SNI Mismatch)
	// If TLS SNI exists but Host header differs significantly, it might be an attack.
	// We allow case-insensitive match.
	if r.TLS != nil && r.TLS.ServerName != "" && !strings.EqualFold(r.TLS.ServerName, host) {
		debugLog("[SECURITY] Host header '%s' mismatch with SNI '%s', possible domain fronting", host, r.TLS.ServerName)
		// Option: Return 421 Misdirected Request, or just 403.
		// For strict security, we should reject.
		// However, to support wildcard certs nicely, we just log for now as 'website' resolution handled wildcard logic.
	}

	// Security: Force HTTPS if SSL is configured and available
	// Exception: Do not force HTTPS for IPs and localhost
	isIP := net.ParseIP(host) != nil
	isLocalhost := host == "localhost"

	if r.TLS == nil && hasSSL && !isIP && !isLocalhost {
		targetHost := r.Host
		if strings.Contains(targetHost, ":") {
			targetHost, _, _ = net.SplitHostPort(targetHost)
		}
		url := "https://" + targetHost + r.URL.RequestURI()
		http.Redirect(w, r, url, http.StatusMovedPermanently)
		return
	}

	// Before the caches and early hints: a stopped app must not look half alive.
	if website.Offline {
		p.setEdgeHeaders(w.Header(), r)
		p.writeError(w, r, host, website, errorpage.Unavailable, errorpage.Options{})
		return
	}

	// Compression negotiation
	acceptEncoding := r.Header.Get("Accept-Encoding")
	var encoding string

	var wantsZstd, wantsBr, wantsGzip bool
	for _, v := range strings.Split(acceptEncoding, ",") {
		v = strings.TrimSpace(v)
		parts := strings.SplitN(v, ";", 2)
		enc := parts[0]

		// Respect q=0, which means "not acceptable"
		if len(parts) > 1 && strings.Contains(parts[1], "q=0") {
			continue
		}

		switch enc {
		case "zstd":
			wantsZstd = true
		case "br":
			wantsBr = true
		case "gzip":
			wantsGzip = true
		}
	}

	// Priority: zstd > br > gzip
	if wantsZstd {
		encoding = "zstd"
	} else if wantsBr {
		encoding = "br"
	} else if wantsGzip {
		encoding = "gzip"
	}

	// Skip compression for WebSocket connections
	isWebSocket := isWebSocketUpgrade(r.Header)

	// ── 103 Early Hints: send learned preload hints before proxying ──
	// HTTP/1.x is skipped: browsers act on 103 only over h2/h3, and some
	// HTTP/1.1 clients and middleboxes take an unexpected 1xx as the final response.
	if !identified && !isWebSocket && r.Method == http.MethodGet && r.ProtoMajor >= 2 {
		p.hints.Send(w, host, r.URL.Path)
	}

	// ── Smart Cache: Serve static assets from memory ──
	if !identified && !isWebSocket && IsCacheable(r) {
		if entry := p.cache.Get(host, r.URL.Path); entry != nil {
			p.setEdgeHeaders(w.Header(), r)
			if encoding != "" {
				cw := newCompressionResponseWriter(w, encoding)
				ServeFromCache(cw, r, entry)
				cw.Close()
			} else {
				ServeFromCache(w, r, entry)
			}
			if entry.ShouldRevalidate() {
				go p.revalidateCache(host, r, entry)
			}
			return
		}

		// Cache miss: proxy to backend but capture the response for caching.
		// cacheRecordWriter MUST wrap the compressionResponseWriter (not vice versa)
		// so it captures the raw uncompressed body from the backend.
		// Chain: backend → reverseProxy → cacheRecordWriter → compressionWriter → client
		crw := newCacheRecordWriter(w, encoding, cacheMaxFileSize)
		defer crw.Close()
		gen := p.cache.generation()
		p.reverseProxy.ServeHTTP(crw, r)

		// Store in cache if response was cacheable (runs inline, body already buffered)
		if crw.statusCode == http.StatusOK && crw.body.Len() > 0 && storeAllowedFor(r, crw.headers) {
			p.cache.storeUnlessPurged(gen, func() {
				p.cache.Put(host, r.URL.Path, crw.toFakeResponse(), crw.body.Bytes())
			})
		}
		return
	}

	// ── Page Cache: App-controlled HTML caching via X-Odac-Cache header ──
	if !identified && !isWebSocket && r.Method == http.MethodGet && r.URL.RawQuery == "" {
		if entry := p.pages.Get(host, r.URL.Path, r); entry != nil {
			p.setEdgeHeaders(w.Header(), r)
			if encoding != "" {
				cw := newCompressionResponseWriter(w, encoding)
				ServePageFromCache(cw, r, entry)
				cw.Close()
			} else {
				ServePageFromCache(w, r, entry)
			}
			if entry.ShouldRevalidate() {
				go p.revalidatePageCache(host, r, entry)
			}
			return
		}

		// Page cache miss: proxy to backend, capture response to check for X-Odac-Cache
		if r.Header.Get("Authorization") == "" {
			crw := newCacheRecordWriter(w, encoding, pageMaxBodySize)
			crw.pageOnly = true
			defer crw.Close()
			gen := p.cache.generation()
			p.reverseProxy.ServeHTTP(crw, r.WithContext(context.WithValue(r.Context(), pageRecordingKey{}, true)))

			// Check if backend opted in to page caching
			fakeResp := crw.toFakeResponse()
			if crw.pageTTL > 0 && IsPageCacheAllowed(fakeResp) && crw.body.Len() > 0 {
				p.cache.storeUnlessPurged(gen, func() {
					p.pages.Put(host, r.URL.Path, r, fakeResp, crw.body.Bytes(), crw.pageTTL)
				})
			}
			return
		}
	}

	// Use compression wrapper if supported (skip for WebSocket)
	if encoding != "" && !isWebSocket {
		cw := newCompressionResponseWriter(w, encoding)
		// Ensure compressor is closed to flush remaining bytes and write footer
		defer cw.Close()

		p.reverseProxy.ServeHTTP(cw, r)
		return
	}

	p.reverseProxy.ServeHTTP(w, r)
}

// compressionResponseWriter wraps http.ResponseWriter to handle compression
type compressionResponseWriter struct {
	w              http.ResponseWriter
	encoding       string
	compressor     io.WriteCloser
	wroteHeader    bool
	shouldCompress bool
	code           int
}

func newCompressionResponseWriter(w http.ResponseWriter, encoding string) *compressionResponseWriter {
	return &compressionResponseWriter{
		w:        w,
		encoding: encoding,
	}
}

// Unwrap lets http.ResponseController reach the connection, which ReverseProxy needs to
// switch protocols and to set deadlines.
func (cw *compressionResponseWriter) Unwrap() http.ResponseWriter {
	return cw.w
}

func (cw *compressionResponseWriter) Header() http.Header {
	return cw.w.Header()
}

func (cw *compressionResponseWriter) WriteHeader(code int) {
	if netutil.IsInterimStatus(code) {
		cw.w.WriteHeader(code)
		return
	}
	if cw.wroteHeader {
		return
	}
	cw.wroteHeader = true
	cw.code = code

	// Avoid double compression if backend already compressed the response
	if cw.Header().Get("Content-Encoding") != "" {
		cw.w.WriteHeader(code)
		return
	}

	contentType := cw.Header().Get("Content-Type")
	contentLengthStr := cw.Header().Get("Content-Length")

	var contentLength int64 = -1
	if contentLengthStr != "" {
		contentLength, _ = strconv.ParseInt(contentLengthStr, 10, 64)
	}

	// Skip compression for SSE (Server-Sent Events) streams
	isSSE := strings.HasPrefix(contentType, "text/event-stream")

	// Decide whether to compress based on type and size (skip for SSE)
	if isCompressible(contentType) && !isSSE && (contentLength == -1 || contentLength > 1024) {
		cw.Header().Del("Content-Length")
		if !strings.Contains(strings.ToLower(varyFields(cw.Header())), "accept-encoding") {
			cw.Header().Add("Vary", "Accept-Encoding")
		}

		// A 304 has no body for Content-Encoding to describe, but must keep the 200's Vary
		if code == http.StatusNotModified {
			cw.w.WriteHeader(code)
			return
		}
		cw.shouldCompress = true

		switch cw.encoding {
		case "zstd":
			cw.Header().Set("Content-Encoding", "zstd")
			w := zstdPool.Get().(*zstd.Encoder)
			w.Reset(cw.w)
			cw.compressor = w
		case "br":
			cw.Header().Set("Content-Encoding", "br")
			w := brotliPool.Get().(*brotli.Writer)
			w.Reset(cw.w)
			cw.compressor = w
		case "gzip":
			cw.Header().Set("Content-Encoding", "gzip")
			w := gzipPool.Get().(*gzip.Writer)
			w.Reset(cw.w)
			cw.compressor = w
		}
	}

	cw.w.WriteHeader(code)
}

func (cw *compressionResponseWriter) Write(b []byte) (int, error) {
	if !cw.wroteHeader {
		cw.WriteHeader(http.StatusOK)
	}

	if cw.shouldCompress && cw.compressor != nil {
		return cw.compressor.Write(b)
	}
	return cw.w.Write(b)
}

func (cw *compressionResponseWriter) Flush() {
	if cw.shouldCompress && cw.compressor != nil {
		switch w := cw.compressor.(type) {
		case *zstd.Encoder:
			w.Flush()
		case *brotli.Writer:
			w.Flush()
		case *gzip.Writer:
			w.Flush()
		}
	}
	if f, ok := cw.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (cw *compressionResponseWriter) Close() error {
	if !cw.shouldCompress || cw.compressor == nil {
		return nil
	}

	err := cw.compressor.Close()

	// Reset and return to pool
	switch w := cw.compressor.(type) {
	case *zstd.Encoder:
		w.Reset(io.Discard)
		zstdPool.Put(w)
	case *brotli.Writer:
		w.Reset(io.Discard)
		brotliPool.Put(w)
	case *gzip.Writer:
		w.Reset(io.Discard)
		gzipPool.Put(w)
	}

	return err
}

// isCompressible checks if the content type is suitable for compression
func isCompressible(contentType string) bool {
	// Clean up content type
	if idx := strings.Index(contentType, ";"); idx != -1 {
		contentType = contentType[:idx]
	}
	contentType = strings.TrimSpace(strings.ToLower(contentType))

	// Allowlist
	switch contentType {
	case "text/html", "text/css", "text/javascript", "application/javascript",
		"application/json", "application/xml", "image/svg+xml", "text/plain":
		return true
	}

	// Check prefixes
	if strings.HasPrefix(contentType, "text/") || strings.HasPrefix(contentType, "font/") {
		return true
	}

	return false
}

// certID names a key pair by its files. The certificate cache is keyed by it rather than
// by SNI: any number of names can resolve to one record, and a client picks the names.
type certID struct {
	cert, key string
}

// certCall is one load of a key pair that concurrent handshakes for it wait on.
type certCall struct {
	done chan struct{}
	gen  uint64
	cert *tls.Certificate
	err  error
}

// GetCertificate implements tls.Config.GetCertificate with OCSP Stapling support.
// OCSP Stapling eliminates the need for clients to contact the CA's OCSP responder,
// reducing handshake latency by ~100ms and improving privacy.
//
// Security: Strict SNI validation is enforced to prevent domain discovery attacks.
// Requests without SNI or with unknown SNI are rejected to prevent IP-based scanning
// (Shodan, Censys, etc.) from discovering which domains are hosted on this server.
//
// This runs before the client has done any work, so no disk or network I/O happens under
// p.mu: files load outside it, once per key pair, and the staple is fetched in the background.
func (p *Proxy) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	host := strings.ToLower(hello.ServerName)
	debugLog("[DEBUG] TLS Handshake for SNI: %s", host)

	// Security: Reject empty SNI to prevent IP-based domain discovery
	// Scanners like Shodan/Censys probe IPs directly without SNI
	if host == "" {
		debugLog("[DEBUG] SNI is empty - rejecting connection (anti-scan protection)")
		return nil, nil // Returns TLS alert: unrecognized_name
	}

	p.mu.RLock()
	website, exists := p.resolveDomain(host)

	// Security: Reject unknown SNI to prevent domain enumeration
	// Only serve certificates for explicitly configured domains
	if !exists {
		p.mu.RUnlock()
		debugLog("[DEBUG] Unknown SNI '%s' - rejecting connection (anti-scan protection)", host)
		return nil, nil // Returns TLS alert: unrecognized_name
	}

	// Use site-specific cert or fallback to global for KNOWN websites only
	var id certID
	if website.Cert.SSL.Key != "" && website.Cert.SSL.Cert != "" {
		id = certID{cert: website.Cert.SSL.Cert, key: website.Cert.SSL.Key}
	} else if p.globalSSL != nil && p.globalSSL.Key != "" && p.globalSSL.Cert != "" {
		id = certID{cert: p.globalSSL.Cert, key: p.globalSSL.Key}
	} else {
		p.mu.RUnlock()
		debugLog("[DEBUG] No cert available for known website %s", host)
		return nil, nil
	}

	gen := p.certGen
	if cert, ok := p.sslCache[id]; ok {
		if entry, hasOCSP := p.ocspCache[id]; hasOCSP &&
			time.Now().After(entry.expiresAt.Add(-1*time.Hour)) && entry.refreshing.CompareAndSwap(false, true) {
			go p.refreshOCSPStaple(id, cert, gen)
		}
		p.mu.RUnlock()
		return cert, nil
	}
	p.mu.RUnlock()

	return p.loadCertificate(id, gen)
}

// loadCertificate reads a key pair once for every handshake waiting on it. A load that a
// config push overtook is returned to its callers but not cached, since the push may have
// come with renewed files.
func (p *Proxy) loadCertificate(id certID, gen uint64) (*tls.Certificate, error) {
	p.certMu.Lock()
	if c, ok := p.certCalls[id]; ok && c.gen == gen {
		p.certMu.Unlock()
		<-c.done
		return c.cert, c.err
	}
	c := &certCall{done: make(chan struct{}), gen: gen}
	p.certCalls[id] = c
	p.certMu.Unlock()

	cert, err := tls.LoadX509KeyPair(id.cert, id.key)
	if err != nil {
		log.Printf("[ERROR] Failed to load SSL (Key: %s, Cert: %s): %v", id.key, id.cert, err)
		c.err = err
	} else {
		c.cert = &cert
		p.mu.Lock()
		if p.certGen == gen {
			p.sslCache[id] = c.cert
		}
		p.mu.Unlock()
	}

	p.certMu.Lock()
	if p.certCalls[id] == c {
		delete(p.certCalls, id)
	}
	p.certMu.Unlock()
	close(c.done)

	if c.cert != nil {
		go p.refreshOCSPStaple(id, c.cert, gen)
	}
	return c.cert, c.err
}

// fetchOCSP performs the network request and parsing for OCSP.
// It is safe to call without holding p.mu.
func (p *Proxy) fetchOCSP(cert *tls.Certificate) ([]byte, *time.Time, error) {
	if len(cert.Certificate) < 2 {
		return nil, nil, fmt.Errorf("certificate chain too short")
	}

	// Parse leaf and issuer certificates
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse leaf cert: %v", err)
	}

	issuer, err := x509.ParseCertificate(cert.Certificate[1])
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse issuer cert: %v", err)
	}

	if len(leaf.OCSPServer) == 0 {
		return nil, nil, fmt.Errorf("no OCSP server URL in cert")
	}

	ocspURL := leaf.OCSPServer[0]

	// Create OCSP request
	ocspReq, err := ocsp.CreateRequest(leaf, issuer, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create request: %v", err)
	}

	// Send POST request (more reliable than GET for large requests)
	resp, err := p.httpClient.Post(ocspURL, "application/ocsp-request", bytes.NewReader(ocspReq))
	if err != nil {
		return nil, nil, fmt.Errorf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("bad status %d", resp.StatusCode)
	}

	// Security: Limit response size to prevent OOM attacks (100KB max)
	// Typical OCSP responses are <4KB, so 100KB is a very safe upper bound.
	ocspResp, err := io.ReadAll(io.LimitReader(resp.Body, 100*1024))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read response: %v", err)
	}

	// Parse and validate OCSP response
	parsedResp, err := ocsp.ParseResponse(ocspResp, issuer)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse response: %v", err)
	}

	if parsedResp.Status != ocsp.Good {
		return nil, nil, fmt.Errorf("certificate status is not good: %d", parsedResp.Status)
	}

	return ocspResp, &parsedResp.NextUpdate, nil
}

// refreshOCSPStaple fetches a staple for a cached certificate and swaps in a copy that
// carries it. Handshakes already holding the old pointer keep it, so nothing is mutated.
func (p *Proxy) refreshOCSPStaple(id certID, cert *tls.Certificate, gen uint64) {
	ocspResp, nextUpdate, err := p.fetchOCSP(cert)

	p.mu.Lock()
	defer p.mu.Unlock()
	if entry, ok := p.ocspCache[id]; ok {
		entry.refreshing.Store(false)
	}
	if err != nil {
		debugLog("[DEBUG] OCSP: Fetch failed for %s: %v", id.cert, err)
		return
	}
	if p.certGen != gen || p.sslCache[id] != cert {
		return
	}

	newCert := *cert
	newCert.OCSPStaple = ocspResp
	p.sslCache[id] = &newCert
	p.ocspCache[id] = &ocspCacheEntry{
		response:  ocspResp,
		expiresAt: *nextUpdate,
	}
	debugLog("[DEBUG] OCSP: Stapled %s (valid until %s)", id.cert, nextUpdate.Format(time.RFC3339))
}

// ============================================================================
// Cache Recording Writer — captures backend response for cache storage
// ============================================================================

// cacheRecordWriter intercepts the backend response to capture the raw
// (uncompressed) body for cache storage, while optionally compressing
// the data sent to the client. This ensures the cache always stores raw
// bytes — any client can be served regardless of Accept-Encoding.
//
// Data flow: backend → cacheRecordWriter.Write(raw) → buffer(raw) + compress → client
type cacheRecordWriter struct {
	w            http.ResponseWriter
	body         bytes.Buffer
	compressor   *compressionResponseWriter // nil if no compression needed
	headers      http.Header
	limit        int           // Largest body the destination cache accepts
	pageOnly     bool          // Only an opted-in page can be stored, so nothing else is buffered
	pageTTL      time.Duration // Parsed X-Odac-Cache value (0 = no page caching)
	statusCode   int
	wroteHead    bool
	shouldBuffer bool // Only buffer body when response is potentially cacheable
}

func newCacheRecordWriter(w http.ResponseWriter, encoding string, limit int) *cacheRecordWriter {
	crw := &cacheRecordWriter{
		w:          w,
		limit:      limit,
		statusCode: http.StatusOK,
	}
	if encoding != "" {
		crw.compressor = newCompressionResponseWriter(w, encoding)
	}
	return crw
}

// Unwrap lets http.ResponseController reach the connection, as on compressionResponseWriter.
func (crw *cacheRecordWriter) Unwrap() http.ResponseWriter {
	return crw.w
}

func (crw *cacheRecordWriter) Header() http.Header {
	return crw.w.Header()
}

func (crw *cacheRecordWriter) WriteHeader(code int) {
	if netutil.IsInterimStatus(code) {
		crw.w.WriteHeader(code)
		return
	}
	if crw.wroteHead {
		return
	}
	crw.wroteHead = true
	crw.statusCode = code

	// Snapshot headers at write time for cache storage
	crw.headers = crw.w.Header().Clone()

	// Decide whether to buffer body before stripping internal headers
	if code == http.StatusOK && crw.bodyStorable() {
		crw.pageTTL = ParseTTL(crw.toFakeResponse())
		crw.shouldBuffer = crw.pageTTL > 0 || (!crw.pageOnly && cacheableContentType(crw.headers.Get("Content-Type")))
	}

	// Strip internal headers from client response and snapshot
	crw.w.Header().Del(pageCacheHeader)
	crw.headers.Del(pageCacheHeader)

	if crw.compressor != nil {
		crw.compressor.WriteHeader(code)
	} else {
		crw.w.WriteHeader(code)
	}
}

// bodyStorable rejects what the caches would refuse anyway before any of it is buffered.
func (crw *cacheRecordWriter) bodyStorable() bool {
	if isCompressedBody(crw.headers) {
		return false
	}
	length, err := strconv.ParseInt(crw.headers.Get("Content-Length"), 10, 64)
	return err != nil || length <= int64(crw.limit)
}

func (crw *cacheRecordWriter) Write(b []byte) (int, error) {
	if !crw.wroteHead {
		crw.WriteHeader(http.StatusOK)
	}

	// Only buffer when response is cacheable (avoids overhead for non-cached responses)
	if crw.shouldBuffer {
		if crw.body.Len()+len(b) > crw.limit {
			// The caches only know the body's length, so a partial one would pass as whole
			crw.shouldBuffer = false
			crw.body = bytes.Buffer{}
		} else {
			crw.body.Write(b)
		}
	}

	// Send to client (compressed if compressor is active, raw otherwise)
	if crw.compressor != nil {
		return crw.compressor.Write(b)
	}
	return crw.w.Write(b)
}

func (crw *cacheRecordWriter) Flush() {
	if crw.compressor != nil {
		crw.compressor.Flush()
		return
	}
	if f, ok := crw.w.(http.Flusher); ok {
		f.Flush()
	}
}

// Close flushes and returns the compressor to its pool.
func (crw *cacheRecordWriter) Close() {
	if crw.compressor != nil {
		crw.compressor.Close()
	}
}

// toFakeResponse creates a minimal http.Response for cache admission checks.
func (crw *cacheRecordWriter) toFakeResponse() *http.Response {
	return &http.Response{
		StatusCode: crw.statusCode,
		Header:     crw.headers,
	}
}

// ============================================================================
// Cache Revalidation — async background freshness check
// ============================================================================

// revalidateCache sends a conditional request to the backend to check if
// the cached asset has changed. If it has, the cache entry is updated.
// This runs in a background goroutine — the client already got the cached response.
func (p *Proxy) revalidateCache(host string, originalReq *http.Request, entry *cacheEntry) {
	defer entry.FinishRevalidation()
	gen := p.cache.generation()

	// Build a conditional request to the backend
	p.mu.RLock()
	website, exists := p.resolveDomain(host)
	p.mu.RUnlock()

	if !exists || website.Offline {
		return
	}

	targetURL := "http://" + backendAddr(website) + originalReq.URL.Path
	if originalReq.URL.RawQuery != "" {
		targetURL += "?" + originalReq.URL.RawQuery
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return
	}

	// Set conditional headers
	if entry.etag != "" {
		req.Header.Set("If-None-Match", entry.etag)
	}
	if entry.lastMod != "" {
		req.Header.Set("If-Modified-Since", entry.lastMod)
	}

	p.prepareRevalidation(req, originalReq)

	resp, err := p.revalidator.Do(req)
	if err != nil {
		debugLog("[Cache] Revalidation failed for %s%s: %v", host, originalReq.URL.Path, err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		// Asset unchanged — cache is still fresh, just update lastAccess
		debugLog("[Cache] Revalidated (304): %s%s", host, originalReq.URL.Path)
		return
	}

	if resp.StatusCode == http.StatusOK {
		// Asset changed — read new body and update cache
		body, err := io.ReadAll(io.LimitReader(resp.Body, cacheMaxFileSize+1))
		if err != nil || len(body) > cacheMaxFileSize {
			return
		}

		p.cache.storeUnlessPurged(gen, func() {
			p.cache.Put(host, originalReq.URL.Path, resp, body)
		})
		debugLog("[Cache] Revalidated (200, updated): %s%s", host, originalReq.URL.Path)
	}
}

// prepareRevalidation forwards a background check the way a client request is forwarded.
// An app that renders from X-Forwarded-Proto or the Host would otherwise answer with a
// different body, and every check would look like a content change.
func (p *Proxy) prepareRevalidation(req, originalReq *http.Request) {
	req.Host = originalReq.Host
	req.TLS = originalReq.TLS
	p.director(req)
}

// newRevalidator builds the client for background cache revalidation. Its TCP pool is
// separate from the main proxy transport to avoid interference with user traffic.
// Redirects are not followed: the target's body does not belong under the original URL.
func newRevalidator(sockets *socketBackends) *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: backendRouter{sockets: sockets, tcp: &http.Transport{
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 10,
			IdleConnTimeout:     30 * time.Second,
		}},
	}
}

// Cache returns the cache manager for external access (API purge, stats).
func (p *Proxy) Cache() *CacheManager {
	return p.cache
}

// Hints returns the early hints store for external access (API purge).
func (p *Proxy) Hints() *HintsStore {
	return p.hints
}

// Pages returns the page cache for external access (API purge).
func (p *Proxy) Pages() *PageCache {
	return p.pages
}

// revalidatePageCache sends a conditional request to check if a cached page changed.
// A 200 without X-Odac-Cache removes the entry. A 304 does not: it says the content is
// unchanged, and backends commonly leave custom headers off it.
func (p *Proxy) revalidatePageCache(host string, originalReq *http.Request, entry *pageEntry) {
	defer entry.FinishRevalidation()
	gen := p.cache.generation()

	p.mu.RLock()
	website, exists := p.resolveDomain(host)
	p.mu.RUnlock()

	if !exists || website.Offline {
		return
	}

	targetURL := "http://" + backendAddr(website) + originalReq.URL.Path

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return
	}

	if entry.etag != "" {
		req.Header.Set("If-None-Match", entry.etag)
	}
	if entry.lastMod != "" {
		req.Header.Set("If-Modified-Since", entry.lastMod)
	}

	// Copy Vary-relevant headers from original request so backend returns the right variant.
	// Accept-Encoding stays out: the transport only decodes the body when it asked itself,
	// and the cache stores raw bytes.
	if vary := varyFields(entry.headers); vary != "" {
		for _, field := range strings.Split(vary, ",") {
			field = strings.TrimSpace(field)
			if val := originalReq.Header.Get(field); val != "" && !strings.EqualFold(field, "Accept-Encoding") {
				req.Header.Set(field, val)
			}
		}
	}

	p.prepareRevalidation(req, originalReq)

	resp, err := p.revalidator.Do(req)
	if err != nil {
		debugLog("[PageCache] Revalidation failed for %s%s: %v", host, originalReq.URL.Path, err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		newTTL := ParseTTL(resp)
		if newTTL <= 0 || !IsPageCacheAllowed(resp) {
			p.pages.remove(entry)
			debugLog("[PageCache] Backend no longer cacheable: %s%s", host, originalReq.URL.Path)
			return
		}

		body, err := io.ReadAll(io.LimitReader(resp.Body, int64(pageMaxBodySize)+1))
		if err != nil || len(body) > pageMaxBodySize {
			return
		}

		// Feed Put the cookieless revalidation request (req), not originalReq:
		// the backend fetch above carried no cookies, so `body` is the
		// anonymous variant and is safe to cache. originalReq may be cookied,
		// which Put would (correctly) reject.
		p.cache.storeUnlessPurged(gen, func() {
			p.pages.Put(host, originalReq.URL.Path, req, resp, body, newTTL)
		})
		debugLog("[PageCache] Revalidated (200, updated): %s%s", host, originalReq.URL.Path)
	}
}
