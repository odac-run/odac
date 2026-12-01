package analytics

import (
	"sync"
	"testing"
	"time"
)

func countingIDs(v *Visits) {
	var n uint64
	v.newID = func() uint64 { n++; return n }
}

func TestVisitIdleAndMidnight(t *testing.T) {
	v := NewVisits(0)
	countingIDs(v)
	start := time.Date(2026, 12, 1, 22, 0, 0, 0, time.UTC)

	a := v.Visit(1, start)
	if v.Visit(1, start.Add(29*time.Minute)) != a {
		t.Fatal("visit split inside the idle window")
	}
	// Idle counts from the latest pageview, not the first.
	if v.Visit(1, start.Add(58*time.Minute)) != a {
		t.Fatal("visit split although pageviews kept coming")
	}
	b := v.Visit(1, start.Add(89*time.Minute))
	if b == a {
		t.Fatal("visit continued after 31 idle minutes")
	}
	// An out-of-order pageview does not move the visit back.
	if v.Visit(1, start.Add(80*time.Minute)) != b {
		t.Fatal("late pageview started a visit")
	}
	if v.Visit(2, start.Add(89*time.Minute)) == b {
		t.Fatal("two visitors share a visit")
	}
	// Midnight ends every visit, however recent.
	last := time.Date(2026, 12, 1, 23, 59, 30, 0, time.UTC)
	c := v.Visit(1, last)
	if c == b {
		t.Fatal("visit continued past 30 minutes")
	}
	if v.Visit(1, last.Add(2*time.Minute)) == c {
		t.Fatal("visit continued across UTC midnight")
	}
	if v.Len() != 1 {
		t.Fatalf("%d visitors kept after midnight", v.Len())
	}
}

func TestVisitCap(t *testing.T) {
	v := NewVisits(10)
	countingIDs(v)
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	first := v.Visit(0, at)
	for i := uint64(1); i < 1000; i++ {
		v.Visit(i, at)
		if v.Len() > 10 {
			t.Fatalf("%d visitors held, cap 10", v.Len())
		}
	}
	// Evicting only splits a visit.
	if v.Visit(0, at.Add(time.Minute)) == first {
		t.Fatal("evicted visitor kept its visit")
	}
	// A visitor seen recently survives the next generation change.
	hot := v.Visit(5000, at)
	for i := uint64(6000); i < 6012; i++ {
		v.Visit(i, at)
		if v.Visit(5000, at) != hot {
			t.Fatal("a visitor active every pageview was evicted")
		}
	}
}

func TestVisitRandomIDs(t *testing.T) {
	v := NewVisits(0)
	at := time.Now()
	seen := map[uint64]bool{}
	for i := range uint64(1000) {
		id := v.Visit(i, at)
		if id == 0 || seen[id] {
			t.Fatalf("visit id %d zero or repeated", id)
		}
		seen[id] = true
	}
}

func TestVisitConcurrent(t *testing.T) {
	v := NewVisits(100)
	at := time.Date(2026, 12, 1, 23, 59, 0, 0, time.UTC)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 500 {
				v.Visit(uint64(g*1000+i%150), at.Add(time.Duration(i)*time.Second))
			}
		}()
	}
	wg.Wait()
	if v.Len() > 100 {
		t.Fatalf("%d visitors held, cap 100", v.Len())
	}
}
