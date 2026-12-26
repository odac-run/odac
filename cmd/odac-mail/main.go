// ODAC Mail Server — High-performance SMTP and IMAP server.
//
// This binary is spawned by Node.js (server/src/Mail.js) as a child process,
// mirroring the architecture of the Go proxy (cmd/odac-proxy/main.go) and
// Go DNS (cmd/odac-dns/main.go).
//
// Communication with Node.js occurs via a Unix socket control API:
//
//	POST /config           → full configuration sync (domains, SSL, accounts)
//	POST /account          → create mail account
//	DELETE /account         → delete mail account
//	PUT /account/password  → update account password
//	GET /accounts          → list accounts for domain
//	POST /ssl/clear        → clear TLS context cache
//	GET /health            → liveness check
//
// The mail server listens on:
//
//	Port 25   — SMTP (plaintext with STARTTLS)
//	Port 143  — IMAP (plaintext with STARTTLS)
//	Port 465  — SMTP (implicit TLS)
//	Port 993  — IMAP (implicit TLS)
package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"odac/internal/mail/api"
	"odac/internal/mail/auth"
	"odac/internal/mail/blob"
	"odac/internal/mail/config"
	"odac/internal/mail/dkim"
	imapserver "odac/internal/mail/imap"
	smtpserver "odac/internal/mail/smtp"
	"odac/internal/mail/spam"
	"odac/internal/mail/storage"
	"odac/internal/mail/winmail"
	"odac/internal/netutil"
	"odac/internal/report"
)

// blobRoot resolves the directory holding verbatim messages, overridable with
// ODAC_MAIL_BLOB_DIR for deployments that keep bulk data off the config volume.
func blobRoot() string {
	if dir := os.Getenv("ODAC_MAIL_BLOB_DIR"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".odac", "mail", "objects")
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	if home, err := os.UserHomeDir(); err == nil {
		if w, e := netutil.NewRotateWriter(filepath.Join(home, ".odac", "logs", "mail.log"), 50*1024*1024); e == nil {
			log.SetOutput(w)
		}
	}
	if err := report.Capture(report.Mail); err != nil {
		log.Printf("[Mail] Crash reports are unavailable: %v", err)
	}
	log.Println("[Mail] Starting ODAC Mail Server...")

	// Increase file descriptor limit for high connection throughput
	var rLimit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rLimit); err == nil {
		rLimit.Cur = rLimit.Max
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &rLimit); err != nil {
			log.Printf("[Mail] Error setting rlimit: %v", err)
		} else {
			log.Printf("[Mail] File descriptor limit set to: %d", rLimit.Cur)
		}
	}

	// Initialize storage
	store, err := storage.NewStore("")
	if err != nil {
		log.Fatalf("[Mail] Failed to initialize database: %v", err)
	}
	defer store.Close()

	// Verbatim messages live next to the database, on the same bind-mounted
	// volume, so a message and the row referencing it are backed up together.
	blobs, err := blob.NewStore(blobRoot())
	if err != nil {
		log.Fatalf("[Mail] Failed to initialize message store: %v", err)
	}
	log.Printf("[Mail] Raw message store: %s", blobs.Root())

	// Content addressing means a blob outlives the row that created it once a
	// message is deleted; without this sweep the store grows without bound.
	sweeper := blob.NewSweeper(blobs, store)
	sweeper.Start()
	defer sweeper.Stop()

	// Initialize firewall
	fw := auth.NewFirewall()
	if os.Getenv("ODAC_MAIL_FIREWALL") == "false" {
		fw.Enabled = false
		log.Println("[Mail] WARNING: Firewall disabled via ODAC_MAIL_FIREWALL=false")
	}

	// Configuration state — updated atomically via control API
	var currentConfig config.Config
	var configMu sync.RWMutex

	onConfig := func(cfg config.Config) {
		configMu.Lock()
		currentConfig = cfg
		configMu.Unlock()
		log.Printf("[Mail] Configuration updated: %d domains", len(cfg.Domains))
	}

	// Expose config getter for SMTP/IMAP servers
	getConfig := func() config.Config {
		configMu.RLock()
		defer configMu.RUnlock()
		return currentConfig
	}

	// Start Control API
	apiSrv := api.NewServer(store, fw, onConfig)
	apiListener := startControlAPI(apiSrv)
	defer apiListener.Close()

	// Initialize DKIM signer
	dkimSigner := dkim.NewSigner(getConfig)

	// The durable outbound queue: accepted mail is written here before the
	// sender hears 250, and delivered, retried or bounced from here.
	queue := smtpserver.NewQueue(store, blobs, smtpserver.NewClient(getConfig, dkimSigner))
	queue.Start()
	defer queue.Stop()

	spamFilter := spam.New(getConfig, spam.ModeFromEnv(), spam.WithAccounts(
		func(ctx context.Context, email string) (bool, error) {
			account, err := store.AccountExists(ctx, email)
			return account != nil, err
		}))
	log.Printf("[Mail] Spam filter mode: %s", spamFilter.Mode())

	// winmail.dat is expanded into ordinary MIME parts for local mailboxes.
	var rewrite smtpserver.Rewrite
	if winmail.EnabledFromEnv() {
		rewrite = winmail.Expand
	}
	log.Printf("[Mail] winmail.dat conversion: %v", rewrite != nil)

	// Start SMTP Server (ports 25 and 465)
	smtpSrv := smtpserver.NewServer(store, blobs, fw, getConfig, queue, spamFilter, rewrite)
	smtpSrv.Start()
	defer smtpSrv.Stop()

	// Start IMAP Server (ports 143 and 993)
	imapSrv := imapserver.NewServer(store, blobs, fw, getConfig)
	imapSrv.Start()
	defer imapSrv.Stop()

	// Wire SSL cache clearing to both servers + DKIM key cache
	apiSrv.SetSSLClearCallback(func(domain string) {
		smtpSrv.ClearSSLCache(domain)
		imapSrv.ClearSSLCache(domain)
		dkimSigner.ClearCache(domain)
		log.Printf("[Mail] SSL/DKIM cache cleared for: %s", domain)
	})

	// mail.send queues like an SMTP submission and answers once it is stored.
	apiSrv.SetSendCallback(func(from, to string, body []byte) error {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return queue.Enqueue(ctx, from, []string{to}, body)
	})

	log.Println("[Mail] All servers started (SMTP: 25/465, IMAP: 143/993).")

	// Wait for termination signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	<-sigChan

	log.Println("[Mail] Shutting down gracefully...")

	// Graceful shutdown with timeout
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var wg sync.WaitGroup

	// Shutdown SMTP and IMAP servers and the outbound queue
	wg.Add(3)
	go func() {
		defer wg.Done()
		queue.Stop()
	}()
	go func() {
		defer wg.Done()
		smtpSrv.Stop()
	}()
	go func() {
		defer wg.Done()
		imapSrv.Stop()
	}()

	_ = ctx

	wg.Wait()
	log.Println("[Mail] ODAC Mail Server stopped.")
}

// startControlAPI starts the HTTP control API on a Unix socket or TCP fallback.
// Mirrors the proxy and DNS API listener setup for architectural consistency.
func startControlAPI(apiServer *api.Server) net.Listener {
	socketPath := os.Getenv("ODAC_MAIL_SOCKET_PATH")

	var listener net.Listener
	var err error

	if socketPath != "" {
		// Unix Socket Mode (Linux/macOS)
		if _, statErr := os.Stat(socketPath); statErr == nil {
			if removeErr := os.Remove(socketPath); removeErr != nil {
				log.Printf("[Mail] Warning: Failed to remove old socket: %v", removeErr)
			}
		}

		listener, err = net.Listen("unix", socketPath)
		if err != nil {
			log.Fatalf("[Mail] Failed to start API listener on %s: %v", socketPath, err)
		}

		if chmodErr := os.Chmod(socketPath, 0660); chmodErr != nil {
			log.Printf("[Mail] Warning: Failed to chmod socket: %v", chmodErr)
		}

		log.Printf("[Mail] Control API listening on unix:%s", socketPath)

		// Cleanup socket on exit
		go func() {
			c := make(chan os.Signal, 1)
			signal.Notify(c, os.Interrupt, syscall.SIGTERM)
			<-c
			os.Remove(socketPath)
		}()
	} else {
		// TCP Fallback Mode (Windows or manual override)
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			log.Fatalf("[Mail] Failed to start API listener: %v", err)
		}

		apiPort := listener.Addr().(*net.TCPAddr).Port
		// CRITICAL: Node.js parses this line for API port discovery
		fmt.Printf("ODAC_MAIL_PORT=%d\n", apiPort)
		log.Printf("[Mail] Control API listening on 127.0.0.1:%d", apiPort)
	}

	go func() {
		if err := netutil.ServeControl(listener, apiServer); err != nil {
			log.Printf("[Mail] Control API error: %v", err)
		}
	}()

	return listener
}
