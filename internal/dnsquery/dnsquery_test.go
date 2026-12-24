package dnsquery

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestResolvers(t *testing.T) {
	for env, want := range map[string]string{
		"":                                strings.Join(DefaultResolvers, " "),
		"not an address":                  strings.Join(DefaultResolvers, " "),
		"10.0.0.2, 10.0.0.3:5353,2620::9": "10.0.0.2:53 10.0.0.3:5353 [2620::9]:53",
	} {
		t.Setenv("ODAC_SSL_RESOLVERS", env)
		if got := strings.Join(Resolvers(), " "); got != want {
			t.Errorf("%q: resolvers = %s, want %s", env, got, want)
		}
	}
}

// The real exchanger against a real server, truncated answer included.
func TestNet(t *testing.T) {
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
	in, err := Net{}.Exchange(context.Background(), addr, m)
	if err != nil || len(in.Answer) != 1 {
		t.Fatalf("answer = %v, %v", in, err)
	}
}

// When UDP gets no answer, FallbackTCP retries over TCP.
func TestNetFallbackTCP(t *testing.T) {
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := tcp.Addr().String()
	// Bind UDP on the same port and never reply, simulating dropped UDP:53.
	udp, err := net.ListenPacket("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { udp.Close() })

	h := dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		m.Answer = []dns.RR{&dns.TXT{Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET}, Txt: []string{"tcp"}}}
		w.WriteMsg(m)
	})
	srv := &dns.Server{Listener: tcp, Handler: h}
	started := make(chan struct{})
	srv.NotifyStartedFunc = func() { close(started) }
	go srv.ActivateAndServe()
	<-started
	t.Cleanup(func() { srv.Shutdown() })

	m := new(dns.Msg)
	m.SetQuestion("example.com.", dns.TypeTXT)
	in, err := Net{FallbackTCP: true, Timeout: 150 * time.Millisecond}.Exchange(context.Background(), addr, m)
	if err != nil || len(in.Answer) != 1 {
		t.Fatalf("answer = %v, %v", in, err)
	}
}
