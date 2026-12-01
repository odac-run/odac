package proxy

import (
	"math/rand/v2"
	"strings"
	"testing"

	"odac/internal/proxy/config"
)

// referenceLookup is the parent walk lookupDomain replaced: every parent, joined anew.
// Valid hosts must resolve exactly as it does.
func referenceLookup(domains map[string]config.Website, host string) string {
	if _, ok := domains[host]; ok {
		return host
	}
	parts := strings.Split(host, ".")
	for i := 1; i < len(parts); i++ {
		parent := strings.Join(parts[i:], ".")
		if i == 1 {
			if _, ok := domains["*."+parent]; ok {
				return "*." + parent
			}
		}
		if _, ok := domains[parent]; ok {
			return parent
		}
	}
	return ""
}

func resolveFixture() map[string]config.Website {
	keys := []string{"x.com", "*.x.com", "*.solo.com", "a.b.c.deep.org", "*.w.deep.org", "co.uk", "shop.co.uk", "localhost"}
	m := make(map[string]config.Website, len(keys))
	for _, k := range keys {
		m[k] = config.Website{Domain: k}
	}
	return m
}

func TestLookupDomainMatchesTheParentWalk(t *testing.T) {
	domains := resolveFixture()
	p := NewProxy()
	p.UpdateConfig(domains, nil, nil, nil)

	hosts := []string{
		"", ".", "..", "x.com", "x.com.", ".x.com", "a.x.com", "a.b.x.com", "a..x.com", "x", "com",
		"foo.solo.com", "a.b.solo.com", "solo.com", "a.b.c.deep.org", "z.a.b.c.deep.org",
		"q.w.deep.org", "q.q.w.deep.org", "w.deep.org", "deep.org", "shop.co.uk", "a.shop.co.uk",
		"b.co.uk", "localhost", "a.localhost", "a.b.c.d.e.f.g.x.com",
	}
	rng := rand.New(rand.NewPCG(1, 2))
	labels := []string{"a", "x", "com", "solo", "deep", "org", "w", "b", "c", "co", "uk", "shop", ""}
	for range 5000 {
		n := 1 + rng.IntN(9)
		parts := make([]string, n)
		for j := range parts {
			parts[j] = labels[rng.IntN(len(labels))]
		}
		hosts = append(hosts, strings.Join(parts, "."))
	}
	for _, host := range hosts {
		want := referenceLookup(domains, host)
		p.mu.RLock()
		got, site, ok := p.lookupDomain(host)
		p.mu.RUnlock()
		if got != want || ok != (want != "") || (ok && site.Domain != want) {
			t.Fatalf("lookupDomain(%q) = %q, %v, want %q", host, got, ok, want)
		}
	}
}

func TestLookupDomainRefusesHostsLongerThanDNS(t *testing.T) {
	p := NewProxy()
	p.UpdateConfig(resolveFixture(), nil, nil, nil)
	at := strings.Repeat("a", maxHostBytes-len(".x.com")) + ".x.com"
	if key, _, ok := p.lookupDomain(at); !ok || key != "*.x.com" {
		t.Fatalf("a %d byte host = %q, %v, want *.x.com", len(at), key, ok)
	}
	over := "a" + at
	if key, _, ok := p.lookupDomain(over); ok {
		t.Fatalf("a %d byte host resolved to %q", len(over), key)
	}
	if p.Site(over) != "" {
		t.Fatal("analytics resolved an overlong host")
	}
}

func TestLookupDomainWithoutRecords(t *testing.T) {
	p := NewProxy()
	if key, _, ok := p.lookupDomain("a.b.c"); ok {
		t.Fatalf("empty table resolved %q", key)
	}
}

// longUnknownHost is the worst Host a client can send within MaxHeaderBytes (32 KB):
// single-letter labels, nothing configured.
func longUnknownHost() string {
	return strings.Repeat("a.", 16<<10-1) + "a"
}

func TestLookupDomainIsLinearOnLongHosts(t *testing.T) {
	p := NewProxy()
	p.UpdateConfig(resolveFixture(), nil, nil, nil)
	host := strings.Repeat("a.", maxHostBytes/2-3) + "x.com"
	allocs := testing.AllocsPerRun(100, func() {
		p.mu.RLock()
		p.lookupDomain(host)
		p.mu.RUnlock()
	})
	if allocs > 0 {
		t.Fatalf("lookupDomain allocated %.0f times on a long host", allocs)
	}
}

// BenchmarkLookupDomainLongUnknownHost measures a scanner's overlong Host. The parent walk
// it replaced split and re-joined the host once per label: about 16k joins of up to
// 32 KB each for this host.
func BenchmarkLookupDomainLongUnknownHost(b *testing.B) {
	p := NewProxy()
	p.UpdateConfig(resolveFixture(), nil, nil, nil)
	host := longUnknownHost()
	b.ReportAllocs()
	for b.Loop() {
		p.mu.RLock()
		p.lookupDomain(host)
		p.mu.RUnlock()
	}
}

// BenchmarkLookupDomainMaxLengthHost measures the longest host that is still looked up.
func BenchmarkLookupDomainMaxLengthHost(b *testing.B) {
	p := NewProxy()
	p.UpdateConfig(resolveFixture(), nil, nil, nil)
	host := strings.Repeat("a.", maxHostBytes/2-3) + "nope"
	b.ReportAllocs()
	for b.Loop() {
		p.mu.RLock()
		p.lookupDomain(host)
		p.mu.RUnlock()
	}
}

// BenchmarkReferenceLookupMaxLengthHost is the replaced walk on the same host, for the
// comparison in the commit message.
func BenchmarkReferenceLookupMaxLengthHost(b *testing.B) {
	domains := resolveFixture()
	host := strings.Repeat("a.", maxHostBytes/2-3) + "nope"
	b.ReportAllocs()
	for b.Loop() {
		referenceLookup(domains, host)
	}
}

// BenchmarkLookupDomainSubdomain is the common case: a known parent one label up.
func BenchmarkLookupDomainSubdomain(b *testing.B) {
	p := NewProxy()
	p.UpdateConfig(resolveFixture(), nil, nil, nil)
	b.ReportAllocs()
	for b.Loop() {
		p.mu.RLock()
		p.lookupDomain("api.shop.co.uk")
		p.mu.RUnlock()
	}
}
