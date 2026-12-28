package netutil

import (
	"net/netip"
	"testing"
)

func TestIsPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8":              true,
		"104.16.0.1":           true,
		"2606:4700::1":         true,
		"::ffff:8.8.8.8":       true,
		"::ffff:10.0.0.1":      false,
		"10.0.0.1":             false,
		"172.17.0.1":           false,
		"192.168.1.1":          false,
		"127.0.0.1":            false,
		"169.254.169.254":      false,
		"100.64.0.1":           false,
		"0.0.0.0":              false,
		"255.255.255.255":      false,
		"224.0.0.1":            false,
		"::1":                  false,
		"::":                   false,
		"fe80::1":              false,
		"fd00::1":              false,
		"64:ff9b::a00:1":       false,
		"2002:a00:1::1":        false,
		"2606:4700::1%eth0":    false,
		"2001:4860:4860::8888": true,
		"::127.0.0.1":          false,
		"::ffff:0:127.0.0.1":   false,
		"2001:0:a00:1::1":      false,
		"2001:2::1":            false,
		"2001:10::1":           false,
		"2001:20::1":           false,
		"3fff::1":              false,
		"5f00::1":              false,
		"fec0::1":              false,
		"192.88.99.1":          false,
	} {
		if got := IsPublicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("IsPublicAddr(%s) = %v, want %v", addr, got, want)
		}
	}
	if IsPublicAddr(netip.Addr{}) {
		t.Error("the zero address is public")
	}
}
