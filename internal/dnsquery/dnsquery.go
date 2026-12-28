// Package dnsquery asks DNS servers on the public internet: the resolvers that
// show what the outside sees of a zone, and the nameservers of a parent zone.
// The host's own resolver is never used, because it may see an internal view.
package dnsquery

import (
	"context"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
)

const (
	defaultTimeout = 3 * time.Second // one query
	quorum         = 2               // resolvers that must agree before DNS says no
	udpSize        = 1232
)

// DefaultResolvers are independent public resolvers.
var DefaultResolvers = []string{"1.1.1.1:53", "8.8.8.8:53", "9.9.9.9:53"}

// Resolvers returns the resolvers to ask: ODAC_SSL_RESOLVERS, a comma separated
// list of addresses with an optional port, or DefaultResolvers.
func Resolvers() []string {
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
		return append(out, DefaultResolvers...)
	}
	return out
}

// Exchanger sends one query to one server.
type Exchanger interface {
	Exchange(ctx context.Context, server string, m *dns.Msg) (*dns.Msg, error)
}

// Net is the real Exchanger: UDP, then TCP for a truncated answer (and, when
// FallbackTCP is set, when UDP yields no answer at all).
type Net struct {
	TCP         bool          // skip UDP
	FallbackTCP bool          // try TCP if UDP fails
	Timeout     time.Duration // per attempt; 0 means the default
}

// Exchange implements Exchanger.
func (n Net) Exchange(ctx context.Context, server string, m *dns.Msg) (*dns.Msg, error) {
	timeout := n.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}
	tcp := &dns.Client{Net: "tcp", Timeout: timeout}
	if n.TCP {
		in, _, err := tcp.ExchangeContext(ctx, m, server)
		return in, err
	}
	attempts := 2 // one lost datagram must not read as a silent server
	if n.FallbackTCP {
		attempts = 1
	}
	var lastErr error
	triedTCP := false
	for range attempts {
		in, _, err := (&dns.Client{Timeout: timeout}).ExchangeContext(ctx, m, server)
		if err == nil && in.Truncated {
			triedTCP = true
			in, _, err = tcp.ExchangeContext(ctx, m, server)
		}
		if err == nil {
			return in, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	if n.FallbackTCP && !triedTCP && ctx.Err() == nil {
		in, _, err := tcp.ExchangeContext(ctx, m, server)
		if err == nil {
			return in, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// Question builds a query for name. recurse is for resolvers; an authoritative
// server is asked without it.
func Question(name string, qtype uint16, recurse bool) *dns.Msg {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(name), qtype)
	m.RecursionDesired = recurse
	m.SetEdns0(udpSize, false)
	return m
}

// Answer is one resolver's answer to one question.
type Answer struct {
	Answered bool // a definite answer, SERVFAIL included
	Servfail bool
	RRs      []dns.RR
}

func ask(ctx context.Context, ex Exchanger, server, name string, qtype uint16) Answer {
	in, err := ex.Exchange(ctx, server, Question(name, qtype, true))
	if err != nil || in == nil {
		return Answer{}
	}
	switch in.Rcode {
	case dns.RcodeSuccess, dns.RcodeNameError:
		return Answer{Answered: true, RRs: in.Answer}
	case dns.RcodeServerFailure:
		return Answer{Answered: true, Servfail: true}
	}
	return Answer{}
}

// Ask puts one question to every resolver at once and waits for all of them.
// SERVFAIL counts as an answer: the resolver is alive and could not get one from
// the zone's own nameservers, which is what a delegation to a closed port looks
// like.
func Ask(ctx context.Context, ex Exchanger, resolvers []string, name string, qtype uint16) []Answer {
	out := make([]Answer, len(resolvers))
	var wg sync.WaitGroup
	for i, server := range resolvers {
		wg.Go(func() { out[i] = ask(ctx, ex, server, name, qtype) })
	}
	wg.Wait()
	return out
}

// First asks every resolver at once and returns the records of the first one
// that has an answer, an empty one included. ok is false when none has.
func First(ctx context.Context, ex Exchanger, resolvers []string, name string, qtype uint16) (rrs []dns.RR, ok bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	answers := make(chan Answer, len(resolvers))
	for _, server := range resolvers {
		go func() { answers <- ask(ctx, ex, server, name, qtype) }()
	}
	for range resolvers {
		if a := <-answers; a.Answered && !a.Servfail {
			return a.RRs, true
		}
	}
	return nil, false
}

// Quorum is how many of the resolvers must agree on a negative answer. An
// operator who configured a single one has chosen to trust it.
func Quorum(resolvers []string) int {
	return min(quorum, len(resolvers))
}
