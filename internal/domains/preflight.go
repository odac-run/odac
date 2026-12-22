package domains

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/miekg/dns"

	"odac/internal/config"
	"odac/internal/netutil"
)

// The preflight asks, before Let's Encrypt is involved, whether a challenge
// could succeed. It repeats what the validator does (fetch a token through the
// domain, read a TXT record through public DNS) instead of comparing addresses:
// behind Cloudflare or any other CDN the name never resolves to this server,
// and the requests arrive all the same.
//
// It runs from the server itself, so a failure is not always proof: a router
// may not loop the public address back, or a firewall may refuse this client
// only. Such results stay reachUnknown and must not stop an attempt.

// reachState is what a probe learned about one challenge type.
type reachState int

const (
	reachUnknown reachState = iota // no proof either way, so never a reason to refuse
	reachYes                       // the probe value came back
	reachNo                        // the validator is certain to fail too
)

// reachChecker is the preflight as SSL sees it; *preflight implements it. Both
// return one verdict per name, in the order of names.
type reachChecker interface {
	checkHTTP(ctx context.Context, names []string) []verdict
	checkDNS(ctx context.Context, names []string) []verdict
}

// preflightEnabled limits the preflight to Let's Encrypt, production and
// staging. A private CA (ODAC_ACME_URL) may validate names that exist only
// inside its network, which public DNS would call unreachable.
// ODAC_SSL_PREFLIGHT=off is the operator's way out if it is ever wrong.
func preflightEnabled(directory string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ODAC_SSL_PREFLIGHT"))) {
	case "off", "false", "0", "no":
		return false
	}
	u, err := url.Parse(directory)
	return err == nil && strings.HasSuffix(strings.ToLower(u.Hostname()), ".letsencrypt.org")
}

// proof is the set of challenge types a preflight saw working.
type proof uint8

const (
	provenHTTP proof = 1 << iota
	provenDNS
)

// orderPlan is the preflight's decision about one order.
type orderPlan struct {
	names  []string // names worth asking for
	left   []leftName
	types  []string // challenge types worth an order, in the order to try them
	held   string   // why there are none: every route is certain to fail
	proven proof
}

// leftName is an optional name the order goes without.
type leftName struct{ name, reason string }

// findings are one challenge type's verdicts by name.
type findings map[string]verdict

func newFindings(names []string, verdicts []verdict) findings {
	f := findings{}
	for i, name := range names {
		f[name] = verdicts[i]
	}
	return f
}

// of is the verdict for an order of names.
func (f findings) of(names []string) verdict {
	out := make([]verdict, len(names))
	for i, name := range names {
		out[i] = f[name]
	}
	return combine(out)
}

// optionalName reports whether name is one ODAC adds to every domain by itself.
// Whoever hosts DNS elsewhere often has no record for it, or points it to
// another server, and that must not cost the domain its certificate.
func optionalName(domain, name string) bool {
	return name == "www."+domain || name == "mail."+domain
}

// challengePlan decides what to ask for and how. Only proof of failure removes
// a type: an unknown result keeps it. An optional name is given up only when the
// order would fail because of it and would not without it.
func challengePlan(ctx context.Context, check reachChecker, domain string, names []string) orderPlan {
	var web, zone findings   // nil: not asked
	if !hasWildcard(names) { // HTTP-01 cannot validate one
		web = newFindings(names, check.checkHTTP(ctx, names))
		if web.of(names).reach == reachYes {
			return decide(names, web, nil)
		}
	}
	zone = newFindings(names, check.checkDNS(ctx, names))

	full := decide(names, web, zone)
	var required, optional []string
	for _, name := range names {
		if optionalName(domain, name) {
			optional = append(optional, name)
		} else {
			required = append(required, name)
		}
	}
	if full.proven != 0 || len(optional) == 0 {
		return full
	}
	base := decide(required, web, zone)
	switch {
	case len(base.types) == 0:
		return base // held for its own reasons, not for an optional name's
	case base.proven == 0 && len(full.types) > 0:
		return full // nothing says that the optional names are the problem
	}

	// All names of an order share its challenge type, so they are measured
	// against the required names' best route.
	route := web
	if web == nil || (base.proven&provenHTTP == 0 && (base.proven&provenDNS != 0 || web.of(required).reach == reachNo)) {
		route = zone
	}
	works := route.of(required).reach == reachYes
	var kept []string
	var left []leftName
	for _, name := range names {
		v := route[name]
		if optionalName(domain, name) && (v.reach == reachNo || (works && v.reach == reachUnknown && v.elsewhere)) {
			left = append(left, leftName{name: name, reason: v.reason})
			continue
		}
		kept = append(kept, name)
	}
	plan := decide(kept, web, zone)
	plan.left = left
	return plan
}

// decide is the plan for an order of exactly these names.
func decide(names []string, web, zone findings) orderPlan {
	plan := orderPlan{names: names}
	var http, dns verdict
	if web != nil {
		if http = web.of(names); http.reach != reachNo {
			plan.types = append(plan.types, "http-01")
		}
	}
	if zone != nil {
		dns = zone.of(names)
	}
	if zone == nil || dns.reach != reachNo {
		plan.types = append(plan.types, "dns-01")
	}
	switch {
	case http.reach == reachYes:
		plan.proven = provenHTTP
	case dns.reach == reachYes:
		plan.proven = provenDNS
	}
	if len(plan.types) == 0 {
		plan.held = "DNS-01: " + dns.reason
		if web != nil {
			plan.held = "HTTP-01: " + http.reason + "; " + plan.held
		}
	}
	return plan
}

// hasWildcard reports whether any name is a wildcard.
func hasWildcard(names []string) bool {
	return slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(n, "*.") })
}

// verdict is a reachState with the operator-facing reason for anything but reachYes.
type verdict struct {
	reach  reachState
	reason string
	// noRoute marks an IPv6 address this server cannot even try.
	noRoute bool
	// elsewhere marks an unknown result met at an address that is not this
	// server's. It is no proof, since only this client may have been refused.
	elsewhere bool
}

const (
	preflightTimeout     = 30 * time.Second // one whole probe, all names included
	preflightHTTPTimeout = 8 * time.Second  // one request, redirects included
	preflightDNSTimeout  = 3 * time.Second  // one query
	preflightParallel    = 8                // names probed at once
	preflightMaxAddrs    = 8                // addresses tried per name
	preflightHTTPTries   = 3                // a balancer may pick another origin first
	preflightRedirects   = 10               // Let's Encrypt's own limit
	preflightBody        = 4 << 10
	preflightQuorum      = 2 // resolvers that must agree before DNS says no
	preflightUserAgent   = "ODAC-SSL-Preflight"

	acmeHTTPPath  = "/.well-known/acme-challenge/"
	acmeTXTPrefix = "_acme-challenge."
)

// defaultResolvers are independent public resolvers. The host's own resolver is
// not used because it may see an internal view of the zone.
var defaultResolvers = []string{"1.1.1.1:53", "8.8.8.8:53", "9.9.9.9:53"}

// preflightResolvers returns the resolvers to ask: ODAC_SSL_RESOLVERS, a comma
// separated list of addresses with an optional port, or defaultResolvers.
func preflightResolvers() []string {
	var out []string
	for _, item := range strings.Split(os.Getenv("ODAC_SSL_RESOLVERS"), ",") {
		item = strings.TrimSpace(item)
		if addr, err := netip.ParseAddr(item); err == nil {
			out = append(out, netip.AddrPortFrom(addr, 53).String())
		} else if ap, err := netip.ParseAddrPort(item); err == nil {
			out = append(out, ap.String())
		}
	}
	if len(out) == 0 {
		return append(out, defaultResolvers...)
	}
	return out
}

// dnsExchanger sends one query to one resolver.
type dnsExchanger interface {
	Exchange(ctx context.Context, server string, m *dns.Msg) (*dns.Msg, error)
}

// dialFunc opens a connection to an ip:port the preflight has already vetted.
type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// netExchanger is the real dnsExchanger: UDP, then TCP for a truncated answer.
type netExchanger struct{}

func (netExchanger) Exchange(ctx context.Context, server string, m *dns.Msg) (*dns.Msg, error) {
	var lastErr error
	for range 2 { // one lost datagram must not read as a silent resolver
		in, _, err := (&dns.Client{Timeout: preflightDNSTimeout}).ExchangeContext(ctx, m, server)
		if err == nil && in.Truncated {
			in, _, err = (&dns.Client{Net: "tcp", Timeout: preflightDNSTimeout}).ExchangeContext(ctx, m, server)
		}
		if err == nil {
			return in, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

// preflight holds the probe's collaborators.
type preflight struct {
	cfg       *config.Store
	dns       DNSService
	proxy     ProxyService
	resolvers []string
	exchange  dnsExchanger
	dial      dialFunc
	retryWait time.Duration
}

func newPreflight(cfg *config.Store, dnsSvc DNSService, proxy ProxyService) *preflight {
	return &preflight{
		cfg:       cfg,
		dns:       dnsSvc,
		proxy:     proxy,
		resolvers: preflightResolvers(),
		exchange:  netExchanger{},
		dial:      (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		retryWait: time.Second,
	}
}

// checkHTTP reports for each name whether HTTP-01 can validate it. names must hold no
// wildcard, since HTTP-01 cannot validate one.
func (p *preflight) checkHTTP(ctx context.Context, names []string) []verdict {
	ctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()

	if p.proxy == nil {
		return slices.Repeat([]verdict{{reach: reachNo, reason: "the proxy is not running"}}, len(names))
	}
	token, value := probeValue(), probeValue()
	if err := p.proxy.SetACMEChallenge(token, value); err != nil {
		return slices.Repeat([]verdict{{reach: reachNo, reason: "the proxy cannot serve a challenge: " + err.Error()}}, len(names))
	}
	defer p.proxy.DeleteACMEChallenge(token)

	own := p.ownAddrs()
	return eachName(names, func(name string) verdict {
		return p.httpName(ctx, name, token, value, own)
	})
}

// checkDNS reports for each name whether DNS-01 can validate it, which it can as soon
// as public DNS reads the zones ODAC serves, whatever happens on port 80.
func (p *preflight) checkDNS(ctx context.Context, names []string) []verdict {
	ctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()

	// *.x and x are validated through the same record.
	var bases []string
	seen := map[string]bool{}
	for _, name := range names {
		if base := strings.TrimPrefix(name, "*."); !seen[base] {
			seen[base] = true
			bases = append(bases, base)
		}
	}

	// Record would create a missing zone, so only names inside one get a record.
	value := probeValue()
	zoned := map[string]bool{}
	var records []map[string]any
	for _, base := range bases {
		if p.dns != nil && p.hasZone(acmeTXTPrefix+base) {
			zoned[base] = true
			// Not unique: a running order may hold its own value on this name.
			records = append(records, map[string]any{
				"name": acmeTXTPrefix + base, "type": "TXT", "value": value, "ttl": float64(1),
			})
		}
	}
	if len(records) > 0 {
		p.dns.Record(records...)
		defer p.dns.Delete(records...)
		// Record pushes in the background. A query that arrives first makes the
		// resolvers cache "no such name" for the zone's negative TTL, an hour.
		p.dns.SyncConfig()
	}

	found := newFindings(bases, eachName(bases, func(base string) verdict {
		return p.txtName(ctx, base, value, zoned[base])
	}))
	out := make([]verdict, len(names))
	for i, name := range names {
		out[i] = found[strings.TrimPrefix(name, "*.")]
	}
	return out
}

// eachName probes names in parallel.
func eachName(names []string, probe func(name string) verdict) []verdict {
	results := make([]verdict, len(names))
	slots := make(chan struct{}, preflightParallel)
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			results[i] = probe(name)
			if results[i].reason != "" {
				results[i].reason = name + ": " + results[i].reason
			}
		}()
	}
	wg.Wait()
	return results
}

// combine is the verdict for an order, which needs every name: no beats unknown,
// unknown beats yes. The first name in order supplies the reason, which keeps it
// stable between runs.
func combine(results []verdict) verdict {
	out := verdict{reach: reachYes}
	for _, r := range results {
		if r.reach == reachNo {
			return r
		}
		if r.reach == reachUnknown && out.reach == reachYes {
			out = r
		}
	}
	return out
}

// ─── HTTP-01 ────────────────────────────────────────────────────────────

func (p *preflight) httpName(ctx context.Context, name, token, value string, own map[netip.Addr]bool) verdict {
	addrs, v := p.publicAddrs(ctx, name, own)
	if len(addrs) == 0 {
		return v
	}

	results := make([]verdict, len(addrs))
	var wg sync.WaitGroup
	for i, addr := range addrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = p.httpAddr(ctx, name, addr, token, value, own)
		}()
	}
	wg.Wait()

	// One address that works is enough here: which one the validator picks is
	// not known, and refusing would need all of them to be wrong.
	for _, r := range results {
		if r.reach == reachYes {
			return r
		}
	}
	// Without IPv6 the server cannot be behind an AAAA record itself, and a CDN
	// answers alike on both families, so the addresses it can try decide. Were
	// they to stay unknown, no name with an AAAA record could ever be refused.
	fallback := results[0]
	var unknown *verdict
	for i, r := range results {
		switch {
		case r.reach == reachNo:
			fallback = r
		case !r.noRoute && (unknown == nil || (unknown.elsewhere && !r.elsewhere)):
			unknown = &results[i]
		}
	}
	if unknown != nil {
		return *unknown
	}
	return fallback
}

// noIPv6Route reports a dial that failed because this host has no IPv6 at all,
// as opposed to an address that did not answer.
func noIPv6Route(addr netip.Addr, err error) bool {
	return addr.Is6() && (errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EADDRNOTAVAIL) || errors.Is(err, syscall.EAFNOSUPPORT))
}

// httpAddr fetches the token through one address, again after a wrong answer.
func (p *preflight) httpAddr(ctx context.Context, name string, addr netip.Addr, token, value string, own map[netip.Addr]bool) verdict {
	var v verdict
	for try := range preflightHTTPTries {
		if try > 0 {
			select {
			case <-ctx.Done():
				return verdict{reach: reachUnknown, reason: "the check was interrupted"}
			case <-time.After(p.retryWait):
			}
		}
		if v = p.fetch(ctx, name, addr, token, value, own); v.reach != reachNo {
			return v
		}
	}
	return v
}

// errRedirect marks a redirect Let's Encrypt refuses to follow as well.
var errRedirect = errors.New("redirect the validator does not follow")

// fetch makes one validator-like request: port 80 first, redirects only to
// ports 80 and 443, no certificate verification. Every connection, redirects
// included, goes to a vetted public address, because whoever controls the
// domain or its web server chooses these targets.
func (p *preflight) fetch(ctx context.Context, name string, addr netip.Addr, token, value string, own map[netip.Addr]bool) verdict {
	ctx, cancel := context.WithTimeout(ctx, preflightHTTPTimeout)
	defer cancel()

	// The connection behind the last answer. Requests of one fetch run in turn,
	// but the transport dials on its own goroutine.
	var mu sync.Mutex
	last := addr

	transport := &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, // the validator does the same
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			targets := []netip.Addr{addr}
			if !strings.EqualFold(host, name) {
				if targets, _ = p.publicAddrs(ctx, host, own); len(targets) == 0 {
					return nil, fmt.Errorf("no public address for %s", host)
				}
			}
			for _, target := range targets {
				var conn net.Conn
				if conn, err = p.dial(ctx, network, net.JoinHostPort(target.String(), port)); err == nil {
					mu.Lock()
					last = target
					mu.Unlock()
					return conn, nil
				}
			}
			return nil, err
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			port := req.URL.Port()
			if len(via) > preflightRedirects ||
				(req.URL.Scheme != "http" && req.URL.Scheme != "https") ||
				(port != "" && port != "80" && port != "443") {
				return errRedirect
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+name+acmeHTTPPath+token, nil)
	if err != nil {
		return verdict{reach: reachUnknown, reason: err.Error()}
	}
	req.Header.Set("User-Agent", preflightUserAgent)

	res, err := client.Do(req)
	mu.Lock()
	from := last
	mu.Unlock()
	if errors.Is(err, errRedirect) {
		return wrongAnswer(from, own, "it redirects where the validator does not follow")
	}
	if err != nil {
		noRoute := noIPv6Route(addr, err)
		return verdict{
			reach:     reachUnknown,
			reason:    "no answer from " + from.String(),
			noRoute:   noRoute,
			elsewhere: !noRoute && isStranger(from, own),
		}
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, preflightBody))
	if err != nil {
		return verdict{reach: reachUnknown, reason: "no complete answer from " + from.String()}
	}

	switch code := res.StatusCode; {
	case code == http.StatusOK && strings.TrimSpace(string(body)) == value:
		return verdict{reach: reachYes}
	case code >= 200 && code < 300, code == http.StatusNotFound, code == http.StatusGone:
		return wrongAnswer(from, own, fmt.Sprintf("another server answers (HTTP %d)", code))
	default:
		// 401, 403, 429 and 5xx may be meant for this client or this moment.
		return verdict{reach: reachUnknown, reason: fmt.Sprintf("HTTP %d from %s", code, from), elsewhere: isStranger(from, own)}
	}
}

// wrongAnswer is certain only when a stranger gave it. From this server's own
// address it may be a router's admin page met on the way back in, which the
// outside never sees. While the server does not know its public address (early
// after a start, or every lookup service failed) nobody can be told a stranger.
func wrongAnswer(from netip.Addr, own map[netip.Addr]bool, reason string) verdict {
	if !knowsItself(own) {
		return verdict{reach: reachUnknown, reason: "the server does not know its own public address yet"}
	}
	if own[from] {
		return verdict{reach: reachUnknown, reason: "the server cannot check its own address " + from.String()}
	}
	return verdict{reach: reachNo, reason: reason + " at " + from.String()}
}

// knowsItself reports whether the server's public address is among own.
func knowsItself(own map[netip.Addr]bool) bool {
	for addr := range own {
		if netutil.IsPublicAddr(addr) {
			return true
		}
	}
	return false
}

// isStranger reports whether addr certainly belongs to somebody else.
func isStranger(addr netip.Addr, own map[netip.Addr]bool) bool {
	return knowsItself(own) && !own[addr]
}

// ownAddrs is the server's detected address set.
func (p *preflight) ownAddrs() map[netip.Addr]bool {
	own := map[netip.Addr]bool{}
	if p.dns == nil {
		return own
	}
	v4, v6, primary := p.dns.IPInfo()
	add := func(s string) {
		if addr, err := netip.ParseAddr(s); err == nil {
			own[addr.Unmap().WithZone("")] = true
		}
	}
	add(primary)
	for _, e := range v4 {
		add(e.Address)
	}
	for _, e := range v6 {
		add(e.Address)
	}
	return own
}

// ─── DNS ────────────────────────────────────────────────────────────────

// lookup is one resolver's answer to one question.
type lookup struct {
	answered bool // a definite answer, SERVFAIL included
	servfail bool
	rrs      []dns.RR
}

// ask puts one question to every resolver at once. SERVFAIL counts as an
// answer: the resolver is alive and could not get one from the zone's own
// nameservers, which is what a delegation to a closed port looks like.
func (p *preflight) ask(ctx context.Context, name string, qtype uint16) []lookup {
	out := make([]lookup, len(p.resolvers))
	var wg sync.WaitGroup
	for i, server := range p.resolvers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := new(dns.Msg)
			m.SetQuestion(dns.Fqdn(name), qtype)
			m.SetEdns0(1232, false)
			in, err := p.exchange.Exchange(ctx, server, m)
			if err != nil || in == nil {
				return
			}
			switch in.Rcode {
			case dns.RcodeSuccess, dns.RcodeNameError:
				out[i] = lookup{answered: true, rrs: in.Answer}
			case dns.RcodeServerFailure:
				out[i] = lookup{answered: true, servfail: true}
			}
		}()
	}
	wg.Wait()
	return out
}

// quorum is how many resolvers must agree on a negative answer. An operator who
// configured a single one has chosen to trust it.
func (p *preflight) quorum() int {
	return min(preflightQuorum, len(p.resolvers))
}

// publicAddrs resolves name through public DNS. Without an address to try, the
// verdict says whether that is certain.
func (p *preflight) publicAddrs(ctx context.Context, name string, own map[netip.Addr]bool) ([]netip.Addr, verdict) {
	if addr, err := netip.ParseAddr(name); err == nil { // a redirect to an address
		if addr = addr.Unmap(); netutil.IsPublicAddr(addr) {
			return []netip.Addr{addr}, verdict{}
		}
		return nil, verdict{reach: reachUnknown, reason: "it leads to a private address"}
	}

	var v4, v6 []lookup
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); v4 = p.ask(ctx, name, dns.TypeA) }()
	go func() { defer wg.Done(); v6 = p.ask(ctx, name, dns.TypeAAAA) }()
	wg.Wait()

	var public []netip.Addr
	seen := map[netip.Addr]bool{}
	private, internal := "", false
	for _, set := range [][]lookup{v4, v6} {
		for _, l := range set {
			for _, rr := range l.rrs {
				var ip net.IP
				switch rec := rr.(type) {
				case *dns.A:
					ip = rec.A
				case *dns.AAAA:
					ip = rec.AAAA
				}
				addr, ok := netip.AddrFromSlice(ip)
				if addr = addr.Unmap(); !ok || seen[addr] {
					continue
				}
				seen[addr] = true
				switch {
				case netutil.IsPublicAddr(addr):
					public = append(public, addr)
				case own[addr]:
					internal = true
				default:
					private = addr.String()
				}
			}
		}
	}
	if len(public) > 0 {
		// DNS rotates its answers; a fixed order keeps the reason stable.
		slices.SortFunc(public, netip.Addr.Compare)
		return public[:min(len(public), preflightMaxAddrs)], verdict{}
	}
	if internal {
		// The network answers public queries itself with this server's LAN
		// address, so what the outside sees is unknown.
		return nil, verdict{reach: reachUnknown, reason: "public DNS cannot be read from this network"}
	}

	negative, servfail := 0, 0
	for i := range v4 {
		if v4[i].answered && v6[i].answered {
			negative++
			if v4[i].servfail || v6[i].servfail {
				servfail++
			}
		}
	}
	switch {
	case negative < p.quorum():
		return nil, verdict{reach: reachUnknown, reason: "public DNS could not be asked"}
	case private != "":
		return nil, verdict{reach: reachNo, reason: "its DNS record points to the private address " + private}
	case servfail == negative:
		return nil, verdict{reach: reachNo, reason: "its nameservers do not answer"}
	}
	return nil, verdict{reach: reachNo, reason: "it has no A or AAAA record in public DNS"}
}

// txtName looks for the probe value on the name the validator reads. zoned
// tells whether ODAC holds the zone and so put the value there.
func (p *preflight) txtName(ctx context.Context, base, value string, zoned bool) verdict {
	name := acmeTXTPrefix + base
	answers := p.ask(ctx, name, dns.TypeTXT)

	negative, servfail := 0, 0
	for _, l := range answers {
		if !l.answered {
			continue
		}
		negative++
		if l.servfail {
			servfail++
		}
		for _, rr := range l.rrs {
			if txt, ok := rr.(*dns.TXT); ok && strings.Join(txt.Txt, "") == value {
				return verdict{reach: reachYes}
			}
		}
	}

	switch {
	case negative < p.quorum():
		return verdict{reach: reachUnknown, reason: "public DNS could not be asked"}
	case !zoned && servfail > 0:
		// Delegated here without a zone: ODAC refuses the query now and would
		// answer once the order creates one.
		return verdict{reach: reachUnknown, reason: "ODAC holds no DNS zone for it"}
	case zoned && !p.hasTXT(name, value):
		// A parallel order replaced the record, so the answers prove nothing.
		return verdict{reach: reachUnknown, reason: "another order is using its challenge record"}
	case servfail == negative:
		return verdict{reach: reachNo, reason: "its nameservers do not answer"}
	}
	return verdict{reach: reachNo, reason: "its DNS is not served by ODAC"}
}

// hasZone reports whether a DNS zone ODAC holds covers name.
func (p *preflight) hasZone(name string) bool {
	found := false
	p.cfg.View(func() { found = p.zoneLocked(name) != nil })
	return found
}

// zoneLocked finds name's zone by the label walk DNS.Record uses.
func (p *preflight) zoneLocked(name string) map[string]any {
	zones, _ := p.cfg.Get("dns").(map[string]any)
	for strings.Contains(name, ".") {
		if zone, _ := zones[name].(map[string]any); zone != nil {
			return zone
		}
		name = name[strings.Index(name, ".")+1:]
	}
	return nil
}

// hasTXT reports whether the zone table still holds this exact TXT record.
func (p *preflight) hasTXT(name, value string) bool {
	found := false
	p.cfg.View(func() {
		records, _ := p.zoneLocked(name)["records"].([]any)
		for _, r := range records {
			rec, _ := r.(map[string]any)
			if rec["type"] == "TXT" && rec["name"] == name && rec["value"] == value {
				found = true
				return
			}
		}
	})
	return found
}

// probeValue is 256 random bits in the alphabet of ACME tokens.
func probeValue() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
