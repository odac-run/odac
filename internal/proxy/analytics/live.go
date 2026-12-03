package analytics

import (
	"net/netip"
	"slices"
	"strings"
)

const (
	// LiveMax is how many request samples one site keeps per drain (§9.6, D24): the
	// newest, in a ring, so older ones are overwritten and never counted as dropped.
	LiveMax = 50

	// LiveMaxTotal bounds the samples of every site together per drain (§9.6, D24).
	LiveMaxTotal = 2000
)

// Live is one sampled request for the live map (§9.6, amendment D24). It carries no
// visitor hash, visit id, User-Agent or referrer; a bot's sample has its country only.
type Live struct {
	T       int64  `json:"t"`
	Site    string `json:"site"`
	Path    string `json:"path"`
	Status  int    `json:"status"`
	Kind    string `json:"kind"`
	Bot     bool   `json:"bot"`
	Country string `json:"country"`
	Region  string `json:"region"`
	City    string `json:"city"`
}

// liveCandidate reports whether a request with this final status (already in 100..599)
// and kind is sampled: everything except a page asset that was answered without error.
func liveCandidate(status int, kind string) bool {
	if status >= 400 {
		return true
	}
	switch kind {
	case "js", "css", "img", "font", "media":
		return false
	}
	return true
}

// liveSlot is one held sample. The path is copied into a fixed array so overwriting a
// slot never allocates; kind is always one of kindOf's constants. The address waits
// here for the drain's GeoIP lookup and is wiped once the drain read it.
type liveSlot struct {
	t       int64
	addr    netip.Addr
	kind    string
	status  int16
	bot     bool
	pathLen uint16
	path    [MaxPathBytes]byte
}

// liveRing is one site's samples: indexes into liveSet.slots, oldest at head once the
// ring stopped growing.
type liveRing struct {
	site string
	idx  [LiveMax]uint16
	n    int
	head int
}

// liveSet holds the samples of one drain. Slots come from one pool shared by all sites
// and capped at LiveMaxTotal, so the overall cap costs nothing per request: a site whose
// ring is not full takes a free slot while the pool has one, and otherwise overwrites its
// own oldest sample (a new site finding the pool empty gets nothing until the next
// drain). The pool and the rings of sites seen in the previous drain survive a drain, so
// a steady stream samples without allocating; a ring left empty for a whole drain is
// deleted, which bounds the rings to the sites of two drains (2 * LiveMaxTotal).
type liveSet struct {
	rings map[string]*liveRing
	slots []liveSlot
	used  int
}

// add samples one request. site, kind and p need not be owned: only bytes are copied.
func (l *liveSet) add(site string, t int64, p string, status int, kind string, bot bool, addr netip.Addr) {
	r := l.rings[site]
	if r == nil {
		if l.used >= LiveMaxTotal {
			return
		}
		if l.rings == nil {
			l.rings = map[string]*liveRing{}
		}
		r = &liveRing{site: strings.Clone(site)}
		l.rings[r.site] = r
	}
	var i int
	if r.n < LiveMax && l.used < LiveMaxTotal {
		// Growth stops for good within a drain (the pool never frees a slot before it),
		// so head is still 0 here and the ring is in order.
		if l.used == len(l.slots) {
			l.slots = append(l.slots, liveSlot{})
		}
		i = l.used
		l.used++
		r.idx[r.n] = uint16(i)
		r.n++
	} else {
		if r.n == 0 {
			return
		}
		i = int(r.idx[r.head])
		r.head = (r.head + 1) % r.n
	}
	s := &l.slots[i]
	s.t = t
	s.addr = addr
	s.kind = kind
	s.status = int16(status)
	s.bot = bot
	s.pathLen = uint16(copy(s.path[:], p))
}

// liveSample is a drained sample before its GeoIP lookup.
type liveSample struct {
	Live
	addr netip.Addr
}

// take returns every held sample, by site and then oldest first, and empties the set
// for the next drain. Every address it held is wiped from the pool.
func (l *liveSet) take() []liveSample {
	if l.used == 0 {
		clear(l.rings) // only idle rings can be left
		return nil
	}
	out := make([]liveSample, 0, l.used)
	sites := make([]*liveRing, 0, len(l.rings))
	for site, r := range l.rings {
		if r.n == 0 {
			delete(l.rings, site)
			continue
		}
		sites = append(sites, r)
	}
	slices.SortFunc(sites, func(a, b *liveRing) int { return strings.Compare(a.site, b.site) })
	for _, r := range sites {
		for k := range r.n {
			s := &l.slots[r.idx[(r.head+k)%r.n]]
			out = append(out, liveSample{
				Live: Live{
					T: s.t, Site: r.site, Path: string(s.path[:s.pathLen]),
					Status: int(s.status), Kind: s.kind, Bot: s.bot,
				},
				addr: s.addr,
			})
		}
		r.n, r.head = 0, 0
	}
	for i := range l.slots[:l.used] {
		l.slots[i].addr = netip.Addr{}
	}
	l.used = 0
	return out
}

// locateLive fills the location of drained samples, outside the collector's lock, and
// returns them without their addresses. A human sample gets country, region and city as
// a pageview does; a bot's gets its country only (D23). The reader runs on a downloaded
// file, so a panic costs that sample's location, never the proxy.
func locateLive(geo GeoLocator, samples []liveSample) []Live {
	out := make([]Live, len(samples))
	for i := range samples {
		s := &samples[i]
		out[i] = s.Live
		g := safeLocate(geo, s.addr)
		s.addr = netip.Addr{}
		out[i].Country = g.Country
		if !s.Bot {
			out[i].Region, out[i].City = g.Region, g.City
		}
	}
	return out
}

func safeLocate(geo GeoLocator, addr netip.Addr) (g Geo) {
	defer func() {
		if recover() != nil {
			g = Geo{}
		}
	}()
	return geo.Locate(addr)
}
