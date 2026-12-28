package domains

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/acme"

	"odac/internal/logx"
)

// limitFixture runs one domain on a fake clock against a CA that answers with
// err, and records when each order was placed.
type limitFixture struct {
	*sslFixture
	reach  *fakeReach
	clock  time.Time
	err    error
	orders []time.Time
}

func newLimitFixture(t *testing.T, web, zone verdict) *limitFixture {
	t.Helper()
	fx := &limitFixture{clock: time.Now(), err: errors.New("validation failed")}
	fx.sslFixture, fx.reach = newHeldFixture(t, web, zone)
	fx.s.now = func() time.Time { return fx.clock }
	fx.orderer.handler = func(int, orderOpts) (string, error) {
		fx.orders = append(fx.orders, fx.clock)
		if fx.err != nil {
			return "", fx.err
		}
		return "mock-certificate", nil
	}
	return fx
}

// advance ticks the scan once a minute for d.
func (fx *limitFixture) advance(d time.Duration, tick func()) {
	for end := fx.clock.Add(d); fx.clock.Before(end); fx.clock = fx.clock.Add(time.Minute) {
		tick()
	}
}

func (fx *limitFixture) scanTick() { fx.s.scan() }

// worstHour is the most orders any hour saw. Each may be one failed validation.
func (fx *limitFixture) worstHour() int {
	worst := 0
	for i, from := range fx.orders {
		n := 0
		for _, at := range fx.orders[i:] {
			if at.Sub(from) < time.Hour {
				n++
			}
		}
		worst = max(worst, n)
	}
	return worst
}

func rateLimitError(retryAfter string) error {
	h := http.Header{}
	if retryAfter != "" {
		h.Set("Retry-After", retryAfter)
	}
	return fmt.Errorf("ACME order creation failed: %w", &acme.Error{
		StatusCode: http.StatusTooManyRequests, ProblemType: "urn:ietf:params:acme:error:rateLimited", Header: h,
	})
}

// Let's Encrypt allows 5 failed validations per name and hour. HTTP-01 and
// DNS-01 both fail here, the most expensive case.
func TestFailingOrdersStayUnderTheHourlyLimit(t *testing.T) {
	fx := newLimitFixture(t, vUnknown, vUnknown)

	fx.advance(time.Hour, fx.scanTick)
	if n := len(fx.orders); n != 4 {
		t.Fatalf("orders in the first hour = %d, want 4", n)
	}
	fx.advance(23*time.Hour, fx.scanTick)
	if n := len(fx.orders); n != 12 {
		t.Fatalf("orders in the first day = %d, want 12", n)
	}
	first := len(fx.orders)
	fx.advance(10*24*time.Hour, fx.scanTick)
	if perDay := float64(len(fx.orders)-first) / 10; perDay > 4 {
		t.Fatalf("orders a day in the long run = %v, want at most 4", perDay)
	}
	if n := fx.worstHour(); n >= 5 {
		t.Fatalf("orders in the worst hour = %d", n)
	}
}

// Neither an impatient operator nor a proof that keeps coming and going may
// push the domain over the hourly limit.
func TestLiftedBackoffsStayUnderTheHourlyLimit(t *testing.T) {
	fx := newLimitFixture(t, vUnknown, vUnknown)
	i := 0
	fx.advance(12*time.Hour, func() {
		if i++; i%7 == 0 {
			fx.reach.set(vYes, vUnknown)
		} else {
			fx.reach.set(vUnknown, vUnknown)
		}
		fx.s.Renew("example.com")
		fx.waitIdle(t)
	})
	if n := fx.worstHour(); n >= 5 {
		t.Fatalf("orders in the worst hour = %d", n)
	}
	if len(fx.orders) < 24 {
		t.Fatalf("orders = %d: renewing never shortened the backoff", len(fx.orders))
	}
}

// A CA that cannot be reached counts nothing, so the retry stays quick.
func TestUnreachableCARetriesSoon(t *testing.T) {
	fx := newLimitFixture(t, vYes, vNo)
	down := true
	client := fx.s.newClient
	fx.s.newClient = func() (acmeOrderer, error) {
		if down {
			return nil, errors.New("dial tcp: connection refused")
		}
		return client()
	}
	for i, want := range []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
		fx.scanTick()
		if got := fx.state("example.com").interval.Sub(fx.clock); got != want {
			t.Fatalf("attempt %d: wait = %v, want %v", i+1, got, want)
		}
		fx.clock = fx.clock.Add(want + time.Second)
	}
	down = false
	fx.scanTick()
	if got := fx.state("example.com").interval.Sub(fx.clock); got != 10*time.Minute {
		t.Fatalf("first failed order: wait = %v", got)
	}
}

func TestRateLimitIsRespected(t *testing.T) {
	for _, c := range []struct {
		label, retryAfter string
		want              time.Duration
	}{
		{"with Retry-After", "7200", 2 * time.Hour},
		{"without", "", time.Hour},
	} {
		t.Run(c.label, func(t *testing.T) {
			fx := newLimitFixture(t, vUnknown, vUnknown)
			fx.err = rateLimitError(c.retryAfter)
			fx.scanTick()
			if len(fx.orders) != 1 {
				t.Fatalf("orders = %d: DNS-01 was tried against a rate limit", len(fx.orders))
			}

			// Nothing lifts it: not the scan, not a proof, not the operator.
			fx.reach.set(vYes, vYes)
			fx.err = nil
			fx.advance(c.want, func() {
				fx.scanTick()
				fx.s.Renew("example.com")
				fx.waitIdle(t)
			})
			if len(fx.orders) != 1 {
				t.Fatalf("orders = %d inside the limit", len(fx.orders))
			}
			fx.clock = fx.clock.Add(time.Second)
			fx.scanTick()
			if len(fx.orders) != 2 {
				t.Fatalf("orders = %d after the limit", len(fx.orders))
			}
		})
	}
}

// The CA counts an order nobody waits for any more, so cancelling every run must
// not open the hourly limit either.
func TestCancelledOrdersStayUnderTheHourlyLimit(t *testing.T) {
	fx := newLimitFixture(t, vUnknown, vUnknown)
	order := fx.orderer.handler
	fx.orderer.handler = func(n int, o orderOpts) (string, error) {
		if n < 50 {
			fx.s.ssl("example.com") // cancels this run and queues another
		}
		return order(n, o)
	}
	fx.advance(3*time.Hour, func() {
		fx.s.Renew("example.com")
		fx.waitIdle(t)
	})
	if n := fx.worstHour(); n >= 5 {
		t.Fatalf("orders in the worst hour = %d", n)
	}
	if len(fx.orders) < 4 {
		t.Fatalf("orders = %d: the domain never got another try", len(fx.orders))
	}
}

// A config change during the order must not lose the limit it ran into.
func TestRateLimitSurvivesACancelledRun(t *testing.T) {
	fx := newLimitFixture(t, vYes, vNo)
	fx.err = rateLimitError("7200")
	order := fx.orderer.handler
	fx.orderer.handler = func(n int, o orderOpts) (string, error) {
		fx.s.ssl("example.com") // cancels this run and queues another
		return order(n, o)
	}
	fx.scanTick()
	fx.waitIdle(t)
	if len(fx.orders) != 1 {
		t.Fatalf("orders = %d, the queued run ignored the limit", len(fx.orders))
	}
	if got := fx.state("example.com").limitUntil.Sub(fx.clock); got != 2*time.Hour {
		t.Fatalf("limit = %v", got)
	}
}

// A request the limits refuse changes nothing and probes nothing.
func TestARefusedRequestLeavesTheStateAlone(t *testing.T) {
	t.Run("rate limit", func(t *testing.T) {
		fx := newLimitFixture(t, vUnknown, vUnknown)
		fx.err = rateLimitError("7200")
		fx.scanTick()
		fx.s.mu.Lock()
		st := fx.s.stateLocked("example.com")
		st.holdReason, st.holdCount, st.holdUntil = "held", 2, fx.clock.Add(time.Minute)
		st.proven = provenHTTP
		fx.s.mu.Unlock()

		before, probes := fx.state("example.com"), fx.reach.probes()
		fx.s.Renew("example.com")
		fx.waitIdle(t)
		if got := fx.state("example.com"); got != before {
			t.Fatalf("state = %+v, want %+v", got, before)
		}
		if n := fx.reach.probes(); n != probes {
			t.Fatalf("probes = %d, want %d", n, probes)
		}
	})
	t.Run("hourly limit", func(t *testing.T) {
		fx := newLimitFixture(t, vYes, vNo)
		fx.scanTick()
		fx.clock = fx.clock.Add(11 * time.Minute)
		fx.scanTick() // the second failure in the hour, each by both challenge types
		if len(fx.orders) != 4 {
			t.Fatalf("orders = %d", len(fx.orders))
		}
		proven, probes := fx.state("example.com").proven, fx.reach.probes()
		for range 3 {
			fx.s.Renew("example.com")
			fx.waitIdle(t)
		}
		if n := fx.reach.probes(); n != probes {
			t.Fatalf("probes = %d, want %d", n, probes)
		}
		if got := fx.state("example.com").proven; got != proven {
			t.Fatalf("proven = %v, want %v", got, proven)
		}
		fx.clock = fx.clock.Add(50 * time.Minute)
		fx.scanTick()
		if len(fx.orders) != 6 {
			t.Fatalf("orders = %d: the request did not shorten the backoff", len(fx.orders))
		}
	})
}

func TestProofEndsALongBackoff(t *testing.T) {
	fx := newLimitFixture(t, vUnknown, vNo)
	fx.advance(5*time.Hour, fx.scanTick) // orders at 0m, 10m, 70m, 250m
	if len(fx.orders) != 4 {
		t.Fatalf("orders = %d", len(fx.orders))
	}
	probes := fx.reach.probes()
	fx.advance(time.Hour, fx.scanTick)
	if n := fx.reach.probes() - probes; n < 5 || n > 7 {
		t.Fatalf("probes in an hour of backoff = %d", n)
	}
	if len(fx.orders) != 4 {
		t.Fatal("an unknown result ended the backoff")
	}

	fx.reach.set(vYes, vNo)
	fx.err = nil
	fx.advance(probeEvery+time.Minute, fx.scanTick)
	if len(fx.orders) != 5 {
		t.Fatalf("orders = %d: the proof did not end the backoff", len(fx.orders))
	}
}

// If the route already worked when the order failed, the cause is elsewhere
// (a CAA record, say) and seeing it work again proves nothing.
func TestKnownProofKeepsTheBackoff(t *testing.T) {
	fx := newLimitFixture(t, vYes, vNo)
	fx.scanTick()
	orders := len(fx.orders)
	fx.advance(9*time.Minute, fx.scanTick)
	if len(fx.orders) != orders || fx.reach.probes() != 1 {
		t.Fatalf("orders = %d, probes = %d", len(fx.orders), fx.reach.probes())
	}
}

// DNS-01 is a wildcard's only route, so once it is proven the backoff needs no
// more probes, each of which writes a record.
func TestAProvenWildcardIsNotProbedAgain(t *testing.T) {
	fx := newLimitFixture(t, vUnknown, vYes)
	fx.setDomains(map[string]any{"*.example.com": certRecord(nowMs()-1000, "", "")})
	fx.advance(30*time.Minute, fx.scanTick) // orders at 0m and 10m, then a long wait
	if len(fx.orders) != 2 {
		t.Fatalf("orders = %d", len(fx.orders))
	}
	if n := fx.reach.zoneCalls; n != 2 {
		t.Fatalf("probes = %d, want one per order", n)
	}
}

// A proof just after two failed orders waits for the hour to pass.
func TestProofWaitsForTheHourlyLimit(t *testing.T) {
	fx := newLimitFixture(t, vUnknown, vNo)
	start := fx.clock
	fx.advance(12*time.Minute, fx.scanTick)
	if len(fx.orders) != 2 {
		t.Fatalf("orders = %d", len(fx.orders))
	}
	fx.reach.set(vYes, vNo)
	fx.advance(90*time.Minute, fx.scanTick)
	if len(fx.orders) < 3 {
		t.Fatal("no order after the proof")
	}
	if got := fx.orders[2].Sub(start); got < time.Hour || got > time.Hour+2*time.Minute {
		t.Fatalf("third order after %v, want one hour", got)
	}
}

// Losing a certificate on disk must not order it again on every scan.
func TestUnsavedCertificateBacksOff(t *testing.T) {
	fx := newLimitFixture(t, vYes, vNo)
	fx.err = nil
	if err := os.MkdirAll(filepath.Join(fx.s.certDir, "example.com.crt"), 0o700); err != nil {
		t.Fatal(err) // a directory in the file's place fails the write, for root too
	}
	fx.advance(5*time.Minute, fx.scanTick)
	if len(fx.orders) != 1 {
		t.Fatalf("orders = %d", len(fx.orders))
	}
}

// The library retries a 429 until the order times out by default.
func TestClientStopsAtARateLimit(t *testing.T) {
	f := newFakeACME(t)
	limited := 0
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/new-order" {
			limited++
			f.head(w)
			w.Header().Set("Retry-After", "7200")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"type":"urn:ietf:params:acme:error:rateLimited","detail":"too many failed authorizations"}`))
			return
		}
		f.ts.Config.Handler.ServeHTTP(w, r)
	}))
	defer front.Close()
	backend := f.ts
	f.ts = &httptest.Server{URL: front.URL, Config: backend.Config} // the directory names the front

	client, err := newACMEClient(t.TempDir(), front.URL+"/directory", nil, logx.New("SSL"))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = client.Order(orderOpts{ChallengeType: "http-01", Domains: []string{"example.com"}})
	wait, ok := rateLimited(err)
	if !ok || wait != 2*time.Hour {
		t.Fatalf("rateLimited(%v) = %v, %v", err, wait, ok)
	}
	if limited != 1 || time.Since(start) > 10*time.Second {
		t.Fatalf("requests = %d in %v", limited, time.Since(start))
	}
}

func TestRateLimited(t *testing.T) {
	bare := &acme.Error{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"60"}}}
	for _, c := range []struct {
		label string
		err   error
		wait  time.Duration
		ok    bool
	}{
		{"nil", nil, 0, false},
		{"other", errors.New("x"), 0, false},
		{"timeout", context.DeadlineExceeded, 0, false},
		{"unauthorized", &acme.Error{StatusCode: 403, ProblemType: "urn:ietf:params:acme:error:unauthorized"}, 0, false},
		{"wrapped", rateLimitError("30"), 30 * time.Second, true},
		{"a date in the past", rateLimitError("Mon, 02 Jan 2006 15:04:05 GMT"), 0, true},
		{"429 without a problem type", bare, time.Minute, true},
	} {
		if wait, ok := rateLimited(c.err); wait != c.wait || ok != c.ok {
			t.Errorf("%s: %v, %v", c.label, wait, ok)
		}
	}
}
