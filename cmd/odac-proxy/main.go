package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"odac/internal/netutil"
	"odac/internal/proxy/analytics"
	"odac/internal/proxy/analytics/geoip"
	"odac/internal/proxy/analytics/useragent"
	"odac/internal/proxy/api"
	"odac/internal/proxy/config"
	"odac/internal/proxy/proxy"
	"odac/internal/report"

	"github.com/quic-go/quic-go"
)

// listen creates a net.Listener with SO_REUSEPORT support on Linux
func listen(network, address string) (net.Listener, error) {
	lc := net.ListenConfig{
		Control: netutil.SetSocketOptions,
	}
	return lc.Listen(context.Background(), network, address)
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	if home, err := os.UserHomeDir(); err == nil {
		if w, e := netutil.NewRotateWriter(filepath.Join(home, ".odac", "logs", "proxy.log"), 50*1024*1024); e == nil {
			log.SetOutput(w)
		}
	}
	if err := report.Capture(report.Proxy); err != nil {
		log.Printf("[WARN] Crash reports are unavailable: %v", err)
	}
	log.Println("Starting ODAC Proxy...")

	// Increase file descriptor limit
	var rLimit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rLimit); err == nil {
		rLimit.Cur = rLimit.Max
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &rLimit); err != nil {
			log.Printf("Error setting rlimit: %v", err)
		} else {
			log.Printf("File descriptor limit set to: %d", rLimit.Cur)
		}
	}
	// Optimize kernel parameters for high-performance networking
	// These functions contain internal checks to only run on Linux with appropriate permissions
	optimizeUDPBuffers()    // Larger UDP buffers for HTTP/3 (QUIC)
	optimizeTCPCongestion() // BBR congestion control + FQ qdisc

	// Initialize components
	cfg := config.Firewall{Enabled: true} // Default
	fw := proxy.NewFirewall(cfg)
	prx := proxy.NewProxy()
	fw.SetErrorWriter(prx.WriteError) // a refused visitor gets the domain's own page
	prx.SetSocketRoot(os.Getenv("ODAC_BACKEND_SOCKET_DIR"))

	// Analytics sees every answer, so it wraps the firewall: cache hits, redirects,
	// firewall refusals and dropped connections never reach ModifyResponse.
	capture := analytics.NewCapture(analytics.DefaultQueueSize)
	analyticsSettings := analytics.NewSettings()
	geo := geoip.New(log.Printf)
	geo.Start()
	collector := analytics.NewCollector(analyticsSettings, analytics.CollectorOptions{QueueDropped: capture.Dropped, Geo: geo})
	aggregator := analytics.NewAggregator(capture, analytics.Deps{
		Sites:  prx,
		Policy: analyticsSettings,
		Agents: useragent.New(0),
		Geo:    geo,
		Hasher: analytics.NewSalt(proxyStatePath("analytics_salt"), log.Printf),
		Visits: analytics.NewVisits(0),
		Sink:   collector,
	})
	aggregator.Start()
	prx.SetCapture(capture)

	// Stack middleware: Capture -> Firewall -> Proxy
	// We removed timeoutMiddleware because robust timeout handling is now done
	// via http.Transport (ResponseHeaderTimeout) and http.Server (IdleTimeout, ReadHeaderTimeout).
	handler := capture.Wrap(fw.Check(prx))

	// Check for Socket Environment Variable
	socketPath := os.Getenv("ODAC_SOCKET_PATH")

	var apiListener net.Listener
	var err error

	if socketPath != "" {
		// UNIX SOCKET MODE
		// Clean up old socket if exists
		if _, err := os.Stat(socketPath); err == nil {
			if err := os.Remove(socketPath); err != nil {
				log.Printf("Warning: Failed to remove old socket: %v", err)
			}
		}

		apiListener, err = net.Listen("unix", socketPath)
		if err != nil {
			log.Fatalf("Failed to start API listener on %s: %v", socketPath, err)
		}

		if err := os.Chmod(socketPath, 0660); err != nil {
			log.Printf("Warning: Failed to chmod socket: %v", err)
		}
		log.Printf("Control API listening on unix:%s", socketPath)

	} else {
		// TCP FALLBACK MODE (Windows or manual)
		apiListener, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			log.Fatalf("Failed to start API listener: %v", err)
		}

		apiPort := apiListener.Addr().(*net.TCPAddr).Port
		// CRITICAL: Print this specific line for Node.js to parse (Legacy/Windows mode)
		fmt.Printf("ODAC_PROXY_PORT=%d\n", apiPort)
		log.Printf("Control API listening on 127.0.0.1:%d", apiPort)
	}

	// Public-listener readiness — flipped to true after :80 / :443 bind succeeds.
	// Surfaced via the API's /ready endpoint so the Node.js Updater can confirm
	// the new container is actually accepting traffic before the old one releases
	// its overlap services. Without this, the handover races against the kernel
	// bind and produces a multi-second outage during zero-downtime updates.
	readiness := &api.Readiness{}

	apiServer := api.NewServer(prx, fw, readiness)
	apiServer.SetAnalytics(&analytics.Control{Settings: analyticsSettings, Collector: collector, Geo: geo})

	go func() {
		if err := netutil.ServeControl(apiListener, apiServer); err != nil {
			log.Fatalf("Control API failed: %v", err)
		}
	}()

	// Cleanup socket on exit if using socket
	if socketPath != "" {
		defer os.Remove(socketPath)
	}

	// Start HTTP Server (Port 80)
	httpServer := &http.Server{
		Handler:  handler,
		ErrorLog: createErrorLogger(),

		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       0,
		WriteTimeout:      0,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    32 << 10, // 32 KB limit for headers to prevent DoS
	}

	// Bind :80 synchronously so a failure is fatal immediately and so the
	// readiness flag flips before the goroutine schedules. The kernel accepts
	// connections into the listen backlog as soon as Listen() returns; Serve()
	// drains them. Flipping httpReady here is therefore the earliest correct
	// signal that the new container can serve traffic.
	httpListener, err := listen("tcp", ":80")
	if err != nil {
		log.Fatalf("HTTP listener failed: %v", err)
	}
	readiness.HTTP.Store(true)
	log.Println("HTTP listener bound on :80")

	go func() {
		log.Println("Starting HTTP server on :80")
		if err := httpServer.Serve(httpListener); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server failed: %v", err)
		}
	}()

	// Start HTTPS Server (Port 443)
	// ============================================================================
	// TLS PERFORMANCE & SECURITY OPTIMIZATION (Enterprise-Grade + Post-Quantum)
	// ============================================================================
	// 1. Post-Quantum: X25519MLKEM768 hybrid (ML-KEM-768 + X25519, NIST FIPS 203)
	//    - Protects against "Harvest Now, Decrypt Later" quantum attacks
	//    - Automatic fallback to X25519 for older clients
	// 2. Session Tickets: Stateless session resumption (1-RTT, ~50% latency ↓)
	// 3. Cipher Priority: AES-GCM for AES-NI CPUs, ChaCha20 fallback for ARM
	// 4. Renegotiation: Disabled to prevent CVE-2009-3555 class attacks
	// ============================================================================
	tlsConfig := &tls.Config{
		GetCertificate:     prx.GetCertificate,
		GetConfigForClient: prx.GetConfigForClient,
		NextProtos:         []string{"h3", "h2", "http/1.1"},
		MinVersion:         tls.VersionTLS12,

		// Session Resumption: Critical for reducing handshake latency
		// Go's TLS server automatically handles session tickets when SessionTicketsDisabled=false
		// This enables returning clients to resume sessions with 1-RTT instead of full handshake
		SessionTicketsDisabled: false,

		// Security: Disable TLS renegotiation to prevent CVE-2009-3555 class attacks
		// Client-initiated renegotiation can be used for DoS and MITM attacks
		// For a reverse proxy, there's no legitimate use case for renegotiation
		Renegotiation: tls.RenegotiateNever,

		// Curve Preferences: Post-quantum hybrid first, then classical curves
		// Order matters: most preferred first, client will use first mutually supported
		CurvePreferences: []tls.CurveID{
			tls.X25519MLKEM768, // Post-quantum hybrid: ML-KEM-768 + X25519 (NIST FIPS 203)
			tls.X25519,         // Classical fallback, ~40% faster than P-256
			tls.CurveP256,      // Widely compatible fallback
			tls.CurveP384,      // High-security fallback (slower)
		},

		// Cipher Suite Priority (TLS 1.2 only - TLS 1.3 uses its own fixed suites)
		// Order: ECDSA preferred (faster verification), RSA fallback
		// AES-GCM first for Intel/AMD with AES-NI, ChaCha20 for ARM/mobile
		PreferServerCipherSuites: true,
		CipherSuites: []uint16{
			// ECDSA suites (faster, requires ECDSA cert)
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256, // Fastest with AES-NI
			tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305, // ARM/mobile friendly

			// RSA suites (broader compatibility)
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305,
		},
	}

	prx.SetTLSBase(tlsConfig)

	httpsServer := &http.Server{
		Handler:   handler,
		TLSConfig: tlsConfig,
		ErrorLog:  createErrorLogger(),

		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       0,
		WriteTimeout:      0,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    32 << 10, // 32 KB limit for headers to prevent DoS
	}

	// Start HTTP/3 Server (UDP :443)
	h3TLSConfig := tlsConfig.Clone()
	h3TLSConfig.GetConfigForClient = prx.GetHTTP3ConfigForClient
	h3Service := proxy.NewHTTP3Service(proxy.NewHTTP3Server(":443", handler, h3TLSConfig), loadResetKey(), prx.SetHTTP3Available)
	h3Service.Start()

	// Same rationale as HTTP above: bind synchronously, flip readiness, then Serve.
	httpsListener, err := listen("tcp", ":443")
	if err != nil {
		log.Fatalf("HTTPS listener failed: %v", err)
	}
	readiness.HTTPS.Store(true)
	log.Println("HTTPS listener bound on :443")

	go func() {
		log.Println("Starting HTTPS server on :443")
		if err := httpsServer.Serve(tls.NewListener(httpsListener, tlsConfig)); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTPS server failed: %v", err)
		}
	}()

	// Wait for termination signal
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	<-c

	log.Println("ODAC Proxy shutting down gracefully...")

	// Graceful shutdown with timeout
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Shutdown all servers
	var wg sync.WaitGroup
	wg.Add(3)

	go func() {
		defer wg.Done()
		if err := httpServer.Shutdown(ctx); err != nil {
			log.Printf("HTTP server shutdown error: %v", err)
		}
	}()

	go func() {
		defer wg.Done()
		if err := h3Service.Stop(ctx); err != nil {
			log.Printf("HTTP/3 server shutdown error: %v", err)
		}
	}()

	go func() {
		defer wg.Done()
		if err := httpsServer.Shutdown(ctx); err != nil {
			log.Printf("HTTPS server shutdown error: %v", err)
		}
	}()

	// Wait for both shutdowns to complete
	wg.Wait()
	aggregator.Stop()
	geo.Stop()

	log.Println("ODAC Proxy stopped.")
}

// proxyStatePath names a file in the proxy's state directory (~/.odac/proxy), or "" when
// there is no home directory, which keeps that state in memory only.
func proxyStatePath(name string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".odac", "proxy", name)
}

// loadResetKey is best-effort like the rest of HTTP/3. Without a key the proxy still
// serves; clients just wait out the idle timeout after a restart instead of reconnecting.
func loadResetKey() *quic.StatelessResetKey {
	home, err := os.UserHomeDir()
	if err != nil {
		log.Printf("[WARN] HTTP/3 stateless resets disabled: %v", err)
		return nil
	}
	key, err := proxy.LoadStatelessResetKey(filepath.Join(home, ".odac", "proxy", "quic_reset.key"))
	if err != nil {
		log.Printf("[WARN] HTTP/3 stateless resets disabled: %v", err)
		return nil
	}
	return key
}

// optimizeUDPBuffers attempts to increase UDP buffer sizes for better QUIC performance.
// Standard Linux default is usually too low (~212KB), causing packet drops at high speeds.
// We target 2.5MB which is recommended for high-performance QUIC servers.
func optimizeUDPBuffers() {
	if runtime.GOOS != "linux" {
		return
	}

	const targetSize = 2500000 // ~2.5 MB

	params := []string{
		"/proc/sys/net/core/rmem_max",
		"/proc/sys/net/core/wmem_max",
	}

	for _, path := range params {
		// Read current value
		content, err := os.ReadFile(path)
		if err != nil {
			// Fail silently/warn only, as we might not have permissions (e.g. non-root)
			log.Printf("[WARN] Could not read kernel param %s: %v", path, err)
			continue
		}

		valStr := strings.TrimSpace(string(content))
		currentVal, err := strconv.Atoi(valStr)
		if err != nil {
			log.Printf("[WARN] Could not parse kernel param %s value '%s': %v", path, valStr, err)
			continue
		}

		if currentVal < targetSize {
			// Attempt to update
			err := os.WriteFile(path, []byte(strconv.Itoa(targetSize)), 0644)
			if err != nil {
				log.Printf("[WARN] Failed to auto-tune %s: %v. HTTP/3 performance might be limited.", path, err)
			} else {
				log.Printf("[INFO] Optimized Kernel Buffer: %s (%d -> %d) for HTTP/3", path, currentVal, targetSize)
			}
		} else {
			// Already optimized
			// log.Printf("[DEBUG] Kernel param %s is already sufficient (%d)", path, currentVal)
		}
	}
}

// optimizeTCPCongestion enables BBR congestion control algorithm for better throughput.
// BBR (Bottleneck Bandwidth and RTT) is Google's model-based congestion control that:
// - Measures actual bandwidth and RTT instead of relying on packet loss signals
// - Achieves 20-50% better throughput on high-latency links (intercontinental)
// - Handles packet loss gracefully (up to ~20% loss with minimal degradation)
// - Reduces bufferbloat by not filling intermediate buffers
// FQ (Fair Queue) qdisc is required for BBR to function optimally.
//
// Note: This is a best-effort optimization. All errors are logged as warnings
// and the proxy continues to function normally. Safe for shared hosting.
func optimizeTCPCongestion() {
	if runtime.GOOS != "linux" {
		return
	}

	const congestionPath = "/proc/sys/net/ipv4/tcp_congestion_control"
	const qdiscPath = "/proc/sys/net/core/default_qdisc"
	const availablePath = "/proc/sys/net/ipv4/tcp_available_congestion_control"

	// Quick check: If BBR is already active, nothing to do
	currentCC, err := os.ReadFile(congestionPath)
	if err != nil {
		// Can't read - probably containerized without /proc access
		return
	}
	if strings.TrimSpace(string(currentCC)) == "bbr" {
		// BBR already active, nothing to do
		return
	}

	// Step 1: Check if BBR module is available
	available, err := os.ReadFile(availablePath)
	if err != nil {
		return
	}

	// Step 2: If BBR not in kernel, try to load the module (fails on OpenVZ/shared hosting)
	if !strings.Contains(string(available), "bbr") {
		if err := loadKernelModule("tcp_bbr"); err != nil {
			// Log specific error for debugging (is it permission? is it missing file?)
			log.Printf("[INFO] BBR unavailable. Kernel module load failed: %v", err)
			log.Printf("[INFO] Using standard TCP congestion control")
			return
		}
		// Re-check after loading module
		var err error
		available, err = os.ReadFile(availablePath)
		if err != nil {
			log.Printf("[INFO] BBR module loaded but could not verify availability: %v, using standard TCP", err)
			return
		}
		if !strings.Contains(string(available), "bbr") {
			log.Printf("[INFO] BBR module loaded but not accepted by kernel, using standard TCP")
			return
		}
		log.Printf("[INFO] Loaded tcp_bbr kernel module")
	}

	// Step 3: Set FQ qdisc (required for BBR to work optimally)
	currentQdisc, _ := os.ReadFile(qdiscPath)
	if strings.TrimSpace(string(currentQdisc)) != "fq" {
		if err := os.WriteFile(qdiscPath, []byte("fq"), 0644); err == nil {
			log.Printf("[INFO] Set default_qdisc: %s -> fq", strings.TrimSpace(string(currentQdisc)))
		} else {
			// Can't set qdisc but BBR might still work with default qdisc
			log.Printf("[INFO] Could not set FQ qdisc, BBR may have reduced effectiveness")
		}
	}

	// Step 4: Enable BBR congestion control
	if err := os.WriteFile(congestionPath, []byte("bbr"), 0644); err == nil {
		log.Printf("[INFO] Enabled TCP BBR: %s -> bbr", strings.TrimSpace(string(currentCC)))
	} else {
		log.Printf("[INFO] Could not enable BBR, continuing with %s", strings.TrimSpace(string(currentCC)))
	}
}

// loadKernelModule attempts to load a kernel module using modprobe.
// This requires root/privileged access and /lib/modules mounted from host.
func loadKernelModule(moduleName string) error {
	cmd := exec.Command("modprobe", moduleName)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, string(output))
	}
	return nil
}
