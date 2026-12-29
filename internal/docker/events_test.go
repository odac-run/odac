package docker

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/events"

	"odac/internal/logx"
)

// eventHarness runs an eventWatch over a fakeAPI with a recorded, instant
// backoff and a settle timer the test fires per stream.
type eventHarness struct {
	f *fakeAPI

	mu      sync.Mutex
	waits   []time.Duration
	got     []ContainerEvent
	settles []chan time.Time // one per opened stream, in order
}

func (h *eventHarness) watch() eventWatch {
	return eventWatch{
		api: h.f,
		log: logx.New("Container"),
		min: time.Second,
		max: 4 * time.Second,
		now: func() time.Time { return time.Unix(1000, 0) },
		wait: func(ctx context.Context, d time.Duration) bool {
			h.mu.Lock()
			h.waits = append(h.waits, d)
			h.mu.Unlock()
			return ctx.Err() == nil
		},
		after: func(time.Duration) <-chan time.Time {
			ch := make(chan time.Time, 1)
			h.mu.Lock()
			h.settles = append(h.settles, ch)
			h.mu.Unlock()
			return ch
		},
	}
}

func (h *eventHarness) fn(ev ContainerEvent) {
	h.mu.Lock()
	h.got = append(h.got, ev)
	h.mu.Unlock()
}

func (h *eventHarness) events() []ContainerEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]ContainerEvent(nil), h.got...)
}

func (h *eventHarness) waited() []time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]time.Duration(nil), h.waits...)
}

// settle fires the settle timer of the n-th opened stream (0-based).
func (h *eventHarness) settle(t *testing.T, n int) {
	t.Helper()
	waitUntil(t, "stream opened", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.settles) > n
	})
	h.mu.Lock()
	ch := h.settles[n]
	h.mu.Unlock()
	ch <- time.Time{}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func failedStream(err error) fakeEventStream {
	s := newFakeEventStream()
	s.errs <- err
	return s
}

func containerMsg(name string, action events.Action) events.Message {
	return events.Message{
		Type:   events.ContainerEventType,
		Action: action,
		Actor:  events.Actor{Attributes: map[string]string{"name": name}},
	}
}

// The subscription asks the daemon for container die/oom/start only, so
// every other event (exec, attach, health) never crosses the socket.
func TestWatchContainersFilters(t *testing.T) {
	f := newFakeAPI()
	h := &eventHarness{f: f}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.watch().run(ctx, h.fn)
	}()
	waitUntil(t, "subscription", func() bool { return f.eventCalls() == 1 })
	cancel()
	<-done

	args := f.eventFilters[0]
	if got := args.Get("type"); !reflect.DeepEqual(got, []string{"container"}) {
		t.Errorf("type filter = %v", got)
	}
	got := map[string]bool{}
	for _, e := range args.Get("event") {
		got[e] = true
	}
	if len(got) != 3 || !got["die"] || !got["oom"] || !got["start"] {
		t.Errorf("event filter = %v, want die, oom, start", args.Get("event"))
	}
}

// A dropped stream is reopened with a doubling, capped backoff; the stream
// that comes back announces a resync once it proved healthy, events flow
// through by name, and a stream that delivered resets the backoff.
func TestWatchContainersReconnects(t *testing.T) {
	f := newFakeAPI()
	healthy := newFakeEventStream()
	f.eventStreams = []fakeEventStream{
		failedStream(errors.New("connection refused")),
		failedStream(errors.New("connection refused")),
		failedStream(errors.New("connection refused")),
		failedStream(errors.New("connection refused")),
		healthy,
	}
	h := &eventHarness{f: f}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.watch().run(ctx, h.fn)
	}()

	h.settle(t, 4)
	waitUntil(t, "resync", func() bool { return len(h.events()) == 1 })
	if got := h.events()[0]; got != (ContainerEvent{Action: EventResync}) {
		t.Fatalf("first event = %+v, want a resync", got)
	}

	healthy.msgs <- containerMsg("web", events.ActionDie)
	healthy.msgs <- events.Message{Action: events.ActionDie} // nameless: dropped
	healthy.msgs <- containerMsg("web", events.ActionStart)
	healthy.errs <- errors.New("unexpected EOF")

	waitUntil(t, "reopen after the drop", func() bool { return f.eventCalls() == 6 })
	cancel()
	<-done

	want := []ContainerEvent{{Action: EventResync}, {Name: "web", Action: "die"}, {Name: "web", Action: "start"}}
	if got := h.events(); !reflect.DeepEqual(got, want) {
		t.Errorf("events = %+v, want %+v", got, want)
	}
	// Four refusals climb 1s, 2s, 4s and stay capped; the healthy stream's
	// drop starts over at 1s.
	wantWaits := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second, time.Second}
	if got := h.waited(); !reflect.DeepEqual(got, wantWaits) {
		t.Errorf("waits = %v, want %v", got, wantWaits)
	}
}

// The first stream of a process never announces a resync: nothing was
// missed, and the Hub sends app.list on connect anyway.
func TestWatchContainersFirstStreamNoResync(t *testing.T) {
	f := newFakeAPI()
	h := &eventHarness{f: f}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.watch().run(ctx, h.fn)
	}()
	h.settle(t, 0)
	cancel()
	<-done
	if got := h.events(); len(got) != 0 {
		t.Errorf("events = %+v, want none", got)
	}
	if got := h.waited(); len(got) != 0 {
		t.Errorf("a cancelled watch must not back off: %v", got)
	}
}

// A closed message channel ends the stream like an error does: it is
// reopened after a backoff instead of spinning on zero messages.
func TestWatchContainersClosedMessagesEndTheStream(t *testing.T) {
	f := newFakeAPI()
	closed := newFakeEventStream()
	close(closed.msgs)
	f.eventStreams = []fakeEventStream{closed}
	h := &eventHarness{f: f}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.watch().run(ctx, h.fn)
	}()
	waitUntil(t, "reopen after the close", func() bool { return f.eventCalls() == 2 })
	cancel()
	<-done
	if got := h.events(); len(got) != 0 {
		t.Errorf("events = %+v, want none", got)
	}
	if got := h.waited(); len(got) != 1 || got[0] != time.Second {
		t.Errorf("waits = %v, want one backoff of 1s", got)
	}
}

// An engine that was unavailable at construction is never subscribed to.
func TestWatchContainersUnavailable(t *testing.T) {
	f := newFakeAPI()
	f.pingErr = notFoundErr{"down"}
	c := newTestClient(t, f)
	c.WatchContainers(context.Background(), func(ContainerEvent) { t.Error("event from an unavailable engine") })
	if f.eventCalls() != 0 {
		t.Error("subscribed to an unavailable engine")
	}
}
