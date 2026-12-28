package domains

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"odac/internal/api"
	"odac/internal/config"
	"odac/internal/logx"
)

// acmeOrderer is the client surface SSL drives — Acme.js's order(). The real
// implementation wraps golang.org/x/crypto/acme (acme.go); tests inject a
// fake, exactly like the jest suite mocks the Acme module.
type acmeOrderer interface {
	Order(o orderOpts) (string, error)
}

// orderOpts ports the options object of Acme.order(). The callbacks receive
// (identifier, challengeType, token, authValue) — authValue is the http-01
// key authorization or the dns-01 TXT value, computed by the client.
type orderOpts struct {
	ChallengeType   string
	CSR             []byte
	Domains         []string
	ChallengeCreate func(identifier, challengeType, token, authValue string) error
	ChallengeRemove func(identifier, challengeType, token, authValue string)
}

// sslRun is Node's cancellation context ({cancelled: boolean}).
type sslRun struct {
	ctx    context.Context
	cancel context.CancelFunc
	why    trigger
}

func newSSLRun(why trigger) *sslRun {
	ctx, cancel := context.WithCancel(context.Background())
	return &sslRun{ctx: ctx, cancel: cancel, why: why}
}

// trigger is what asked for a run.
type trigger int

const (
	// scheduled: the scan found a certificate missing, expiring or incomplete.
	scheduled trigger = iota
	// requested: the operator or a domain change asked. It lifts a hold, and the
	// backoff as far as the CA's hourly limit allows, since what failed before
	// may just have been repaired.
	requested
	// extension: the certificate is fine except for an optional name. The run
	// orders only if it gains one, and otherwise leaves no trace.
	extension
)

func (r *sslRun) isCancelled() bool { return r.ctx.Err() != nil }

// domainState is one #checked entry: SAN-check throttle, error backoff, CA
// rate limit and preflight hold.
type domainState struct {
	lastSanCheck  time.Time
	nextExtension time.Time // next check of the optional names left out

	errorCount   int       // orders that failed in a row
	offlineCount int       // failures in a row to reach the CA at all
	interval     time.Time // backoff: no new attempt before this instant
	lastFail     time.Time // the two latest failed orders, see shorten
	prevFail     time.Time
	nextProbe    time.Time // next preflight while the backoff runs
	proven       proof     // what preflights have seen working since the last success

	limitUntil time.Time // the CA's own wait, which nothing lifts

	// A held domain never reached the CA, so it is kept apart from the error
	// backoff: a hold costs nothing to lift and must not lengthen that one.
	holdCount  int
	holdUntil  time.Time // no new preflight before this instant
	holdReason string    // "" while not held
}

const (
	// failureWindow is the span of Let's Encrypt's limit of 5 failed validations
	// per name. An order fails at most twice for a name (HTTP-01, then DNS-01),
	// so two failed orders in it are safe and a third is not.
	failureWindow = time.Hour
	// probeEvery paces the preflight of a domain in backoff.
	probeEvery = 10 * time.Minute
	// limitFallback is the wait for a rate limit that names none.
	limitFallback = time.Hour
	// maxHold is the longest wait between two preflights of a held domain, and
	// so the longest a repaired DNS record goes unnoticed.
	maxHold = 30 * time.Minute
	// extendEvery paces the check of optional names a certificate goes without.
	extendEvery = 30 * time.Minute
	// keepNames is how long before its end a certificate may lose an optional
	// name it covers. Renewal starts weeks earlier, so an outage has time to pass
	// before it costs mail clients or visitors a working name.
	keepNames = 7 * 24 * time.Hour
	// certLifetime stands in for the lifetime of a certificate that cannot be read.
	certLifetime = 90 * 24 * time.Hour
)

// orderBackoff follows a failed order, the last step repeating: at most two in
// any hour, then a few a day. Let's Encrypt also pauses a name after 1152
// failures in a row, which a fixed half hour would reach within a month.
var orderBackoff = []time.Duration{10 * time.Minute, time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour}

// offlineBackoff follows a CA that could not be reached. No validation was
// spent, so it stays short.
var offlineBackoff = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute}

// step is the wait after the count-th failure in a row.
func step(schedule []time.Duration, count int) time.Duration {
	return schedule[min(max(count, 1), len(schedule))-1]
}

// failed records an order the CA may have counted against the domain, and keeps
// the next one out until failureWindow has room for it.
func (st *domainState) failed(now time.Time) {
	st.prevFail, st.lastFail = st.lastFail, now
	st.interval = later(st.interval, st.allowed())
}

// allowed is when failureWindow has room for another order.
func (st *domainState) allowed() time.Time {
	if st.prevFail.IsZero() {
		return time.Time{}
	}
	return st.prevFail.Add(failureWindow)
}

// shorten ends the backoff as soon as failureWindow has room for another order.
func (st *domainState) shorten() {
	if allowed := st.allowed(); allowed.Before(st.interval) {
		st.interval = allowed
	}
}

// liftHold makes the next run check at once and reports whether it was held.
func (st *domainState) liftHold() bool {
	held := st.holdReason != ""
	st.holdCount, st.holdUntil, st.holdReason = 0, time.Time{}, ""
	return held
}

// heldError ends a run whose preflight proved that no challenge can succeed.
type heldError struct{ reason string }

func (e *heldError) Error() string { return e.reason }

// offlineError is a failure before any order was placed.
type offlineError struct{ err error }

func (e *offlineError) Error() string { return e.err.Error() }
func (e *offlineError) Unwrap() error { return e.err }

// SSL is the SSL.js singleton: certificate lifecycle over config.domains.
type SSL struct {
	cfg     *config.Store
	log     *logx.Logger
	certDir string // <base>/cert/ssl — account key, per-domain key/crt pairs
	dns     DNSService
	proxy   ProxyService
	mail    MailService

	// newClient is Acme.create(); tests swap in a fake orderer.
	newClient func() (acmeOrderer, error)
	// preflight decides whether an order is worth placing; nil places it always.
	preflight reachChecker
	now       func() time.Time

	// bg tracks detached renewals (Node's un-awaited #ssl calls) so tests
	// can drain them deterministically.
	bg sync.WaitGroup

	mu         sync.Mutex
	checking   bool
	checked    map[string]*domainState
	processing map[string]*sslRun
	queued     map[string]bool
}

// acmeDirectory picks the ACME directory URL. ODAC_ACME_URL overrides it
// (no Node equivalent — Node hardcodes production). It exists for the 3.8
// staging host, where cert issue/renew must run for real against the Let's
// Encrypt staging endpoint without burning production rate limits. Unset in
// production.
func acmeDirectory() string {
	if url := os.Getenv("ODAC_ACME_URL"); url != "" {
		return url
	}
	return letsEncryptURL
}

// NewSSL wires the manager; certDir derives from the config base dir.
func NewSSL(cfg *config.Store, dns DNSService, proxy ProxyService, mail MailService) *SSL {
	s := &SSL{
		cfg:        cfg,
		log:        logx.New("SSL"),
		certDir:    filepath.Join(cfg.BaseDir(), "cert", "ssl"),
		dns:        dns,
		proxy:      proxy,
		mail:       mail,
		now:        time.Now,
		checked:    map[string]*domainState{},
		processing: map[string]*sslRun{},
		queued:     map[string]bool{},
	}
	directory := acmeDirectory()
	s.newClient = func() (acmeOrderer, error) {
		return newACMEClient(s.certDir, directory, nil, s.log)
	}
	if preflightEnabled(directory) {
		s.preflight = newPreflight(cfg, dns, proxy)
	}
	hardenCertDir(s.certDir)
	return s
}

// writeKeyFile writes a PEM private key with owner-only (0600) permissions.
// os.WriteFile applies its mode only when creating a new file, so an existing
// world-readable key rewritten in place would keep its old bits — the explicit
// Chmod makes the tightening unconditional.
func writeKeyFile(path, keyPEM string) error {
	if err := os.WriteFile(path, []byte(keyPEM), 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// hardenCertDir tightens permissions on the certificate directory (0700) and
// every private key it already holds (0600). Runs once at startup so keys
// issued by an earlier build — written world-readable — become owner-only
// immediately instead of waiting for their next renewal.
func hardenCertDir(certDir string) {
	if _, err := os.Stat(certDir); err != nil {
		return
	}
	_ = os.Chmod(certDir, 0o700)
	entries, err := os.ReadDir(certDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".key") {
			continue
		}
		_ = os.Chmod(filepath.Join(certDir, e.Name()), 0o600)
	}
}

func (s *SSL) spawn(fn func()) {
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		fn()
	}()
}

// Check runs on the system's 1s tick, porting check(): ensure the
// self-signed bootstrap cert, then renew any domain cert that is expired or
// past two thirds of its life and re-verify SAN coverage every 5 minutes.
// The scan itself runs detached — Node's tick never awaits check() — with
// the checking flag claimed synchronously so overlapping ticks skip.
func (s *SSL) Check() {
	s.mu.Lock()
	if s.checking || len(s.processing) > 0 || len(s.queued) > 0 {
		s.mu.Unlock()
		return
	}
	hasDomains := false
	s.cfg.View(func() {
		hasDomains = s.cfg.Get("domains") != nil
	})
	if !hasDomains {
		s.mu.Unlock()
		return
	}
	s.checking = true
	s.mu.Unlock()

	s.spawn(func() {
		defer func() {
			s.mu.Lock()
			s.checking = false
			s.mu.Unlock()
		}()
		s.self()
		s.scan()
	})
}

// scan is the domain loop of check(); renewals run sequentially like Node's
// awaited #ssl calls. Domains iterate sorted (Node: insertion order).
func (s *SSL) scan() {
	var names []string
	s.cfg.View(func() {
		domains, _ := s.cfg.Get("domains").(map[string]any)
		names = sortedKeys(domains)
	})

	for _, domain := range names {
		if domain == "localhost" || ipv4Re.MatchString(domain) {
			continue // Add gives these no certificate, and no CA would issue one
		}
		var skip bool
		var expiry float64
		var hasSSL bool
		s.cfg.View(func() {
			domains, _ := s.cfg.Get("domains").(map[string]any)
			record, _ := domains[domain].(map[string]any)
			if record == nil {
				skip = true
				return
			}
			if v, ok := record["cert"]; ok && v == false {
				skip = true // cert === false opts the domain out
				return
			}
			cert, _ := record["cert"].(map[string]any)
			ssl, _ := cert["ssl"].(map[string]any)
			if ssl != nil {
				hasSSL = true
				expiry, _ = ssl["expiry"].(float64)
			}
		})
		if skip {
			continue
		}

		if !hasSSL || float64(s.now().UnixMilli()) > expiry {
			s.ssl(domain)
			continue
		}

		// The rest reads the certificate file, so every 5 minutes per domain:
		// its age, then a SAN mismatch (missing subdomains).
		s.mu.Lock()
		st := s.stateLocked(domain)
		due := st.lastSanCheck.Add(5 * time.Minute).Before(s.now())
		if due {
			st.lastSanCheck = s.now()
		}
		s.mu.Unlock()
		if !due {
			continue
		}
		if s.renewalDue(domain, expiry) {
			s.ssl(domain)
			continue
		}
		switch missing, onlyOptional := s.checkSanMismatch(domain); {
		case missing && onlyOptional && s.preflight != nil:
			s.extend(domain)
		case missing:
			s.log.Log("Detected missing subdomains in SSL certificate for %s. Queuing renewal.", domain)
			s.ssl(domain)
		}
	}
}

// renewAt is when a certificate is due for renewal: after two thirds of its
// life, as Let's Encrypt recommends. A fixed number of days would renew too late
// or far too often as its certificates get shorter (90 days, 64 from February
// 2027, 45 from February 2028).
func renewAt(cert *x509.Certificate) time.Time {
	return cert.NotBefore.Add(cert.NotAfter.Sub(cert.NotBefore) / 3 * 2)
}

// renewalDue asks the certificate itself, because earlier versions recorded an
// expiry of 90 days whatever they were given. Only an unreadable file falls back
// to that record.
func (s *SSL) renewalDue(domain string, expiry float64) bool {
	cert, _, err := s.savedCert(domain)
	if err != nil {
		return s.now().Add(certLifetime / 3).After(time.UnixMilli(int64(expiry)))
	}
	return !s.now().Before(renewAt(cert))
}

// extend checks now and then whether the optional names a certificate goes
// without have become reachable.
func (s *SSL) extend(domain string) {
	s.mu.Lock()
	st := s.stateLocked(domain)
	due := !st.nextExtension.After(s.now())
	if due {
		st.nextExtension = s.now().Add(extendEvery)
	}
	s.mu.Unlock()
	if due {
		s.run(domain, extension)
	}
}

// errNoPEM is a certificate file without a certificate in it.
var errNoPEM = errors.New("no PEM block")

// savedCert reads the domain's current certificate. missing tells a file that is
// not there from one that cannot be parsed.
func (s *SSL) savedCert(domain string) (cert *x509.Certificate, missing bool, err error) {
	var certPath string
	s.cfg.View(func() {
		domains, _ := s.cfg.Get("domains").(map[string]any)
		record, _ := domains[domain].(map[string]any)
		cert, _ := record["cert"].(map[string]any)
		ssl, _ := cert["ssl"].(map[string]any)
		certPath, _ = ssl["cert"].(string)
	})
	if certPath == "" {
		return nil, true, os.ErrNotExist
	}
	raw, err := os.ReadFile(certPath)
	if err != nil {
		return nil, true, err
	}
	cert, err = parseLeaf(raw)
	return cert, false, err
}

// parseLeaf reads the first certificate of a PEM chain, the domain's own.
func parseLeaf(chain []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(chain)
	if block == nil {
		return nil, errNoPEM
	}
	return x509.ParseCertificate(block.Bytes)
}

// subdomains copies the record's subdomain list.
func (s *SSL) subdomains(domain string) []any {
	var out []any
	s.cfg.View(func() {
		domains, _ := s.cfg.Get("domains").(map[string]any)
		record, _ := domains[domain].(map[string]any)
		if subs, ok := record["subdomain"].([]any); ok {
			out = append([]any(nil), subs...)
		}
	})
	return out
}

// checkSanMismatch ports #checkSanMismatch: parse the saved cert and verify
// every expected name (domain + subdomains, wildcard-aware) is in its SANs.
// onlyOptional tells that nothing but optional names is missing, which a
// certificate issued without them shows for as long as it lives.
func (s *SSL) checkSanMismatch(domain string) (mismatch, onlyOptional bool) {
	cert, missing, err := s.savedCert(domain)
	if missing {
		return true, false // missing cert, needs generation
	}
	if err != nil {
		s.log.Error("Failed to parse certificate for SAN check for %s: %s", domain, err.Error())
		return false, false
	}

	expected := expectedNames(domain, s.subdomains(domain))
	onlyOptional = true
	for _, name := range expected {
		if !slices.Contains(cert.DNSNames, name) {
			mismatch = true
			onlyOptional = onlyOptional && optionalName(domain, name)
		}
	}
	if mismatch && !(onlyOptional && s.preflight != nil) {
		s.log.Log("SSL SAN Mismatch for %s. Expected: [%s], Found: [%s]",
			domain, strings.Join(expected, ", "), strings.Join(cert.DNSNames, ", "))
	}
	return mismatch, onlyOptional
}

// expectedNames builds the SAN list for a domain record: the domain itself
// plus each subdomain — except single-level subdomains already covered by a
// '*' wildcard entry (Let's Encrypt wildcards cover exactly one level).
func expectedNames(domain string, subdomains []any) []string {
	names := []string{domain}
	hasWildcard := listContains(subdomains, "*")
	for _, v := range subdomains {
		sub, _ := v.(string)
		if sub == "" {
			continue
		}
		if hasWildcard && sub != "*" && !strings.Contains(sub, ".") {
			continue
		}
		names = append(names, sub+"."+domain)
	}
	return names
}

// Renew ports renew(): resolve the domain (subdomain requests renew their
// parent), fire the detached generation, and answer immediately.
func (s *SSL) Renew(domainArg any) api.Result {
	domain, _ := domainArg.(string)
	if domain == "" {
		domain = str(domainArg)
	}

	if ipv4Re.MatchString(domain) {
		return api.Res(false, __("SSL renewal is not available for IP addresses."))
	}

	found := false
	s.cfg.View(func() {
		domains, _ := s.cfg.Get("domains").(map[string]any)
		if _, ok := domains[domain]; ok {
			found = true
			return
		}
		// A subdomain request renews the parent's cert.
		for _, key := range sortedKeys(domains) {
			record, _ := domains[key].(map[string]any)
			subs, _ := record["subdomain"].([]any)
			for _, v := range subs {
				if sub, _ := v.(string); sub != "" && sub+"."+key == domain {
					domain = key
					found = true
					return
				}
			}
		}
	})
	if !found {
		return api.Res(false, __("Domain %s not found.", domain))
	}

	target := domain
	s.spawn(func() { s.run(target, requested) })
	return api.Res(true, __("SSL certificate for domain %s renewed successfully.", domain))
}

// ssl is the scan's request for a certificate; see run.
func (s *SSL) ssl(domain string) { s.run(domain, scheduled) }

// run ports #ssl: single-flight per domain with cancellation. A second request
// marks the running one stale and queues a fresh generation, which is fired at
// the end. A domain that is backed off, held or rate limited no-ops, except
// that a backed-off one is probed now and then (see approve).
func (s *SSL) run(domain string, why trigger) {
	fresh := why == requested
	s.mu.Lock()
	if run, ok := s.processing[domain]; ok {
		if why == extension {
			s.mu.Unlock()
			return // whatever is running checks the optional names itself
		}
		run.cancel()
		s.queued[domain] = true
		s.mu.Unlock()
		s.log.Log("SSL generation for %s is outdated due to config change. Cancelling current run and queuing fresh generation.", domain)
		return
	}
	now := s.now()
	waiting := false
	if st := s.checked[domain]; st != nil {
		until := st.limitUntil
		if fresh && !until.After(now) {
			st.liftHold()
			st.shorten()
		}
		// No request shortens the backoff further, so a preflight would spend
		// queries on an order that cannot follow.
		if waiting = st.interval.After(now); waiting && (fresh || s.preflight == nil || st.proven&(provenHTTP|provenOnly) != 0 || st.nextProbe.After(now)) {
			until = later(until, st.interval)
		}
		if fresh && !until.After(now) {
			st.proven, st.nextProbe = 0, time.Time{}
		}
		if until.After(now) || st.holdUntil.After(now) {
			s.mu.Unlock()
			if fresh {
				s.log.Log("SSL certificate for %s can be requested again at %s. Asking earlier would exceed the certificate authority's limits.",
					domain, until.UTC().Format(time.RFC3339))
			}
			return
		}
	}
	run := newSSLRun(why)
	defer run.cancel()
	s.processing[domain] = run
	s.mu.Unlock()

	err := s.generate(domain, run, waiting)
	var held *heldError
	switch {
	case err == nil:
	case run.isCancelled():
		s.log.Log("SSL generation for %s cancelled during execution. Suppressing error backoff.", domain)
		s.recordCancelled(domain, err)
	case errors.As(err, &held):
		s.hold(domain, held.reason)
	default:
		s.handleSSLError(domain, err)
	}

	s.mu.Lock()
	delete(s.processing, domain)
	requeue := s.queued[domain]
	delete(s.queued, domain)
	s.mu.Unlock()
	if requeue {
		s.log.Log("Processing queued SSL generation for %s", domain)
		s.spawn(func() { s.run(domain, requested) })
	}
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// stateLocked returns the domain's entry, creating it. s.mu must be held.
func (s *SSL) stateLocked(domain string) *domainState {
	st := s.checked[domain]
	if st == nil {
		st = &domainState{}
		s.checked[domain] = st
	}
	return st
}

// approve decides whether a run whose preflight passed goes on to an order.
// Outside the backoff it always does. Inside it (waiting), only a route that is
// proven for the first time since the failures is news: the cause was found and
// repaired. A route that was already proven when the order failed is no reason,
// and neither is one that comes and goes, or a flapping site would keep ordering.
func (s *SSL) approve(domain string, seen proof, waiting bool) bool {
	s.mu.Lock()
	st := s.stateLocked(domain)
	held := st.liftHold()
	news := seen&^st.proven != 0
	st.proven |= seen
	if waiting {
		st.nextProbe = s.now().Add(probeEvery)
		if !news {
			s.mu.Unlock()
			return false
		}
		st.shorten()
	}
	ready := !st.interval.After(s.now())
	s.mu.Unlock()

	if held || waiting {
		s.log.Log("%s can be validated now, its SSL certificate is requested as soon as the limits allow.", domain)
	}
	return ready
}

// generate is the try body of #ssl: SAN list, preflight, client, key+CSR,
// order, save, with the cancellation checks between each stage. The preflight
// comes before the client because creating one already registers with the CA.
func (s *SSL) generate(domain string, run *sslRun, waiting bool) error {
	names := expectedNames(domain, s.subdomains(domain))

	challenges := []string{"http-01", "dns-01"}
	if hasWildcard(names) {
		challenges = []string{"dns-01"}
	}
	if s.preflight != nil {
		plan := challengePlan(run.ctx, s.preflight, domain, names)
		if run.isCancelled() {
			s.log.Log("SSL generation for %s cancelled during the reachability check.", domain)
			return nil
		}
		held, gain := s.compare(domain, plan)
		if run.why == extension && (held != "" || !gain) {
			return nil // the certificate in use is as good as it can be for now
		}
		if held != "" {
			return &heldError{reason: held}
		}
		if !s.approve(domain, plan.proven, waiting) {
			return nil
		}
		names, challenges = plan.names, plan.types
		for _, l := range plan.left {
			s.log.Log("SSL certificate for %s is requested without %s, which cannot be validated yet. It is added once it can. %s",
				domain, l.name, l.reason)
		}
	}

	client, err := s.newClient()
	if err != nil {
		return &offlineError{err: err}
	}

	if run.isCancelled() {
		s.log.Log("SSL generation for %s cancelled before CSR creation.", domain)
		return nil
	}

	keyPEM, signer, err := generateKeyPair()
	if err != nil {
		return err
	}
	csr, err := createCSR(names, signer)
	if err != nil {
		return err
	}

	s.log.Log("Requesting SSL certificate for domain %s...", domain)

	if run.isCancelled() {
		s.log.Log("SSL generation for %s cancelled before ACME request.", domain)
		return nil
	}

	cert, err := s.requestCertificate(client, csr, names, challenges, run)
	if err != nil {
		return err
	}

	if run.isCancelled() {
		s.log.Log("SSL generation for %s cancelled after ACME response. Discarding stale certificate.", domain)
		return nil
	}

	if cert == "" {
		return errors.New("no certificate returned")
	}
	return s.saveCertificate(domain, keyPEM, cert)
}

// compare weighs a plan against the certificate in use. held is why no order is
// worth placing now, and gain tells that the order adds a name.
func (s *SSL) compare(domain string, plan orderPlan) (held string, gain bool) {
	if len(plan.types) == 0 {
		return plan.held, false
	}
	cert, _, err := s.savedCert(domain)
	if err != nil {
		return "", true
	}
	requiredGain := false
	for _, name := range plan.names {
		if !slices.Contains(cert.DNSNames, name) {
			gain = true
			requiredGain = requiredGain || !optionalName(domain, name)
		}
	}
	// A required name is worth losing an optional one, a mere renewal is not
	// while there is time.
	until := cert.NotAfter.Add(-keepNames)
	if !requiredGain && s.now().Before(until) {
		for _, l := range plan.left {
			if slices.Contains(cert.DNSNames, l.name) {
				return fmt.Sprintf("%s (the current certificate still covers %s and is renewed without it after %s)",
					l.reason, l.name, until.UTC().Format(time.DateOnly)), gain
			}
		}
	}
	return "", gain
}

// requestCertificate places the order with each challenge type in turn until
// one succeeds: HTTP-01 first (fast, no nameserver delegation needed), DNS-01
// as the fallback, less whatever the preflight or a wildcard ruled out. A rate
// limit ends it, since the next type would ask for the same order again.
func (s *SSL) requestCertificate(client acmeOrderer, csr []byte, names, challenges []string, run *sslRun) (string, error) {
	var err error
	for i, challenge := range challenges {
		if i > 0 {
			s.log.Log("%s challenge failed: %s. Falling back to %s...",
				strings.ToUpper(challenges[i-1]), err.Error(), strings.ToUpper(challenge))
		}
		s.log.Log("Attempting SSL via %s challenge...", strings.ToUpper(challenge))
		var cert string
		if cert, err = s.acmeOrder(client, csr, names, challenge, run); err == nil {
			return cert, nil
		}
		if run.isCancelled() {
			return "", err // propagate cancellation, don't fall back
		}
		if _, limited := rateLimited(err); limited {
			return "", err
		}
	}
	return "", err
}

// acmeOrder ports #acmeOrder: run the order with challenge callbacks that
// push HTTP-01 tokens to the proxy and DNS-01 TXT records to the zone table.
func (s *SSL) acmeOrder(client acmeOrderer, csr []byte, names []string, challengeType string, run *sslRun) (string, error) {
	return client.Order(orderOpts{
		ChallengeType: challengeType,
		CSR:           csr,
		Domains:       names,
		ChallengeCreate: func(identifier, chalType, token, authValue string) error {
			if run.isCancelled() {
				return nil
			}
			switch chalType {
			case "http-01":
				s.log.Log("Creating HTTP-01 challenge for %s (token: %s...)", identifier, head(token, 8))
				if s.proxy == nil {
					return errors.New("Proxy process not running")
				}
				return s.proxy.SetACMEChallenge(token, authValue)
			case "dns-01":
				authzName := strings.TrimPrefix(identifier, "*.")
				s.log.Log("Creating DNS-01 challenge for %s", authzName)
				if s.dns != nil {
					s.dns.Record(map[string]any{
						"name":   "_acme-challenge." + authzName,
						"type":   "TXT",
						"value":  authValue,
						"ttl":    float64(100),
						"unique": true,
					})
				}
			}
			return nil
		},
		ChallengeRemove: func(identifier, chalType, token, authValue string) {
			switch chalType {
			case "http-01":
				s.log.Log("Removing HTTP-01 challenge for %s (token: %s...)", identifier, head(token, 8))
				if s.proxy != nil {
					s.proxy.DeleteACMEChallenge(token)
				}
			case "dns-01":
				authzName := strings.TrimPrefix(identifier, "*.")
				s.log.Log("Removing DNS-01 challenge for %s", authzName)
				if s.dns != nil {
					s.dns.Delete(map[string]any{
						"name":  "_acme-challenge." + authzName,
						"type":  "TXT",
						"value": authValue,
					})
				}
			}
		},
	})
}

// self ports #self: keep a self-signed bootstrap certificate (CN=Odac)
// alive for the proxy's default TLS context. Node used the `selfsigned`
// npm package; this is plain crypto/x509. The 1-day config expiry against
// a 365-day certificate is Node's own quirk, kept as-is (the cert is
// simply re-checked, and files that exist are reused).
func (s *SSL) self() {
	var key, cert string
	var expiry float64
	s.cfg.View(func() {
		ssl, _ := s.cfg.Get("ssl").(map[string]any)
		key, _ = ssl["key"].(string)
		cert, _ = ssl["cert"].(string)
		expiry, _ = ssl["expiry"].(float64)
	})
	if expiry > float64(s.now().UnixMilli()) && key != "" && cert != "" &&
		fileExists(key) && fileExists(cert) {
		return
	}

	s.log.Log("Generating self-signed SSL certificate...")
	keyPEM, certPEM, err := selfSigned("Odac", 365*24*time.Hour)
	if err != nil {
		s.log.Error("Failed to generate self-signed certificate: %s", err.Error())
		return
	}
	if err := os.MkdirAll(s.certDir, 0o700); err != nil {
		s.log.Error("Failed to generate self-signed certificate: %s", err.Error())
		return
	}
	keyFile := filepath.Join(s.certDir, "odac.key")
	crtFile := filepath.Join(s.certDir, "odac.crt")
	if err := writeKeyFile(keyFile, keyPEM); err != nil {
		s.log.Error("Failed to generate self-signed certificate: %s", err.Error())
		return
	}
	if err := os.WriteFile(crtFile, []byte(certPEM), 0o644); err != nil {
		s.log.Error("Failed to generate self-signed certificate: %s", err.Error())
		return
	}

	s.cfg.Mutate(func() {
		ssl, _ := s.cfg.Get("ssl").(map[string]any)
		if ssl == nil {
			ssl = map[string]any{}
		}
		ssl["key"] = keyFile
		ssl["cert"] = crtFile
		ssl["expiry"] = float64(s.now().UnixMilli() + 86400000)
		s.cfg.Set("ssl", ssl)
		s.cfg.Touch("ssl")
	})
}

// saveCertificate ports #saveCertificate: write the key/cert pair, update
// the domain record (with its real expiry), clear the mail TLS cache and
// sync the proxy so it reloads certificates. A failed write is an error, so it
// backs off: the next scan would otherwise order the same certificate again,
// and Let's Encrypt issues only five of those a week.
func (s *SSL) saveCertificate(domain, keyPEM, certPEM string) error {
	keyFile := filepath.Join(s.certDir, domain+".key")
	crtFile := filepath.Join(s.certDir, domain+".crt")
	if err := os.MkdirAll(s.certDir, 0o700); err != nil {
		return fmt.Errorf("certificate not saved: %w", err)
	}
	if err := writeKeyFile(keyFile, keyPEM); err != nil {
		return fmt.Errorf("certificate not saved: %w", err)
	}
	if err := os.WriteFile(crtFile, []byte(certPEM), 0o644); err != nil {
		return fmt.Errorf("certificate not saved: %w", err)
	}

	expiry := s.now().Add(certLifetime)
	if leaf, err := parseLeaf([]byte(certPEM)); err == nil {
		expiry = leaf.NotAfter
	} else {
		s.log.Error("Failed to read the expiry of the new certificate for %s: %s", domain, err.Error())
	}

	s.mu.Lock()
	delete(s.checked, domain) // success resets backoff + SAN throttle
	s.mu.Unlock()

	// Re-fetch the record inside the write lock — the domain may have been
	// deleted or replaced while the ACME order ran.
	saved := false
	s.cfg.Mutate(func() {
		domains, _ := s.cfg.Get("domains").(map[string]any)
		record, _ := domains[domain].(map[string]any)
		if record == nil {
			return
		}
		cert, _ := record["cert"].(map[string]any)
		if cert == nil {
			cert = map[string]any{}
			record["cert"] = cert
		}
		cert["ssl"] = map[string]any{
			"key":    keyFile,
			"cert":   crtFile,
			"expiry": float64(expiry.UnixMilli()),
		}
		s.cfg.Touch("domains")
		saved = true
	})
	if !saved {
		return nil // Node: !domainRecord → silent return
	}

	if s.mail != nil {
		s.mail.ClearSSLCache(domain)
	}
	if s.proxy != nil {
		s.proxy.SyncConfig()
	}

	s.log.Log("SSL certificate successfully generated and saved for domain %s", domain)
	return nil
}

// hold keeps a domain away from the CA until the next preflight: 1m, doubling
// up to maxHold. It logs only a reason it has not logged yet, since a parked
// domain would otherwise fill the log for as long as it exists.
func (s *SSL) hold(domain, reason string) {
	s.mu.Lock()
	st := s.stateLocked(domain)
	wait := maxHold
	if st.holdCount < 5 {
		wait = time.Minute << st.holdCount
	}
	st.holdCount++
	st.holdUntil = s.now().Add(wait)
	changed := st.holdReason != reason
	st.holdReason = reason
	s.mu.Unlock()

	if changed {
		s.log.Error(fmt.Sprintf("SSL certificate for %s not requested, validation cannot succeed yet. Checking again on its own. %s", domain, reason))
	}
}

// recordCancelled keeps what the CA counts from a run nobody waits for any more.
func (s *SSL) recordCancelled(domain string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.stateLocked(domain)
	if wait, limited := rateLimited(err); limited {
		st.limitUntil = s.now().Add(limitWait(wait, st.errorCount))
		return
	}
	var offline *offlineError
	if !errors.As(err, &offline) {
		st.failed(s.now())
	}
}

// limitWait is how long a rate limit is respected: exactly as long as the CA
// asked, or a cautious guess when it did not say.
func limitWait(asked time.Duration, errorCount int) time.Duration {
	if asked > 0 {
		return asked
	}
	return max(limitFallback, step(orderBackoff, errorCount))
}

// handleSSLError ports #handleSSLError: a wait by error class (rate limit, CA
// not reached, failed order), with class-specific log lines.
func (s *SSL) handleSSLError(domain string, err error) {
	asked, limited := rateLimited(err)
	var offline *offlineError
	now := s.now()

	s.mu.Lock()
	st := s.stateLocked(domain)
	var wait time.Duration
	var count int
	switch {
	case limited:
		st.errorCount++
		count, wait = st.errorCount, limitWait(asked, st.errorCount)
		st.limitUntil = now.Add(wait)
	case errors.As(err, &offline):
		st.offlineCount++
		count, wait = st.offlineCount, step(offlineBackoff, st.offlineCount)
		st.interval = now.Add(wait)
	default:
		st.errorCount++
		st.offlineCount = 0
		count, wait = st.errorCount, step(orderBackoff, st.errorCount)
		st.interval = now.Add(wait)
		st.failed(now)
		wait = st.interval.Sub(now)
	}
	st.nextProbe = now.Add(probeEvery)
	s.mu.Unlock()

	class := "Error"
	var dnsErr *net.DNSError
	switch {
	case limited:
		class = "Rate limit"
	case errors.As(err, &dnsErr) || errors.Is(err, syscall.ECONNREFUSED):
		class = "Network issue"
	}
	// logx.Error does no %-substitution (Node parity), so render first.
	s.log.Error(fmt.Sprintf("SSL request failed for domain %s (Attempt %d). Next retry in %ds. %s: %s",
		domain, count, int(wait/time.Second), class, err.Error()))
}

// selfSigned generates the ECDSA P-256 bootstrap certificate. It is a leaf,
// never a CA: an operator who trusts it to get past the warning must not be
// trusting a key that can sign for any name.
func selfSigned(commonName string, lifetime time.Duration) (keyPEM, certPEM string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return "", "", err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(lifetime),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return "", "", err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", err
	}
	keyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	certPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	return keyPEM, certPEM, nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// head is token.substring(0, n) without panicking on short tokens.
func head(s string, n int) string {
	if len(s) < n {
		return s
	}
	return s[:n]
}
