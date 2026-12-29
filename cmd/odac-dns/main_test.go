package main

import (
	"context"
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/miekg/dns"

	"odac/internal/dns/api"
)

// TestUDPRepliesFromTheQueriedAddress: a server with several addresses must
// answer from the one that was asked. A resolver drops a reply from any other,
// so a nameserver on a secondary address would look dead.
func TestUDPRepliesFromTheQueriedAddress(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs a second loopback address")
	}
	probe, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.LocalAddr().(*net.UDPAddr).Port
	probe.Close()

	handler := dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		w.WriteMsg(new(dns.Msg).SetReply(req))
	})
	readiness := &api.Readiness{}
	udp, tcp := startDNSServers(handler, port, readiness)
	deadline := time.Now().Add(5 * time.Second)
	for !readiness.UDP.Load() || !readiness.TCP.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the servers did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer udp.Shutdown()
	defer tcp.Shutdown()

	for _, ip := range []string{"127.0.0.1", "127.0.0.2"} {
		// The client's socket is connected, so the kernel drops a reply from
		// another address, as a resolver would.
		m := new(dns.Msg).SetQuestion("example.com.", dns.TypeA)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, _, err := (&dns.Client{}).ExchangeContext(ctx, m, (&net.UDPAddr{IP: net.ParseIP(ip), Port: port}).String())
		cancel()
		if err != nil {
			t.Errorf("no answer from %s: %v", ip, err)
		}
	}
}
