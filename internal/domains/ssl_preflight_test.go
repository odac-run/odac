package domains

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"odac/internal/api"
	"odac/internal/logx"
)

// fakeReach scripts the preflight.
type fakeReach struct {
	mu                  sync.Mutex
	web, zone           verdict
	webCalls, zoneCalls int
	onHTTP              func(ctx context.Context)
	names               map[string]nameReach // names that differ from web and zone
}

type nameReach struct{ web, zone verdict }

func (f *fakeReach) setName(name string, web, zone verdict) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.names == nil {
		f.names = map[string]nameReach{}
	}
	f.names[name] = nameReach{web, zone}
}

// each is one verdict per name. f.mu must be held.
func (f *fakeReach) each(names []string, def verdict, pick func(nameReach) verdict) []verdict {
	out := make([]verdict, len(names))
	for i, name := range names {
		out[i] = def
		if n, ok := f.names[name]; ok {
			out[i] = pick(n)
		}
	}
	return out
}

func (f *fakeReach) checkHTTP(ctx context.Context, names []string) []verdict {
	f.mu.Lock()
	f.webCalls++
	v, hook := f.each(names, f.web, func(n nameReach) verdict { return n.web }), f.onHTTP
	f.mu.Unlock()
	if hook != nil {
		hook(ctx)
	}
	return v
}

func (f *fakeReach) checkDNS(_ context.Context, names []string) []verdict {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.zoneCalls++
	return f.each(names, f.zone, func(n nameReach) verdict { return n.zone })
}

func (f *fakeReach) set(web, zone verdict) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.web, f.zone = web, zone
}

func (f *fakeReach) probes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.webCalls
}

var (
	vYes     = verdict{reach: reachYes}
	vNo      = verdict{reach: reachNo, reason: "gone"}
	vUnknown = verdict{reach: reachUnknown, reason: "unsure"}
)

func newHeldFixture(t *testing.T, web, zone verdict) (*sslFixture, *fakeReach) {
	t.Helper()
	fx := newSSLFixture(t)
	reach := &fakeReach{web: web, zone: zone}
	fx.s.preflight = reach
	fx.setDomains(map[string]any{"example.com": certRecord(nowMs()-1000, "", "")})
	return fx, reach
}

func (fx *sslFixture) state(domain string) domainState {
	fx.s.mu.Lock()
	defer fx.s.mu.Unlock()
	if st := fx.s.checked[domain]; st != nil {
		return *st
	}
	return domainState{}
}

// Every row of the decision table. The orders all fail, so the calls show the
// complete list of challenge types a run would use.
func TestPreflightDecisionTable(t *testing.T) {
	cases := []struct {
		label     string
		domain    string
		web, zone verdict
		want      string
		zoneCalls int
	}{
		{"http yes, dns not asked", "example.com", vYes, vNo, "http-01 dns-01", 0},
		{"http unknown, dns yes", "example.com", vUnknown, vYes, "http-01 dns-01", 1},
		{"http unknown, dns unknown", "example.com", vUnknown, vUnknown, "http-01 dns-01", 1},
		{"http unknown, dns no", "example.com", vUnknown, vNo, "http-01", 1},
		{"http no, dns yes", "example.com", vNo, vYes, "dns-01", 1},
		{"http no, dns unknown", "example.com", vNo, vUnknown, "dns-01", 1},
		{"http no, dns no", "example.com", vNo, vNo, "", 1},
		{"wildcard, dns yes", "*.example.com", vNo, vYes, "dns-01", 1},
		{"wildcard, dns unknown", "*.example.com", vNo, vUnknown, "dns-01", 1},
		{"wildcard, dns no", "*.example.com", vYes, vNo, "", 1},
	}
	for _, c := range cases {
		t.Run(c.label, func(t *testing.T) {
			fx, reach := newHeldFixture(t, c.web, c.zone)
			fx.setDomains(map[string]any{c.domain: certRecord(nowMs()-1000, "", "")})
			fx.orderer.handler = func(int, orderOpts) (string, error) { return "", errors.New("boom") }

			fx.s.ssl(c.domain)

			var got []string
			for _, o := range fx.orderer.callList() {
				got = append(got, o.ChallengeType)
			}
			if strings.Join(got, " ") != c.want {
				t.Fatalf("orders = %v, want %q", got, c.want)
			}
			if reach.zoneCalls != c.zoneCalls {
				t.Fatalf("dns checks = %d, want %d", reach.zoneCalls, c.zoneCalls)
			}
			st := fx.state(c.domain)
			if held := c.want == ""; held {
				// Not even an account registration may reach the CA.
				if fx.clients() != 0 || st.errorCount != 0 || st.holdReason == "" {
					t.Fatalf("clients = %d, state = %+v", fx.clients(), st)
				}
			} else if st.errorCount != 1 || st.holdReason != "" {
				t.Fatalf("state = %+v", st)
			}
		})
	}
}

func TestHoldSchedule(t *testing.T) {
	fx, reach := newHeldFixture(t, vNo, vNo)
	clock := time.Now()
	fx.s.now = func() time.Time { return clock }

	for i, minutes := range []int{1, 2, 4, 8, 16, 30, 30} {
		fx.s.ssl("example.com")
		if reach.probes() != i+1 {
			t.Fatalf("round %d: probes = %d", i+1, reach.probes())
		}
		want := time.Duration(minutes) * time.Minute
		if got := fx.state("example.com").holdUntil.Sub(clock); got != want {
			t.Fatalf("round %d: hold = %v, want %v", i+1, got, want)
		}
		clock = clock.Add(want - time.Second)
		fx.s.ssl("example.com")
		if reach.probes() != i+1 {
			t.Fatalf("round %d: probed inside the hold", i+1)
		}
		clock = clock.Add(2 * time.Second)
	}
	if fx.clients() != 0 {
		t.Fatal("a held domain reached the CA")
	}

	// The domain is repaired: the next check issues and clears the state.
	clock = clock.Add(maxHold)
	reach.set(vYes, vNo)
	fx.s.ssl("example.com")
	if len(fx.orderer.callList()) != 1 {
		t.Fatalf("orders = %d", len(fx.orderer.callList()))
	}
	if st := fx.state("example.com"); st != (domainState{}) {
		t.Fatalf("state = %+v", st)
	}
}

func TestHoldLogsAReasonOnce(t *testing.T) {
	fx, reach := newHeldFixture(t, vNo, vNo)
	var out bytes.Buffer
	stderr := logx.Stderr
	logx.Stderr = &out
	defer func() { logx.Stderr = stderr }()
	clock := time.Now()
	fx.s.now = func() time.Time { return clock }

	run := func() int {
		fx.s.ssl("example.com")
		clock = clock.Add(maxHold + time.Second)
		return strings.Count(out.String(), "not requested")
	}
	if n := run(); n != 1 || !strings.Contains(out.String(), "HTTP-01: gone; DNS-01: gone") {
		t.Fatalf("log = %q", out.String())
	}
	if n := run(); n != 1 {
		t.Fatalf("the same reason was logged %d times", n)
	}
	reach.set(verdict{reach: reachNo, reason: "parked"}, vNo)
	if n := run(); n != 2 {
		t.Fatalf("a new reason was not logged: %q", out.String())
	}
}

func TestRenewLiftsTheHold(t *testing.T) {
	fx, reach := newHeldFixture(t, vNo, vNo)
	fx.s.ssl("example.com")
	fx.s.ssl("example.com")
	if reach.probes() != 1 {
		t.Fatalf("probes = %d", reach.probes())
	}

	fx.s.Renew("example.com")
	fx.waitIdle(t)
	if reach.probes() != 2 {
		t.Fatal("renew waited for the hold")
	}
	if st := fx.state("example.com"); st.holdCount != 1 {
		t.Fatalf("the hold did not start over: %+v", st)
	}
}

// Domain changes come in through Renew, so a new subdomain is checked at once.
func TestDomainChangeLiftsTheHold(t *testing.T) {
	fx, reach := newHeldFixture(t, vNo, vNo)
	d := NewDomain(fx.cfg, fx.dns, fx.s, fx.proxy, fx.mail)
	fx.s.ssl("example.com")

	if r := d.Add(api.Operator, "shop.example.com", "myapp"); !r.Status {
		t.Fatalf("add = %+v", r)
	}
	fx.waitIdle(t)
	if reach.probes() != 2 {
		t.Fatalf("probes = %d after a subdomain was added", reach.probes())
	}
}

// A change during the check drops its result and runs a fresh one.
func TestPreflightCancelledByAChange(t *testing.T) {
	fx, reach := newHeldFixture(t, vNo, vNo)
	started := make(chan struct{})
	var once sync.Once
	reach.onHTTP = func(ctx context.Context) {
		first := false
		once.Do(func() { first = true })
		if first {
			close(started)
			<-ctx.Done()
		}
	}
	fx.s.Renew("example.com")
	<-started
	reach.set(vYes, vNo)
	fx.s.Renew("example.com")
	fx.waitIdle(t)

	if reach.probes() != 2 || len(fx.orderer.callList()) != 1 {
		t.Fatalf("probes = %d, orders = %d", reach.probes(), len(fx.orderer.callList()))
	}
}

func TestCheckSkipsNamesNoCAIssuesFor(t *testing.T) {
	fx, reach := newHeldFixture(t, vYes, vYes)
	fx.setDomains(map[string]any{
		"localhost": map[string]any{"appId": "myapp"},
		"1.2.3.4":   map[string]any{"appId": "myapp"},
	})
	fx.s.Check()
	fx.waitIdle(t)
	if reach.probes() != 0 || fx.clients() != 0 {
		t.Fatalf("probes = %d, clients = %d", reach.probes(), fx.clients())
	}
}

func TestPreflightEnabled(t *testing.T) {
	const staging = "https://acme-staging-v02.api.letsencrypt.org/directory"
	cases := []struct {
		env, directory string
		want           bool
	}{
		{"", letsEncryptURL, true},
		{"", staging, true},
		{"on", letsEncryptURL, true},
		{"off", letsEncryptURL, false},
		{" OFF ", letsEncryptURL, false},
		{"0", letsEncryptURL, false},
		{"false", staging, false},
		{"", "https://ca.internal/acme/directory", false},
		{"", "https://letsencrypt.org.evil.test/directory", false},
		{"", "http://127.0.0.1:9/directory", false},
	}
	for _, c := range cases {
		t.Setenv("ODAC_SSL_PREFLIGHT", c.env)
		t.Setenv("ODAC_ACME_URL", c.directory)
		if got := preflightEnabled(c.directory); got != c.want {
			t.Errorf("env %q, %s: enabled = %v", c.env, c.directory, got)
		}
		fx := newFixture(t)
		if s := NewSSL(fx.cfg, fx.dns, fx.proxy, fx.mail); (s.preflight != nil) != c.want {
			t.Errorf("env %q, %s: NewSSL preflight = %v", c.env, c.directory, s.preflight)
		}
	}
}
