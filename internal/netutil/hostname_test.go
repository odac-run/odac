package netutil

import (
	"strings"
	"testing"
)

func TestIsHostname(t *testing.T) {
	for name, want := range map[string]bool{
		"example.com":                     true,
		"a.b-c.example.co":                true,
		"xn--bcher-kva.example":           true,
		"3.example.com":                   true,
		"":                                false,
		"localhost":                       false,
		"203.0.113.5":                     false,
		"999.1.1.1":                       false,
		"::1":                             false,
		"example.com.":                    false,
		".example.com":                    false,
		"a..example.com":                  false,
		"-a.example.com":                  false,
		"a-.example.com":                  false,
		"a_b.example.com":                 false,
		"<b>.example.com":                 false,
		"b\u00fccher.example":             false,
		strings.Repeat("a", 64) + ".com":  false,
		strings.Repeat("a.", 126) + "com": false,
		strings.Repeat("a.", 125) + "com": true,
	} {
		if got := IsHostname(name); got != want {
			t.Errorf("IsHostname(%q) = %v, want %v", name, got, want)
		}
	}
}
