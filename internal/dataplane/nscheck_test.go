package dataplane

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// fakeDNSNet simulates public resolvers and parent authoritative nameservers
// for CheckNameservers tests without touching the real network.
type fakeDNSNet struct {
	mu      sync.Mutex
	queries int
	// handlers keyed by server address (e.g. "r1", "192.5.6.53:53")
	handlers map[string]func(ctx context.Context, r *dns.Msg) (*dns.Msg, error)
}

func newFakeDNSNet() *fakeDNSNet {
	return &fakeDNSNet{handlers: map[string]func(context.Context, *dns.Msg) (*dns.Msg, error){}}
}

func (f *fakeDNSNet) Exchange(ctx context.Context, server string, m *dns.Msg) (*dns.Msg, error) {
	f.mu.Lock()
	f.queries++
	h := f.handlers[server]
	f.mu.Unlock()
	if h == nil {
		return nil, errors.New("unreachable")
	}
	return h(ctx, m)
}

func (f *fakeDNSNet) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queries
}

func rrNS(owner, target string) dns.RR {
	return &dns.NS{
		Hdr: dns.RR_Header{Name: dns.Fqdn(owner), Rrtype: dns.TypeNS, Class: dns.ClassINET, Ttl: 300},
		Ns:  dns.Fqdn(target),
	}
}

func rrA(owner, ip string) dns.RR {
	return &dns.A{
		Hdr: dns.RR_Header{Name: dns.Fqdn(owner), Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
		A:   net.ParseIP(ip).To4(),
	}
}

func rrAAAA(owner, ip string) dns.RR {
	return &dns.AAAA{
		Hdr:  dns.RR_Header{Name: dns.Fqdn(owner), Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: 300},
		AAAA: net.ParseIP(ip).To16(),
	}
}

func rrSOA(owner string) dns.RR {
	return &dns.SOA{
		Hdr:     dns.RR_Header{Name: dns.Fqdn(owner), Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 300},
		Ns:      "ns1." + dns.Fqdn(owner),
		Mbox:    "hostmaster." + dns.Fqdn(owner),
		Serial:  1,
		Refresh: 3600,
		Retry:   600,
		Expire:  86400,
		Minttl:  300,
	}
}

// setupResolver wires 3 fake public resolvers ("r1", "r2", "r3") that know
// parentZone -> parentNS -> parentIP, and answer SOA for domain with soaRcode.
func setupResolvers(net *fakeDNSNet, parentZone, parentNS, parentIP, domain string, soaRcode int) {
	for _, r := range []string{"r1", "r2", "r3"} {
		net.handlers[r] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
			m := new(dns.Msg)
			m.SetReply(q)
			m.RecursionAvailable = true
			name := strings.ToLower(strings.TrimSuffix(q.Question[0].Name, "."))
			qtype := q.Question[0].Qtype
			switch {
			case name == parentZone && qtype == dns.TypeNS:
				m.Answer = []dns.RR{rrNS(parentZone, parentNS)}
			case name == parentNS && qtype == dns.TypeA && !strings.Contains(parentIP, ":"):
				m.Answer = []dns.RR{rrA(parentNS, parentIP)}
			case name == parentNS && qtype == dns.TypeAAAA && strings.Contains(parentIP, ":"):
				m.Answer = []dns.RR{rrAAAA(parentNS, parentIP)}
			case name == domain && qtype == dns.TypeSOA:
				m.Rcode = soaRcode
				if soaRcode == dns.RcodeSuccess {
					m.Answer = []dns.RR{rrSOA(domain)}
				}
			default:
				m.Rcode = dns.RcodeSuccess // NODATA
			}
			return m, nil
		}
	}
}

func newCheckDNS(t *testing.T, v4, v6 []IPEntry, net *fakeDNSNet) *DNS {
	t.Helper()
	d := newZoneDNS(t, newControlServer(t))
	d.nsExchange = net
	d.nsResolvers = func() []string { return []string{"r1", "r2", "r3"} }
	d.nsTimeout = 2 * time.Second
	d.nsCacheTTL = 15 * time.Second
	d.detect.localAddrs = func() []localAddr { return nil }
	d.detect.reverse = func(context.Context, string) ([]string, error) { return nil, context.Canceled }
	d.detect.ptrBudget = 50 * time.Millisecond
	setIPs(d, v4, v6)
	return d
}

func hostStatuses(t *testing.T, res map[string]any) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	hosts, _ := res["hosts"].([]any)
	for _, h := range hosts {
		hm := h.(map[string]any)
		out[hm["name"].(string)] = hm
	}
	return out
}

func TestNSCheckRefusals(t *testing.T) {
	d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", "")}, nil, newFakeDNSNet())
	for _, tc := range []struct {
		domain any
		code   string
	}{
		{"", nsCodeInvalid},
		{123, nsCodeInvalid},
		{"missing.example", nsCodeNoZone},
		{"__proto__", nsCodeNoZone},
	} {
		res := d.CheckNameservers(tc.domain)
		if res.Status {
			t.Errorf("%v: unexpectedly succeeded", tc.domain)
			continue
		}
		data, _ := res.Data.(map[string]any)
		if data["code"] != tc.code {
			t.Errorf("%v: code = %v, want %s", tc.domain, data["code"], tc.code)
		}
	}
}

func TestNSCheckStatuses(t *testing.T) {
	const parentIP = "192.5.6.53"
	const parentServer = parentIP + ":53"

	t.Run("ok with auto IP on second own public address", func(t *testing.T) {
		fnet := newFakeDNSNet()
		setupResolvers(fnet, "com", "a.gtld.example", parentIP, "example.com", dns.RcodeSuccess)
		fnet.handlers[parentServer] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
			m := new(dns.Msg)
			m.SetReply(q)
			m.Ns = []dns.RR{rrNS("example.com", "ns1.example.com"), rrNS("example.com", "ns2.example.com")}
			m.Extra = []dns.RR{rrA("ns1.example.com", "203.0.113.2"), rrA("ns2.example.com", "203.0.113.1")}
			return m, nil
		}

		d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", ""), pub("203.0.113.2", "")}, nil, fnet)
		d.Record(map[string]any{"name": "example.com", "type": "A", "value": "203.0.113.1"})

		res := d.CheckNameservers("example.com")
		if !res.Status {
			t.Fatalf("failed: %v", res)
		}
		data := res.Data.(map[string]any)
		st := hostStatuses(t, data)
		if st["ns1.example.com"]["status"] != nsStatusOK || st["ns2.example.com"]["status"] != nsStatusOK {
			t.Fatalf("statuses = %v", st)
		}
		if foreign := data["foreign"].([]string); len(foreign) != 0 {
			t.Errorf("foreign = %v, want empty", foreign)
		}
		// ns1 auto address should be pinned to the glue IP 203.0.113.2.
		if st["ns1.example.com"]["ip"] != "203.0.113.2" {
			t.Errorf("ns1 pinned ip = %v, want 203.0.113.2", st["ns1.example.com"]["ip"])
		}
		if got := storedNS(t, d, "example.com").Hosts[0].Auto; got != "203.0.113.2" {
			t.Errorf("stored auto = %s, want 203.0.113.2", got)
		}
	})

	t.Run("missing and foreign NS", func(t *testing.T) {
		fnet := newFakeDNSNet()
		setupResolvers(fnet, "com", "a.gtld.example", parentIP, "example.com", dns.RcodeSuccess)
		fnet.handlers[parentServer] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
			m := new(dns.Msg)
			m.SetReply(q)
			m.Ns = []dns.RR{rrNS("example.com", "ns1.example.com"), rrNS("example.com", "ns1.other.example")}
			m.Extra = []dns.RR{rrA("ns1.example.com", "203.0.113.1")}
			return m, nil
		}

		d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", "")}, nil, fnet)
		d.Record(map[string]any{"name": "example.com", "type": "A", "value": "203.0.113.1"})

		data := d.CheckNameservers("example.com").Data.(map[string]any)
		st := hostStatuses(t, data)
		if st["ns1.example.com"]["status"] != nsStatusOK {
			t.Errorf("ns1 = %v, want ok", st["ns1.example.com"])
		}
		if st["ns2.example.com"]["status"] != nsStatusMissing {
			t.Errorf("ns2 = %v, want missing", st["ns2.example.com"])
		}
		if foreign := data["foreign"].([]string); !reflect.DeepEqual(foreign, []string{"ns1.other.example"}) {
			t.Errorf("foreign = %v, want [ns1.other.example]", foreign)
		}
	})

	t.Run("authoritative NXDOMAIN means all missing", func(t *testing.T) {
		fnet := newFakeDNSNet()
		setupResolvers(fnet, "com", "a.gtld.example", parentIP, "example.com", dns.RcodeNameError)
		fnet.handlers[parentServer] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
			m := new(dns.Msg)
			m.SetReply(q)
			m.Authoritative = true
			m.Rcode = dns.RcodeNameError
			m.Ns = []dns.RR{rrSOA("com")}
			return m, nil
		}

		d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", "")}, nil, fnet)
		d.Record(map[string]any{"name": "example.com", "type": "A", "value": "203.0.113.1"})

		data := d.CheckNameservers("example.com").Data.(map[string]any)
		st := hostStatuses(t, data)
		if st["ns1.example.com"]["status"] != nsStatusMissing || st["ns2.example.com"]["status"] != nsStatusMissing {
			t.Fatalf("statuses = %v, want all missing", st)
		}
	})

	t.Run("wrong_ip on foreign glue and manual mismatch", func(t *testing.T) {
		fnet := newFakeDNSNet()
		setupResolvers(fnet, "com", "a.gtld.example", parentIP, "example.com", dns.RcodeSuccess)
		fnet.handlers[parentServer] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
			m := new(dns.Msg)
			m.SetReply(q)
			m.Ns = []dns.RR{rrNS("example.com", "ns1.example.com"), rrNS("example.com", "ns2.example.com")}
			m.Extra = []dns.RR{rrA("ns1.example.com", "198.51.100.99"), rrA("ns2.example.com", "203.0.113.1")}
			return m, nil
		}

		d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", ""), pub("203.0.113.2", "")}, nil, fnet)
		d.Record(map[string]any{"name": "example.com", "type": "A", "value": "203.0.113.1"})
		// Manually pick 203.0.113.2 for ns2 while glue has 203.0.113.1.
		if res := d.SetNameservers("example.com", []any{
			map[string]any{"label": "ns1", "ip": ""},
			map[string]any{"label": "ns2", "ip": "203.0.113.2"},
		}); !res.Status {
			t.Fatalf("SetNameservers: %v", res)
		}

		data := d.CheckNameservers("example.com").Data.(map[string]any)
		st := hostStatuses(t, data)
		if st["ns1.example.com"]["status"] != nsStatusWrongIP || st["ns1.example.com"]["found"] != "198.51.100.99" {
			t.Errorf("ns1 = %v, want wrong_ip/198.51.100.99", st["ns1.example.com"])
		}
		if st["ns2.example.com"]["status"] != nsStatusWrongIP || st["ns2.example.com"]["found"] != "203.0.113.1" {
			t.Errorf("ns2 = %v, want wrong_ip/203.0.113.1", st["ns2.example.com"])
		}
	})

	t.Run("IPv6 glue", func(t *testing.T) {
		fnet := newFakeDNSNet()
		setupResolvers(fnet, "com", "a.gtld.example", parentIP, "example.com", dns.RcodeSuccess)
		fnet.handlers[parentServer] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
			m := new(dns.Msg)
			m.SetReply(q)
			m.Ns = []dns.RR{rrNS("example.com", "ns1.example.com"), rrNS("example.com", "ns2.example.com")}
			m.Extra = []dns.RR{rrAAAA("ns1.example.com", "2001:0db8::1"), rrAAAA("ns2.example.com", "2001:db8::2")}
			return m, nil
		}

		d := newCheckDNS(t, nil, []IPEntry{pub("2001:db8::1", "")}, fnet)
		d.Record(map[string]any{"name": "example.com", "type": "AAAA", "value": "2001:db8::1"})

		data := d.CheckNameservers("example.com").Data.(map[string]any)
		st := hostStatuses(t, data)
		if st["ns1.example.com"]["status"] != nsStatusOK {
			t.Errorf("ns1 = %v, want ok", st["ns1.example.com"])
		}
		if st["ns2.example.com"]["status"] != nsStatusWrongIP || st["ns2.example.com"]["found"] != "2001:db8::2" {
			t.Errorf("ns2 = %v, want wrong_ip/2001:db8::2", st["ns2.example.com"])
		}
	})

	t.Run("no_answer when majority of resolvers SERVFAIL", func(t *testing.T) {
		fnet := newFakeDNSNet()
		setupResolvers(fnet, "com", "a.gtld.example", parentIP, "example.com", dns.RcodeServerFailure)
		fnet.handlers[parentServer] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
			m := new(dns.Msg)
			m.SetReply(q)
			m.Ns = []dns.RR{rrNS("example.com", "ns1.example.com"), rrNS("example.com", "ns2.example.com")}
			m.Extra = []dns.RR{rrA("ns1.example.com", "203.0.113.1"), rrA("ns2.example.com", "203.0.113.1")}
			return m, nil
		}

		d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", "")}, nil, fnet)
		d.Record(map[string]any{"name": "example.com", "type": "A", "value": "203.0.113.1"})

		data := d.CheckNameservers("example.com").Data.(map[string]any)
		st := hostStatuses(t, data)
		if st["ns1.example.com"]["status"] != nsStatusNoAnswer || st["ns2.example.com"]["status"] != nsStatusNoAnswer {
			t.Fatalf("statuses = %v, want no_answer", st)
		}
	})

	t.Run("intercepted parent reply with RA=1 yields unknown", func(t *testing.T) {
		fnet := newFakeDNSNet()
		setupResolvers(fnet, "com", "a.gtld.example", parentIP, "example.com", dns.RcodeSuccess)
		fnet.handlers[parentServer] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
			m := new(dns.Msg)
			m.SetReply(q)
			m.RecursionAvailable = true
			m.Ns = []dns.RR{rrNS("example.com", "ns1.example.com")}
			return m, nil
		}

		d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", "")}, nil, fnet)
		d.Record(map[string]any{"name": "example.com", "type": "A", "value": "203.0.113.1"})

		data := d.CheckNameservers("example.com").Data.(map[string]any)
		st := hostStatuses(t, data)
		if st["ns1.example.com"]["status"] != nsStatusUnknown || st["ns2.example.com"]["status"] != nsStatusUnknown {
			t.Fatalf("statuses = %v, want unknown", st)
		}
	})

	t.Run("unreachable parent yields unknown", func(t *testing.T) {
		fnet := newFakeDNSNet()
		setupResolvers(fnet, "com", "a.gtld.example", parentIP, "example.com", dns.RcodeSuccess)
		// parentServer intentionally unregistered -> unreachable.

		d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", "")}, nil, fnet)
		d.Record(map[string]any{"name": "example.com", "type": "A", "value": "203.0.113.1"})

		data := d.CheckNameservers("example.com").Data.(map[string]any)
		st := hostStatuses(t, data)
		if st["ns1.example.com"]["status"] != nsStatusUnknown || st["ns2.example.com"]["status"] != nsStatusUnknown {
			t.Fatalf("statuses = %v, want unknown", st)
		}
	})

	t.Run("manual apex NS records stay read-only and report status", func(t *testing.T) {
		fnet := newFakeDNSNet()
		setupResolvers(fnet, "com", "a.gtld.example", parentIP, "example.com", dns.RcodeSuccess)
		fnet.handlers[parentServer] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
			m := new(dns.Msg)
			m.SetReply(q)
			m.Ns = []dns.RR{rrNS("example.com", "ns1.external.example")}
			return m, nil
		}

		d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", "")}, nil, fnet)
		d.Record(map[string]any{"name": "example.com", "type": "NS", "value": "ns1.external.example"})
		d.Record(map[string]any{"name": "example.com", "type": "NS", "value": "ns2.external.example"})

		data := d.CheckNameservers("example.com").Data.(map[string]any)
		if data["editable"] != false {
			t.Errorf("editable = %v, want false", data["editable"])
		}
		st := hostStatuses(t, data)
		if st["ns1.external.example"]["status"] != nsStatusOK || st["ns2.external.example"]["status"] != nsStatusMissing {
			t.Fatalf("statuses = %v", st)
		}
	})
}

func TestNSCheckReconcileRetiredAndMissingAuto(t *testing.T) {
	const parentIP = "192.5.6.53"
	const parentServer = parentIP + ":53"

	fnet := newFakeDNSNet()
	setupResolvers(fnet, "com", "a.gtld.example", parentIP, "example.com", dns.RcodeSuccess)
	// Start with authoritative NXDOMAIN so both hosts are missing.
	parentMode := "missing"
	fnet.handlers[parentServer] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
		m := new(dns.Msg)
		m.SetReply(q)
		if parentMode == "missing" {
			m.Authoritative = true
			m.Rcode = dns.RcodeNameError
			m.Ns = []dns.RR{rrSOA("com")}
			return m, nil
		}
		if parentMode == "old names" {
			m.Ns = []dns.RR{rrNS("example.com", "ns1.example.com"), rrNS("example.com", "ns.other.net")}
			m.Extra = []dns.RR{rrA("ns1.example.com", "203.0.113.1")}
			return m, nil
		}
		m.Ns = []dns.RR{rrNS("example.com", "dns1.example.com"), rrNS("example.com", "dns2.example.com")}
		m.Extra = []dns.RR{rrA("dns1.example.com", "203.0.113.2"), rrA("dns2.example.com", "203.0.113.1")}
		return m, nil
	}

	d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", "")}, nil, fnet)
	d.Record(map[string]any{"name": "example.com", "type": "A", "value": "203.0.113.1"})

	// Rename ns1/ns2 -> dns1/dns2, retiring ns1 and ns2.
	if res := d.SetNameservers("example.com", []any{
		map[string]any{"label": "dns1", "ip": ""},
		map[string]any{"label": "dns2", "ip": ""},
	}); !res.Status {
		t.Fatalf("SetNameservers: %v", res)
	}
	if len(storedNS(t, d, "example.com").Retired) != 2 {
		t.Fatalf("expected 2 retired hosts, got %v", storedNS(t, d, "example.com").Retired)
	}

	// A new local IP with PTR for dns1.example.com appears on the host.
	d.detect.localAddrs = func() []localAddr {
		return []localAddr{{iface: "eth0", addr: "203.0.113.2"}}
	}
	d.detect.reverse = func(_ context.Context, addr string) ([]string, error) {
		if addr == "203.0.113.2" {
			return []string{"dns1.example.com."}, nil
		}
		return nil, context.Canceled
	}

	// Check sees missing -> refreshes local IPs, re-picks dns1's auto IP to 203.0.113.2, keeps retired hosts.
	data := d.CheckNameservers("example.com").Data.(map[string]any)
	st := hostStatuses(t, data)
	if st["dns1.example.com"]["ip"] != "203.0.113.2" {
		t.Errorf("dns1 auto ip = %v, want 203.0.113.2", st["dns1.example.com"]["ip"])
	}
	if len(storedNS(t, d, "example.com").Retired) != 2 {
		t.Errorf("retired cleared while missing: %v", storedNS(t, d, "example.com").Retired)
	}
	addrs, _ := data["addresses"].([]any)
	if len(addrs) != 2 {
		t.Errorf("addresses = %v, want 2 including refreshed local IP", addrs)
	}

	// The registrar still lists an old name next to another provider's: only the latter is foreign.
	d.invalidateNSCheckCache()
	parentMode = "old names"
	data = d.CheckNameservers("example.com").Data.(map[string]any)
	if got := data["foreign"]; !reflect.DeepEqual(got, []string{"ns.other.net"}) {
		t.Errorf("foreign = %v, want only ns.other.net", got)
	}
	if len(storedNS(t, d, "example.com").Retired) != 2 {
		t.Errorf("retired cleared while the registrar lists an old name")
	}

	// Now registrar updates to dns1/dns2; invalidate cache and re-check -> retired hosts clear.
	d.invalidateNSCheckCache()
	parentMode = "ok"
	data = d.CheckNameservers("example.com").Data.(map[string]any)
	st = hostStatuses(t, data)
	if st["dns1.example.com"]["status"] != nsStatusOK || st["dns2.example.com"]["status"] != nsStatusOK {
		t.Fatalf("statuses = %v, want ok", st)
	}
	if len(storedNS(t, d, "example.com").Retired) != 0 {
		t.Errorf("retired not cleared after ok: %v", storedNS(t, d, "example.com").Retired)
	}
}

func TestNSCheckCacheAndSingleflight(t *testing.T) {
	const parentIP = "192.5.6.53"
	const parentServer = parentIP + ":53"

	fnet := newFakeDNSNet()
	setupResolvers(fnet, "com", "a.gtld.example", parentIP, "example.com", dns.RcodeSuccess)

	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var parentCalls atomic.Int32
	fnet.handlers[parentServer] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
		parentCalls.Add(1)
		entered <- struct{}{}
		<-release
		m := new(dns.Msg)
		m.SetReply(q)
		m.Ns = []dns.RR{rrNS("example.com", "ns1.example.com"), rrNS("example.com", "ns2.example.com")}
		m.Extra = []dns.RR{rrA("ns1.example.com", "203.0.113.1"), rrA("ns2.example.com", "203.0.113.1")}
		return m, nil
	}

	d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", "")}, nil, fnet)
	d.Record(map[string]any{"name": "example.com", "type": "A", "value": "203.0.113.1"})

	// Two concurrent calls coalesce into one parent query.
	var wg sync.WaitGroup
	wg.Add(2)
	for range 2 {
		go func() {
			defer wg.Done()
			res := d.CheckNameservers("example.com")
			if !res.Status {
				t.Errorf("CheckNameservers failed: %v", res)
			}
		}()
	}
	<-entered
	time.Sleep(30 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := parentCalls.Load(); got != 1 {
		t.Fatalf("parent queries during concurrent checks = %d, want 1", got)
	}

	// Subsequent call hits the short cache.
	before := fnet.count()
	res := d.CheckNameservers("example.com")
	if !res.Status {
		t.Fatalf("cached check failed: %v", res)
	}
	if fnet.count() != before {
		t.Errorf("cache miss: queries went from %d to %d", before, fnet.count())
	}
}

func TestNSCheckBackgroundStaggered(t *testing.T) {
	const parentIP = "192.5.6.53"
	const parentServer = parentIP + ":53"

	fnet := newFakeDNSNet()
	setupResolvers(fnet, "com", "a.gtld.example", parentIP, "alpha.com", dns.RcodeSuccess)
	// Also answer SOA for beta.com on the resolvers.
	for _, r := range []string{"r1", "r2", "r3"} {
		orig := fnet.handlers[r]
		fnet.handlers[r] = func(ctx context.Context, q *dns.Msg) (*dns.Msg, error) {
			name := strings.ToLower(strings.TrimSuffix(q.Question[0].Name, "."))
			if name == "beta.com" && q.Question[0].Qtype == dns.TypeSOA {
				m := new(dns.Msg)
				m.SetReply(q)
				m.RecursionAvailable = true
				m.Answer = []dns.RR{rrSOA("beta.com")}
				return m, nil
			}
			return orig(ctx, q)
		}
	}

	var mu sync.Mutex
	var checked []string
	fnet.handlers[parentServer] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
		dom := strings.ToLower(strings.TrimSuffix(q.Question[0].Name, "."))
		mu.Lock()
		checked = append(checked, dom)
		mu.Unlock()
		m := new(dns.Msg)
		m.SetReply(q)
		m.Ns = []dns.RR{rrNS(dom, "dns1."+dom), rrNS(dom, "dns2."+dom)}
		m.Extra = []dns.RR{rrA("dns1."+dom, "203.0.113.1"), rrA("dns2."+dom, "203.0.113.1")}
		return m, nil
	}

	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", "")}, nil, fnet)
	d.clock = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	d.bgInitial = time.Minute
	d.bgGap = 10 * time.Second
	d.bgInterval = time.Hour
	d.mu.Lock()
	d.active = true
	d.spawnable = true
	d.bgCtx, d.bgCancel = context.WithCancel(context.Background())
	d.mu.Unlock()
	t.Cleanup(d.Stop)

	for _, dom := range []string{"alpha.com", "beta.com"} {
		d.Record(map[string]any{"name": dom, "type": "A", "value": "203.0.113.1"})
		d.SetNameservers(dom, []any{
			map[string]any{"label": "dns1", "ip": ""},
			map[string]any{"label": "dns2", "ip": ""},
		})
	}

	// First tick arms initial delay; nothing runs yet.
	d.Check()
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	if len(checked) != 0 {
		t.Fatalf("checked before initial delay: %v", checked)
	}
	mu.Unlock()

	bgIdle := func() bool {
		d.nsMu.Lock()
		defer d.nsMu.Unlock()
		return !d.bgRunning
	}

	// Advance past initial delay: checks alpha.com only.
	clockMu.Lock()
	now = now.Add(2 * time.Minute)
	clockMu.Unlock()
	d.Check()
	waitFor(t, func() bool {
		mu.Lock()
		n := len(checked)
		mu.Unlock()
		return n == 1 && bgIdle()
	})

	// Advance past stagger gap: checks beta.com.
	clockMu.Lock()
	now = now.Add(15 * time.Second)
	clockMu.Unlock()
	d.Check()
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(checked) == 2 && bgIdle()
	})

	// Both zones should have had their retired ns1/ns2 cleared.
	for _, dom := range []string{"alpha.com", "beta.com"} {
		if got := storedNS(t, d, dom).Retired; len(got) != 0 {
			t.Errorf("%s retired = %v, want empty", dom, got)
		}
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func TestNSCheckMultiLabelParentWalk(t *testing.T) {
	const parentIP = "192.5.6.54"
	const parentServer = parentIP + ":53"

	fnet := newFakeDNSNet()
	// co.uk has NS records; example.co.uk has none at resolvers, so app.example.co.uk walks up to co.uk.
	setupResolvers(fnet, "co.uk", "ns1.nic.example", parentIP, "app.example.co.uk", dns.RcodeSuccess)
	fnet.handlers[parentServer] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
		m := new(dns.Msg)
		m.SetReply(q)
		m.Ns = []dns.RR{rrNS("app.example.co.uk", "ns1.app.example.co.uk"), rrNS("app.example.co.uk", "ns2.app.example.co.uk")}
		m.Extra = []dns.RR{rrA("ns1.app.example.co.uk", "203.0.113.1"), rrA("ns2.app.example.co.uk", "203.0.113.1")}
		return m, nil
	}

	d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", "")}, nil, fnet)
	d.Record(map[string]any{"name": "app.example.co.uk", "type": "A", "value": "203.0.113.1"})

	data := d.CheckNameservers("app.example.co.uk").Data.(map[string]any)
	st := hostStatuses(t, data)
	if st["ns1.app.example.co.uk"]["status"] != nsStatusOK || st["ns2.app.example.co.uk"]["status"] != nsStatusOK {
		t.Fatalf("statuses = %v, want ok", st)
	}
}

// The owner of the parent zone picks its nameservers' addresses. One inside the
// network must never be asked, least of all this server's own odac-dns.
func TestNSCheckAsksOnlyPublicParents(t *testing.T) {
	for _, parentIP := range []string{"127.0.0.1", "10.0.0.53", "169.254.169.254", "::1", "fd00::53", "::ffff:127.0.0.1"} {
		t.Run(parentIP, func(t *testing.T) {
			fnet := newFakeDNSNet()
			setupResolvers(fnet, "attacker.example", "ns1.attacker.example", parentIP, "app.attacker.example", dns.RcodeSuccess)
			asked := false
			parent := func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
				asked = true
				m := new(dns.Msg)
				m.SetReply(q)
				m.Authoritative = true
				return m, nil
			}
			fnet.handlers[net.JoinHostPort(parentIP, "53")] = parent
			fnet.handlers["127.0.0.1:53"] = parent

			d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", "")}, nil, fnet)
			d.Record(map[string]any{"name": "app.attacker.example", "type": "A", "value": "203.0.113.1"})
			st := hostStatuses(t, d.CheckNameservers("app.attacker.example").Data.(map[string]any))
			if asked {
				t.Fatal("a private address was asked")
			}
			if got := st["ns1.app.attacker.example"]["status"]; got != nsStatusUnknown {
				t.Fatalf("status = %v, want unknown", got)
			}
		})
	}
}

// A server without IPv4 reaches no IPv4 nameserver, however many the parent has.
func TestResolveNSServersPrefersTheReachableFamily(t *testing.T) {
	fnet := newFakeDNSNet()
	asked := map[uint16]int{}
	var mu sync.Mutex
	fnet.handlers["r1"] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
		mu.Lock()
		asked[q.Question[0].Qtype]++
		mu.Unlock()
		m := new(dns.Msg)
		m.SetReply(q)
		n := strings.TrimSuffix(strings.TrimPrefix(q.Question[0].Name, "ns"), ".nic.example.")
		if q.Question[0].Qtype == dns.TypeA {
			m.Answer = []dns.RR{rrA(q.Question[0].Name, "192.5.6."+n)}
		} else if n == "1" {
			m.Answer = []dns.RR{rrAAAA(q.Question[0].Name, "2606:4700::"+n)}
		}
		return m, nil
	}
	names := []string{"ns1.nic.example", "ns2.nic.example", "ns3.nic.example", "ns4.nic.example"}

	got := resolveNSServers(context.Background(), fnet, []string{"r1"}, names, false)
	if want := []string{"192.5.6.1:53", "192.5.6.2:53", "192.5.6.3:53"}; !reflect.DeepEqual(got, want) {
		t.Errorf("servers = %v, want %v", got, want)
	}
	if asked[dns.TypeAAAA] != 0 {
		t.Errorf("%d queries for a family that is not needed", asked[dns.TypeAAAA])
	}
	got = resolveNSServers(context.Background(), fnet, []string{"r1"}, names, true)
	if want := []string{"[2606:4700::1]:53", "192.5.6.1:53", "192.5.6.2:53"}; !reflect.DeepEqual(got, want) {
		t.Errorf("servers without IPv4 = %v, want %v", got, want)
	}
}

// A nameserver record left empty or on loopback is served with the server's own
// address, so that is what the parent's glue is compared with.
func TestResolveRecordAddress(t *testing.T) {
	ips := ipConfig([]IPEntry{pub("203.0.113.1", ""), pub("203.0.113.2", "ns2.example.com")}, []IPEntry{pub("2001:db8::1", "")}, "203.0.113.1")
	for _, tc := range []struct{ value, rtype, name, want string }{
		{"", "A", "ns1.example.com", "203.0.113.1"},
		{"127.0.0.1", "A", "ns1.example.com", "203.0.113.1"},
		{"127.0.0.1", "A", "ns2.example.com", "203.0.113.2"},
		{"", "AAAA", "ns1.example.com", "2001:db8::1"},
		{"::1", "AAAA", "ns1.example.com", "2001:db8::1"},
		{"198.51.100.7", "A", "ns1.example.com", "198.51.100.7"},
	} {
		if got := resolveRecordAddress(tc.value, tc.rtype, tc.name, ips); got != tc.want {
			t.Errorf("%s %q on %s = %q, want %q", tc.rtype, tc.value, tc.name, got, tc.want)
		}
	}
	if got := resolveRecordAddress("127.0.0.1", "A", "ns1.example.com", ipConfig(nil, nil, "127.0.0.1")); got != "" {
		t.Errorf("without a known address = %q, want none", got)
	}
}

// Behind NAT one failed lookup hides the external IPv4 while the delegation
// still points at it.
func TestNSCheckWithoutAKnownIPv4(t *testing.T) {
	const parentIP = "192.5.6.53"
	for _, tc := range []struct {
		name, glue, status string
	}{
		{"delegated", "203.0.113.1", nsStatusUnknown},
		{"missing", "", nsStatusMissing},
		{"foreign IPv6 glue", "2001:db8::99", nsStatusWrongIP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fnet := newFakeDNSNet()
			setupResolvers(fnet, "com", "a.gtld.example", parentIP, "example.com", dns.RcodeSuccess)
			fnet.handlers[parentIP+":53"] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
				m := new(dns.Msg)
				m.SetReply(q)
				m.Authoritative = tc.glue == ""
				for _, host := range []string{"ns1.example.com", "ns2.example.com"} {
					switch {
					case tc.glue == "":
					case strings.Contains(tc.glue, ":"):
						m.Ns = append(m.Ns, rrNS("example.com", host))
						m.Extra = append(m.Extra, rrAAAA(host, tc.glue))
					default:
						m.Ns = append(m.Ns, rrNS("example.com", host))
						m.Extra = append(m.Extra, rrA(host, tc.glue))
					}
				}
				return m, nil
			}
			d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", "")}, nil, fnet)
			d.Record(map[string]any{"name": "example.com", "type": "A", "value": "203.0.113.1"})
			setIPs(d, []IPEntry{{Address: "10.0.0.2"}}, []IPEntry{pub("2001:db8::1", "")})

			st := hostStatuses(t, d.CheckNameservers("example.com").Data.(map[string]any))
			if got := st["ns1.example.com"]["status"]; got != tc.status {
				t.Errorf("status = %v, want %s", got, tc.status)
			}
			if got := storedNS(t, d, "example.com").Hosts[0].Auto; got != "203.0.113.1" {
				t.Errorf("automatic address moved to %s", got)
			}
		})
	}
}

// A zone changed while its check is on the network: the result describes the
// setting from before, so it changes nothing, is not cached, and nobody joins it.
func TestNSCheckOvertakenByAChange(t *testing.T) {
	const parentIP = "192.5.6.53"
	fnet := newFakeDNSNet()
	setupResolvers(fnet, "com", "a.gtld.example", parentIP, "example.com", dns.RcodeSuccess)
	entered, release := make(chan struct{}, 4), make(chan struct{})
	var calls atomic.Int32
	fnet.handlers[parentIP+":53"] = func(_ context.Context, q *dns.Msg) (*dns.Msg, error) {
		first := calls.Add(1) == 1
		entered <- struct{}{}
		if first {
			<-release
		}
		m := new(dns.Msg)
		m.SetReply(q)
		m.Ns = []dns.RR{rrNS("example.com", "ns1.example.com"), rrNS("example.com", "ns2.example.com")}
		m.Extra = []dns.RR{rrA("ns1.example.com", "203.0.113.1"), rrA("ns2.example.com", "203.0.113.1")}
		return m, nil
	}
	d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", "")}, nil, fnet)
	d.Record(map[string]any{"name": "example.com", "type": "A", "value": "203.0.113.1"})
	set := func(a, b string) {
		t.Helper()
		if res := d.SetNameservers("example.com", []any{
			map[string]any{"label": a, "ip": ""}, map[string]any{"label": b, "ip": ""},
		}); !res.Status {
			t.Fatalf("SetNameservers: %v", res)
		}
	}
	set("old1", "old2")
	set("ns1", "ns2") // retires old1 and old2, which the parent no longer lists

	done := make(chan struct{})
	go func() { defer close(done); d.CheckNameservers("example.com") }()
	<-entered
	set("dns1", "dns2")
	close(release)
	<-done

	if got := len(storedNS(t, d, "example.com").Retired); got != 4 {
		t.Errorf("retired names = %d, want 4: the overtaken check removed some", got)
	}
	st := hostStatuses(t, d.CheckNameservers("example.com").Data.(map[string]any))
	if st["dns1.example.com"]["status"] != nsStatusMissing {
		t.Errorf("hosts = %v, want the new names, checked again", st)
	}
}

// A check that never had its turn proved nothing, so it is neither cached nor
// counted as the zone's background check.
func TestNSCheckWithoutATurn(t *testing.T) {
	d := newCheckDNS(t, []IPEntry{pub("203.0.113.1", "")}, nil, newFakeDNSNet())
	d.Record(map[string]any{"name": "example.com", "type": "A", "value": "203.0.113.1"})
	d.nsTimeout = 20 * time.Millisecond
	d.nsCheckSem <- struct{}{}

	st := hostStatuses(t, d.CheckNameservers("example.com").Data.(map[string]any))
	if got := st["ns1.example.com"]["status"]; got != nsStatusUnknown {
		t.Fatalf("status = %v, want unknown", got)
	}
	d.nsMu.Lock()
	defer d.nsMu.Unlock()
	if len(d.nsCache) != 0 || len(d.bgLastCheck) != 0 || len(d.nsInflight) != 0 {
		t.Errorf("cache = %v, background = %v, running = %v, want none", d.nsCache, d.bgLastCheck, d.nsInflight)
	}
}

func TestParseParentReplyRefusesATruncatedOne(t *testing.T) {
	m := new(dns.Msg)
	m.Authoritative = true
	if _, ok := parseParentReply("example.com", m); !ok {
		t.Fatal("a complete reply was refused")
	}
	m.Truncated = true
	if _, ok := parseParentReply("example.com", m); ok {
		t.Fatal("a truncated reply was taken for the whole delegation")
	}
}

func TestIsPublicOwnComparesAddressesNotText(t *testing.T) {
	ips := ipConfig(nil, []IPEntry{pub("2001:0DB8:0::1", "")}, "")
	if !isPublicOwn("2001:db8::1", ips) || !isPublicOwn("2001:db8:0:0::1", ips) {
		t.Error("another spelling of the server's address was not recognised")
	}
	if isPublicOwn("2001:db8::2", ips) {
		t.Error("a foreign address was taken for the server's")
	}
}
