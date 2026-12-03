package analytics

import (
	"math/rand/v2"
	"sync"
	"time"
)

const (
	// VisitIdle ends a visit after this long without a pageview (§9.3).
	VisitIdle = 30 * time.Minute

	// DefaultVisitCap bounds the visit map (§9.3). An entry is about 50 bytes with map
	// overhead, so the cap holds memory near 10 MB on the busiest server.
	DefaultVisitCap = 200_000
)

type visitEntry struct {
	id   uint64
	last int64 // unix nanoseconds of the visitor's latest pageview
}

// Visits assigns pageviews to visits (§9.3): a visitor's visit continues while pageviews
// come less than VisitIdle apart and ends at the UTC day change. The map is two
// generations of cap/2 entries: a visitor seen in the older one moves to the newer, and
// when the newer fills the older is dropped whole. That evicts the least recently seen
// half in O(1); an evicted visitor that comes back only starts a new visit.
//
// It implements VisitTracker. Safe for concurrent use.
type Visits struct {
	half  int
	newID func() uint64

	mu   sync.Mutex
	day  int64
	cur  map[uint64]visitEntry
	prev map[uint64]visitEntry
}

// NewVisits creates a tracker holding at most cap visitors (DefaultVisitCap when not
// positive).
func NewVisits(cap int) *Visits {
	if cap <= 0 {
		cap = DefaultVisitCap
	}
	return &Visits{
		half:  max(cap/2, 1),
		newID: randomID,
		day:   -1,
		cur:   map[uint64]visitEntry{},
	}
}

// randomID never returns 0, which reads as "no visit".
func randomID() uint64 {
	for {
		if v := rand.Uint64(); v != 0 {
			return v
		}
	}
}

// Visit implements VisitTracker.
func (v *Visits) Visit(visitor uint64, at time.Time) uint64 {
	now := at.UnixNano()
	v.mu.Lock()
	defer v.mu.Unlock()
	if day := unixDay(at); day > v.day {
		// Visitor ids embed the day's salt, so nothing from yesterday can match again.
		v.day = day
		v.cur, v.prev = make(map[uint64]visitEntry, min(len(v.cur), v.half)), nil
	}
	e, inCur := v.cur[visitor]
	ok := inCur
	if !ok {
		if e, ok = v.prev[visitor]; ok {
			delete(v.prev, visitor)
		}
	}
	if !ok || now-e.last > int64(VisitIdle) {
		e = visitEntry{id: v.newID(), last: now}
	} else if now > e.last {
		e.last = now
	}
	if !inCur && len(v.cur) >= v.half {
		v.prev, v.cur = v.cur, make(map[uint64]visitEntry, v.half/4)
	}
	v.cur[visitor] = e
	return e.id
}

// Len reports how many visitors are tracked.
func (v *Visits) Len() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.cur) + len(v.prev)
}
