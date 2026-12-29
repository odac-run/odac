package domains

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"odac/internal/logx"
)

var (
	vSilent = verdict{reach: reachUnknown, reason: "no answer from 9.0.0.1", elsewhere: true}
	vBlind  = verdict{reach: reachUnknown, reason: "the server cannot check its own address"}
)

func TestChallengePlanOptionalNames(t *testing.T) {
	const www, mail, shop = "www.example.com", "mail.example.com", "shop.example.com"
	all := []string{"example.com", www, mail}
	type names map[string]nameReach
	cases := []struct {
		label     string
		web, zone verdict // of every name not listed
		special   names
		asked     []string
		want      string // names of the order, "" when held
		types     string
	}{
		{"all fine", vYes, vNo, nil, all, "example.com www.example.com mail.example.com", "http-01 dns-01"},
		{"mail has no record", vYes, vNo, names{mail: {vNo, vNo}}, all, "example.com www.example.com", "http-01"},
		{"both have no record", vYes, vNo, names{www: {vNo, vNo}, mail: {vNo, vNo}}, all, "example.com", "http-01"},
		{"mail server elsewhere, port 80 closed", vYes, vNo, names{mail: {vSilent, vNo}}, all, "example.com www.example.com", "http-01"},
		{"mail points here, no NAT loopback", vYes, vNo, names{mail: {vBlind, vNo}}, all, "example.com www.example.com mail.example.com", "http-01"},
		{"DNS-01 covers what HTTP-01 cannot", vYes, vYes, names{mail: {vNo, vYes}}, all, "example.com www.example.com mail.example.com", "dns-01"},
		{"main name unsure, order goes ahead whole", vBlind, vNo, names{mail: {vSilent, vNo}}, all, "example.com www.example.com mail.example.com", "http-01"},
		{"main name unsure, mail would hold it", vBlind, vNo, names{mail: {vNo, vNo}}, all, "example.com www.example.com", "http-01"},
		{"main name fails", vYes, vNo, names{"example.com": {vNo, vNo}}, all, "", ""},
		{"a name the operator added fails", vYes, vNo, names{shop: {vNo, vNo}}, []string{"example.com", www, shop}, "", ""},
		{"both kinds fail", vYes, vNo, names{shop: {vNo, vNo}, mail: {vNo, vNo}}, []string{"example.com", mail, shop}, "", ""},
		{"www below a subdomain is not optional", vYes, vNo, names{"www.shop.example.com": {vNo, vNo}}, []string{"example.com", "www.shop.example.com"}, "", ""},
	}
	for _, c := range cases {
		t.Run(c.label, func(t *testing.T) {
			reach := &fakeReach{web: c.web, zone: c.zone}
			for name, v := range c.special {
				reach.setName(name, v.web, v.zone)
			}
			plan := challengePlan(context.Background(), reach, "example.com", c.asked)
			if c.want == "" {
				if len(plan.types) != 0 || plan.held == "" {
					t.Fatalf("plan = %+v, want it held", plan)
				}
				if strings.Contains(plan.held, "mail") {
					t.Fatalf("held for an optional name: %q", plan.held)
				}
				return
			}
			if got := strings.Join(plan.names, " "); got != c.want {
				t.Fatalf("names = %q, want %q", got, c.want)
			}
			if got := strings.Join(plan.types, " "); got != c.types {
				t.Fatalf("types = %q, want %q", got, c.types)
			}
			if len(plan.names)+len(plan.left) != len(c.asked) {
				t.Fatalf("a name got lost: %+v", plan)
			}
		})
	}
}

// The same through the real probe: Cloudflare in front of the site, and mail
// hosted at another provider or not at all.
func TestPreflightOptionalNamesBehindCDN(t *testing.T) {
	fx := newPreflightFixture(t)
	names := []string{"example.com", "www.example.com", "mail.example.com"}
	fx.net.records["example.com A"] = []string{cdnIP}
	fx.net.records["www.example.com A"] = []string{cdnIP}
	fx.net.serve(t, cdnIP+":80", fx.cdn(t))

	left := func() []string {
		var out []string
		for _, l := range challengePlan(context.Background(), fx.p, "example.com", names).left {
			out = append(out, l.name)
		}
		return out
	}
	want := []string{"mail.example.com"}
	if got := left(); !slices.Equal(got, want) {
		t.Fatalf("no record: left out %v", got)
	}
	fx.net.records["mail.example.com A"] = []string{strangerIP}
	if got := left(); !slices.Equal(got, want) {
		t.Fatalf("silent mail server elsewhere: left out %v", got)
	}
	fx.net.serve(t, strangerIP+":80", status(http.StatusForbidden))
	if got := left(); !slices.Equal(got, want) {
		t.Fatalf("refusing mail server elsewhere: left out %v", got)
	}
	// This server's own address, unreachable from inside: today's NAT setups.
	fx.net.records["mail.example.com A"] = []string{serverIP}
	if got := left(); got != nil {
		t.Fatalf("own address without loopback: left out %v", got)
	}
	// IPv6 only, which this server cannot try.
	delete(fx.net.records, "mail.example.com A")
	fx.net.records["mail.example.com AAAA"] = []string{cdnIPv6}
	fx.net.noIPv6 = true
	if got := left(); got != nil {
		t.Fatalf("untestable IPv6 address: left out %v", got)
	}
}

// optionalFixture is a domain on a fake clock whose certificate covers sans and
// whose CA issues whatever is asked.
func optionalFixture(t *testing.T, expiresIn time.Duration, sans []string, subs ...any) *limitFixture {
	t.Helper()
	fx := newLimitFixture(t, vYes, vNo)
	fx.err = nil
	path := writeCert(t, t.TempDir(), "example.com.crt", sans)
	fx.setDomains(map[string]any{
		"example.com": certRecord(float64(fx.clock.Add(expiresIn).UnixMilli()), "", path, subs...),
	})
	return fx
}

func (fx *limitFixture) ordered(t *testing.T, want ...string) {
	t.Helper()
	calls := fx.orderer.callList()
	if len(want) == 0 {
		if len(calls) != 0 {
			t.Fatalf("ordered %v", calls[0].Domains)
		}
		return
	}
	if len(calls) != 1 || !slices.Equal(calls[0].Domains, want) {
		t.Fatalf("orders = %+v, want one for %v", calls, want)
	}
}

const day = 24 * time.Hour

func TestOptionalNameLeftOutOfANewCertificate(t *testing.T) {
	var out bytes.Buffer
	stdout := logx.Stdout
	logx.Stdout = &out
	defer func() { logx.Stdout = stdout }()

	fx, reach := newHeldFixture(t, vYes, vNo)
	fx.setDomains(map[string]any{"example.com": certRecord(nowMs()-1000, "", "", "www", "mail")})
	reach.setName("mail.example.com", verdict{reach: reachNo, reason: "mail.example.com: it has no record"}, vNo)
	fx.s.ssl("example.com")

	calls := fx.orderer.callList()
	if len(calls) != 1 || !slices.Equal(calls[0].Domains, []string{"example.com", "www.example.com"}) {
		t.Fatalf("orders = %+v", calls)
	}
	if !strings.Contains(out.String(), "without mail.example.com") || !strings.Contains(out.String(), "it has no record") {
		t.Fatalf("log = %q", out.String())
	}
}

// A certificate without mail is complete until mail works: no order, no hold, no
// log line, and one check every half hour.
func TestOptionalNameJoinsOnceItWorks(t *testing.T) {
	fx := optionalFixture(t, 80*day, []string{"example.com", "www.example.com"}, "www", "mail")
	fx.reach.setName("mail.example.com", vNo, vNo)
	var out bytes.Buffer
	stdout, stderr := logx.Stdout, logx.Stderr
	logx.Stdout, logx.Stderr = &out, &out
	defer func() { logx.Stdout, logx.Stderr = stdout, stderr }()

	fx.advance(day, fx.scanTick)
	fx.ordered(t)
	if n := fx.reach.probes(); n < 40 || n > 48 {
		t.Fatalf("checks in a day = %d", n)
	}
	if st := fx.state("example.com"); st.holdReason != "" || st.errorCount != 0 {
		t.Fatalf("state = %+v", st)
	}
	if strings.Contains(out.String(), "example.com") {
		t.Fatalf("log = %q", out.String())
	}

	// Trouble with the site itself is no reason to complain either.
	fx.reach.set(vNo, vNo)
	fx.advance(time.Hour, fx.scanTick)
	fx.ordered(t)
	if st := fx.state("example.com"); st.holdReason != "" {
		t.Fatalf("held although the certificate is valid: %+v", st)
	}

	fx.reach.set(vYes, vNo)
	fx.reach.setName("mail.example.com", vYes, vNo)
	for range 40 {
		if len(fx.orders) == 0 {
			fx.advance(time.Minute, fx.scanTick)
		}
	}
	fx.ordered(t, "example.com", "www.example.com", "mail.example.com")
}

// Renewal starts weeks before the end, so a name that worked is not dropped for
// an outage, and does not cost the certificate either.
func TestOptionalNameIsKeptUntilTheEndIsNear(t *testing.T) {
	names := []string{"example.com", "www.example.com", "mail.example.com"}
	fx := optionalFixture(t, 90*day, names, "www", "mail")
	issued := fx.clock
	fx.clock = issued.Add(65 * day) // past two thirds
	fx.reach.setName("mail.example.com", vNo, vNo)

	fx.scanTick()
	fx.ordered(t)
	if st := fx.state("example.com"); !strings.Contains(st.holdReason, "still covers mail.example.com") {
		t.Fatalf("state = %+v", st)
	}

	t.Run("it comes back", func(t *testing.T) {
		fx := optionalFixture(t, 90*day, names, "www", "mail")
		fx.clock = fx.clock.Add(65 * day)
		fx.reach.setName("mail.example.com", vNo, vNo)
		fx.scanTick()
		fx.reach.setName("mail.example.com", vYes, vNo)
		fx.clock = fx.clock.Add(6 * time.Minute)
		fx.scanTick()
		fx.ordered(t, names...)
	})

	// writeCert's certificates end after 90 days.
	fx.clock = issued.Add(83*day - time.Hour)
	fx.scanTick()
	fx.ordered(t)
	fx.clock = fx.clock.Add(2 * time.Hour)
	fx.scanTick()
	fx.ordered(t, "example.com", "www.example.com")
}

// A new subdomain must not wait months for a broken mail record.
func TestRequiredNameOutweighsAnOptionalOne(t *testing.T) {
	fx := optionalFixture(t, 80*day, []string{"example.com", "mail.example.com"}, "mail", "shop")
	fx.reach.setName("mail.example.com", vNo, vNo)
	fx.scanTick()
	fx.ordered(t, "example.com", "shop.example.com")
}

// Without the preflight nothing is known about any name, so all are asked for.
func TestOptionalNamesWithoutPreflight(t *testing.T) {
	fx := optionalFixture(t, 80*day, []string{"example.com"}, "www", "mail")
	fx.s.preflight = nil
	fx.scanTick()
	fx.ordered(t, "example.com", "www.example.com", "mail.example.com")
}
