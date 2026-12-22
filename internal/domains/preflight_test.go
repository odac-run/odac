package domains

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"

	"odac/internal/dataplane"
)

const (
	serverIP   = "8.0.0.1"    // this server
	cdnIP      = "104.16.0.1" // a CDN edge
	strangerIP = "9.0.0.1"    // somebody else's web server
	cdnIPv6    = "2606:4700::1"
)

// fakeInternet answers DNS questions and carries connections to vetted
// addresses onto local test servers.
type fakeInternet struct {
	mu      sync.Mutex
	records map[string][]string // "name TYPE" -> values
	rcode   map[string]int      // name -> forced rcode
	silent  map[string]bool     // resolvers that never answer
	onTXT   func(server, name string) []string
	hosts   map[string]string // "ip:port" -> listener address
	dialed  []string
	noIPv6  bool
}

func (n *fakeInternet) Exchange(_ context.Context, server string, m *dns.Msg) (*dns.Msg, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.silent[server] {
		return nil, errors.New("i/o timeout")
	}
	q := m.Question[0]
	name := strings.TrimSuffix(q.Name, ".")
	out := new(dns.Msg)
	out.SetReply(m)
	if code, ok := n.rcode[name]; ok {
		out.Rcode = code
		return out, nil
	}
	values := n.records[name+" "+dns.TypeToString[q.Qtype]]
	if q.Qtype == dns.TypeTXT && n.onTXT != nil {
		values = append(values, n.onTXT(server, name)...)
	}
	for _, v := range values {
		hdr := dns.RR_Header{Name: q.Name, Rrtype: q.Qtype, Class: dns.ClassINET, Ttl: 1}
		switch q.Qtype {
		case dns.TypeA:
			out.Answer = append(out.Answer, &dns.A{Hdr: hdr, A: net.ParseIP(v)})
		case dns.TypeAAAA:
			out.Answer = append(out.Answer, &dns.AAAA{Hdr: hdr, AAAA: net.ParseIP(v)})
		case dns.TypeTXT:
			out.Answer = append(out.Answer, &dns.TXT{Hdr: hdr, Txt: []string{v}})
		}
	}
	if len(out.Answer) == 0 {
		out.Rcode = dns.RcodeNameError
	}
	return out, nil
}

func (n *fakeInternet) dial(ctx context.Context, network, address string) (net.Conn, error) {
	n.mu.Lock()
	n.dialed = append(n.dialed, address)
	target, ok := n.hosts[address]
	noIPv6 := n.noIPv6
	n.mu.Unlock()
	if noIPv6 && strings.HasPrefix(address, "[") {
		return nil, &net.OpError{Op: "dial", Net: network, Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}
	}
	if !ok {
		return nil, errors.New("connect: timed out")
	}
	return (&net.Dialer{}).DialContext(ctx, network, target)
}

func (n *fakeInternet) serve(t *testing.T, address string, h http.Handler) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	if strings.HasSuffix(address, ":443") {
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	n.hosts[address] = srv.Listener.Addr().String()
}

func status(code int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		w.Write([]byte("something else"))
	})
}

func redirect(to string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, to+r.URL.Path, http.StatusMovedPermanently)
	})
}

type preflightFixture struct {
	*fixture
	p   *preflight
	net *fakeInternet
}

func newPreflightFixture(t *testing.T) *preflightFixture {
	t.Helper()
	fx := &preflightFixture{fixture: newFixture(t)}
	fx.dns.primary = serverIP
	fx.dns.v4 = []dataplane.IPEntry{{Address: serverIP, Public: true}, {Address: "192.168.1.10"}}
	fx.net = &fakeInternet{
		records: map[string][]string{}, rcode: map[string]int{}, silent: map[string]bool{}, hosts: map[string]string{},
	}
	fx.p = newPreflight(fx.cfg, fx.dns, fx.proxy)
	fx.p.resolvers = []string{"r1", "r2", "r3"}
	fx.p.exchange = fx.net
	fx.p.dial = fx.net.dial
	fx.p.retryWait = time.Millisecond
	return fx
}

// origin is this server's proxy: it knows the live tokens and nothing else.
func (fx *preflightFixture) origin() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fx.proxy.mu.Lock()
		defer fx.proxy.mu.Unlock()
		for _, c := range fx.proxy.setCalls {
			if r.URL.Path == acmeHTTPPath+c[0] {
				w.Write([]byte(c[1]))
				return
			}
		}
		http.NotFound(w, r)
	})
}

// cdn forwards to the origin from its own address.
func (fx *preflightFixture) cdn(t *testing.T) http.Handler {
	t.Helper()
	origin := httptest.NewServer(fx.origin())
	t.Cleanup(origin.Close)
	u, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	return httputil.NewSingleHostReverseProxy(u)
}

func (fx *preflightFixture) http(names ...string) verdict {
	return combine(fx.p.checkHTTP(context.Background(), names))
}

func wantReach(t *testing.T, v verdict, want reachState, reason string) {
	t.Helper()
	if v.reach != want || !strings.Contains(v.reason, reason) {
		t.Fatalf("verdict = %+v, want reach %d with reason %q", v, want, reason)
	}
}

func TestPreflightHTTP(t *testing.T) {
	const name = "example.com"
	cases := []struct {
		label  string
		setup  func(t *testing.T, fx *preflightFixture)
		want   reachState
		reason string
	}{
		{"direct", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{serverIP}
			fx.net.serve(t, serverIP+":80", fx.origin())
		}, reachYes, ""},
		{"cloudflare: foreign address, token arrives", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{cdnIP}
			fx.net.serve(t, cdnIP+":80", fx.cdn(t))
		}, reachYes, ""},
		{"cloudflare with an https redirect", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{cdnIP}
			fx.net.serve(t, cdnIP+":80", redirect("https://"+name))
			fx.net.serve(t, cdnIP+":443", fx.cdn(t))
		}, reachYes, ""},
		{"redirect to another host", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{strangerIP}
			fx.net.records["www."+name+" A"] = []string{serverIP}
			fx.net.serve(t, strangerIP+":80", redirect("http://www."+name))
			fx.net.serve(t, serverIP+":80", fx.origin())
		}, reachYes, ""},
		{"no route for IPv6 from here", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{cdnIP}
			fx.net.records[name+" AAAA"] = []string{cdnIPv6}
			fx.net.noIPv6 = true
			fx.net.serve(t, cdnIP+":80", fx.cdn(t))
		}, reachYes, ""},
		{"only IPv6, and no route for it", func(_ *testing.T, fx *preflightFixture) {
			fx.net.records[name+" AAAA"] = []string{cdnIPv6}
			fx.net.noIPv6 = true
		}, reachUnknown, "no answer"},
		{"IPv6 routed but silent", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{strangerIP}
			fx.net.records[name+" AAAA"] = []string{cdnIPv6}
			fx.net.serve(t, strangerIP+":80", status(404))
		}, reachUnknown, "no answer"},
		{"parking page with IPv6, no route for it", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{strangerIP}
			fx.net.records[name+" AAAA"] = []string{cdnIPv6}
			fx.net.noIPv6 = true
			fx.net.serve(t, strangerIP+":80", status(404))
		}, reachNo, "another server answers"},
		{"one resolver knows the name", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{cdnIP}
			fx.net.silent["r1"], fx.net.silent["r2"] = true, true
			fx.net.serve(t, cdnIP+":80", fx.cdn(t))
		}, reachYes, ""},

		{"NAT without loopback", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{serverIP}
		}, reachUnknown, "no answer"},
		{"NAT loopback ends at the router", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{serverIP}
			fx.net.serve(t, serverIP+":80", status(404))
		}, reachUnknown, "its own address"},
		{"own public address not detected yet", func(t *testing.T, fx *preflightFixture) {
			fx.dns.primary, fx.dns.v4, fx.dns.v6 = "127.0.0.1", nil, nil
			fx.net.records[name+" A"] = []string{strangerIP}
			fx.net.serve(t, strangerIP+":80", status(404))
		}, reachUnknown, "own public address"},
		{"split horizon", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{"192.168.1.10"}
		}, reachUnknown, "this network"},
		{"no resolver reachable", func(t *testing.T, fx *preflightFixture) {
			fx.net.silent["r1"], fx.net.silent["r2"], fx.net.silent["r3"] = true, true, true
		}, reachUnknown, "could not be asked"},
		{"one resolver is not a quorum", func(t *testing.T, fx *preflightFixture) {
			fx.net.silent["r1"], fx.net.silent["r2"] = true, true
		}, reachUnknown, "could not be asked"},
		{"cdn blocks this client", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{cdnIP}
			fx.net.serve(t, cdnIP+":80", status(403))
		}, reachUnknown, "HTTP 403"},
		{"cdn cannot reach the origin", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{cdnIP}
			fx.net.serve(t, cdnIP+":80", status(522))
		}, reachUnknown, "HTTP 522"},

		{"no record", func(*testing.T, *preflightFixture) {}, reachNo, "no A or AAAA record"},
		{"nameservers silent", func(_ *testing.T, fx *preflightFixture) {
			fx.net.rcode[name] = dns.RcodeServerFailure
		}, reachNo, "nameservers do not answer"},
		{"private address", func(_ *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{"10.0.0.7"}
		}, reachNo, "private address 10.0.0.7"},
		{"parking page", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{strangerIP}
			fx.net.serve(t, strangerIP+":80", status(200))
		}, reachNo, "another server answers (HTTP 200)"},
		{"old host", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{strangerIP}
			fx.net.serve(t, strangerIP+":80", status(404))
		}, reachNo, "another server answers (HTTP 404)"},
		{"redirect to a refused port", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{strangerIP}
			fx.net.serve(t, strangerIP+":80", redirect("https://"+name+":8443"))
		}, reachNo, "does not follow"},
		{"redirect loop", func(t *testing.T, fx *preflightFixture) {
			fx.net.records[name+" A"] = []string{strangerIP}
			fx.net.serve(t, strangerIP+":80", redirect("http://"+name))
		}, reachNo, "does not follow"},
	}
	for _, c := range cases {
		t.Run(c.label, func(t *testing.T) {
			fx := newPreflightFixture(t)
			c.setup(t, fx)
			wantReach(t, fx.http(name), c.want, c.reason)
			if len(fx.proxy.setCalls) != 1 || len(fx.proxy.delCalls) != 1 || fx.proxy.setCalls[0][0] != fx.proxy.delCalls[0] {
				t.Fatalf("token not cleaned up: set %v, deleted %v", fx.proxy.setCalls, fx.proxy.delCalls)
			}
		})
	}
}

func TestPreflightHTTPRetriesAWrongAnswer(t *testing.T) {
	fx := newPreflightFixture(t)
	fx.net.records["example.com A"] = []string{cdnIP}
	origin := fx.origin()
	calls := 0
	fx.net.serve(t, cdnIP+":80", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls++; calls < preflightHTTPTries {
			http.NotFound(w, r)
			return
		}
		origin.ServeHTTP(w, r)
	}))
	wantReach(t, fx.http("example.com"), reachYes, "")
}

func TestPreflightHTTPNeedsEveryName(t *testing.T) {
	fx := newPreflightFixture(t)
	fx.net.records["example.com A"] = []string{cdnIP}
	fx.net.records["www.example.com A"] = []string{serverIP} // no answer: unknown
	fx.net.serve(t, cdnIP+":80", fx.cdn(t))

	wantReach(t, fx.http("example.com", "www.example.com"), reachUnknown, "www.example.com: ")
	wantReach(t, fx.http("example.com", "www.example.com", "mail.example.com"), reachNo, "mail.example.com: ")
}

func TestPreflightHTTPWithoutProxy(t *testing.T) {
	fx := newPreflightFixture(t)
	fx.proxy.setErr = errors.New("Proxy process not running")
	wantReach(t, fx.http("example.com"), reachNo, "proxy")
	fx.p.proxy = nil
	wantReach(t, fx.http("example.com"), reachNo, "proxy")
}

// Whoever owns a domain picks the redirect target, so the probe must never be
// a way into the server's own networks.
func TestPreflightNeverDialsPrivateAddresses(t *testing.T) {
	for _, target := range []string{"http://169.254.169.254", "http://127.0.0.1", "http://[::1]", "http://internal.example.com"} {
		t.Run(target, func(t *testing.T) {
			fx := newPreflightFixture(t)
			fx.net.records["example.com A"] = []string{strangerIP, "10.0.0.1"}
			fx.net.records["internal.example.com A"] = []string{"10.0.0.1"}
			fx.net.serve(t, strangerIP+":80", redirect(target))
			if v := fx.http("example.com"); v.reach == reachYes {
				t.Fatalf("verdict = %+v", v)
			}
			for _, addr := range fx.net.dialed {
				if addr != strangerIP+":80" {
					t.Fatalf("dialed %s", addr)
				}
			}
		})
	}
}

func TestPreflightHTTPStopsWhenCancelled(t *testing.T) {
	fx := newPreflightFixture(t)
	fx.p.retryWait = time.Hour
	fx.net.records["example.com A"] = []string{strangerIP}
	ctx, cancel := context.WithCancel(context.Background())
	fx.net.serve(t, strangerIP+":80", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
		cancel()
	}))
	done := make(chan verdict, 1)
	go func() { done <- combine(fx.p.checkHTTP(ctx, []string{"example.com"})) }()
	select {
	case v := <-done:
		wantReach(t, v, reachUnknown, "")
	case <-time.After(5 * time.Second):
		t.Fatal("the probe ignored its cancellation")
	}
}

// ─── DNS-01 ─────────────────────────────────────────────────────────────

// zoneFixture swaps the recording fake for the real zone table, whose rules
// about missing zones and record identity are what the probe has to respect.
func zoneFixture(t *testing.T, zones ...string) (*preflightFixture, *dataplane.DNS) {
	t.Helper()
	fx := newPreflightFixture(t)
	real := dataplane.NewDNS(fx.cfg, t.TempDir())
	for _, z := range zones {
		real.Record(map[string]any{"name": z, "type": "A"})
	}
	fx.p.dns = real
	return fx, real
}

// txt reads the TXT values the zone table holds for name.
func (fx *preflightFixture) txt(name string) []string {
	var out []string
	fx.cfg.View(func() {
		zones, _ := fx.cfg.Get("dns").(map[string]any)
		for _, z := range zones {
			zone, _ := z.(map[string]any)
			records, _ := zone["records"].([]any)
			for _, r := range records {
				rec, _ := r.(map[string]any)
				if rec["type"] == "TXT" && rec["name"] == name {
					out = append(out, rec["value"].(string))
				}
			}
		}
	})
	return out
}

func TestPreflightDNS(t *testing.T) {
	const challenge = "_acme-challenge.example.com"
	served := func(fx *preflightFixture) {
		fx.net.onTXT = func(_, name string) []string { return fx.txt(name) }
	}
	cases := []struct {
		label  string
		zones  []string
		setup  func(fx *preflightFixture)
		want   reachState
		reason string
	}{
		{"zone served by ODAC", []string{"example.com"}, served, reachYes, ""},
		{"only one resolver sees it", []string{"example.com"}, func(fx *preflightFixture) {
			fx.net.onTXT = func(server, name string) []string {
				if server == "r3" {
					return fx.txt(name)
				}
				return nil
			}
		}, reachYes, ""},
		{"DNS hosted elsewhere", []string{"example.com"}, func(*preflightFixture) {}, reachNo, "not served by ODAC"},
		{"another value elsewhere", []string{"example.com"}, func(fx *preflightFixture) {
			fx.net.records[challenge+" TXT"] = []string{"stale"}
		}, reachNo, "not served by ODAC"},
		{"port 53 closed", []string{"example.com"}, func(fx *preflightFixture) {
			fx.net.rcode[challenge] = dns.RcodeServerFailure
		}, reachNo, "nameservers do not answer"},
		{"no resolver reachable", []string{"example.com"}, func(fx *preflightFixture) {
			fx.net.silent["r1"], fx.net.silent["r2"], fx.net.silent["r3"] = true, true, true
		}, reachUnknown, "could not be asked"},
		{"no zone, DNS elsewhere", nil, func(*preflightFixture) {}, reachNo, "not served by ODAC"},
		{"no zone, delegated here", nil, func(fx *preflightFixture) {
			fx.net.rcode[challenge] = dns.RcodeServerFailure
		}, reachUnknown, "no DNS zone"},
	}
	for _, c := range cases {
		t.Run(c.label, func(t *testing.T) {
			fx, _ := zoneFixture(t, c.zones...)
			c.setup(fx)
			// The wildcard and the apex share one record.
			wantReach(t, combine(fx.p.checkDNS(context.Background(), []string{"example.com", "*.example.com"})), c.want, c.reason)
			if left := fx.txt(challenge); len(left) != 0 {
				t.Fatalf("probe record left behind: %v", left)
			}
			var zones int
			fx.cfg.View(func() {
				m, _ := fx.cfg.Get("dns").(map[string]any)
				zones = len(m)
			})
			if zones != len(c.zones) {
				t.Fatalf("zones = %d, want %d: the probe created one", zones, len(c.zones))
			}
		})
	}
}

func TestPreflightDNSKeepsARunningChallenge(t *testing.T) {
	const challenge = "_acme-challenge.example.com"
	fx, real := zoneFixture(t, "example.com")
	real.Record(map[string]any{"name": challenge, "type": "TXT", "value": "order", "unique": true})
	fx.net.onTXT = func(_, name string) []string { return fx.txt(name) }

	wantReach(t, combine(fx.p.checkDNS(context.Background(), []string{"example.com"})), reachYes, "")
	if left := fx.txt(challenge); len(left) != 1 || left[0] != "order" {
		t.Fatalf("challenge record = %v", left)
	}
}

// An order that starts during the probe replaces the record. That is no proof
// that the zone is served elsewhere.
func TestPreflightDNSReplacedByAnOrder(t *testing.T) {
	const challenge = "_acme-challenge.example.com"
	fx, real := zoneFixture(t, "example.com")
	var once sync.Once
	fx.net.onTXT = func(_, name string) []string {
		once.Do(func() {
			real.Record(map[string]any{"name": challenge, "type": "TXT", "value": "order", "unique": true})
		})
		return fx.txt(name)
	}
	wantReach(t, combine(fx.p.checkDNS(context.Background(), []string{"example.com"})), reachUnknown, "another order")
	if left := fx.txt(challenge); len(left) != 1 || left[0] != "order" {
		t.Fatalf("challenge record = %v", left)
	}
}

// A query before the push would cache a negative answer for an hour.
func TestPreflightDNSPushesBeforeAsking(t *testing.T) {
	fx := newPreflightFixture(t)
	fx.cfg.Mutate(func() {
		fx.cfg.Set("dns", map[string]any{"example.com": map[string]any{"records": []any{}}})
	})
	fx.net.onTXT = func(string, string) []string {
		fx.dns.mu.Lock()
		defer fx.dns.mu.Unlock()
		if fx.dns.syncs == 0 {
			t.Error("asked before the zone was pushed")
		}
		return nil
	}
	fx.p.checkDNS(context.Background(), []string{"example.com"})
	if len(fx.dns.recorded()) != 1 || len(fx.dns.deleted()) != 1 {
		t.Fatalf("records %v, deletes %v", fx.dns.recorded(), fx.dns.deleted())
	}
}

func TestPreflightResolvers(t *testing.T) {
	for env, want := range map[string]string{
		"":                                strings.Join(defaultResolvers, " "),
		"not an address":                  strings.Join(defaultResolvers, " "),
		"10.0.0.2, 10.0.0.3:5353,2620::9": "10.0.0.2:53 10.0.0.3:5353 [2620::9]:53",
	} {
		t.Setenv("ODAC_SSL_RESOLVERS", env)
		if got := strings.Join(preflightResolvers(), " "); got != want {
			t.Errorf("%q: resolvers = %s, want %s", env, got, want)
		}
	}
}

// The real exchanger against a real server, truncated answer included.
func TestNetExchanger(t *testing.T) {
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := udp.LocalAddr().String()
	tcp, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	h := dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		if w.RemoteAddr().Network() == "udp" {
			m.Truncated = true
		} else {
			m.Answer = []dns.RR{&dns.TXT{Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET}, Txt: []string{"full"}}}
		}
		w.WriteMsg(m)
	})
	for _, srv := range []*dns.Server{{PacketConn: udp, Handler: h}, {Listener: tcp, Handler: h}} {
		started := make(chan struct{})
		srv.NotifyStartedFunc = func() { close(started) }
		go srv.ActivateAndServe()
		<-started
		t.Cleanup(func() { srv.Shutdown() })
	}

	m := new(dns.Msg)
	m.SetQuestion("example.com.", dns.TypeTXT)
	in, err := netExchanger{}.Exchange(context.Background(), addr, m)
	if err != nil || len(in.Answer) != 1 {
		t.Fatalf("answer = %v, %v", in, err)
	}
}
