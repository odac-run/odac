package docker

import (
	"context"
	"io"
	"time"

	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"

	"odac/internal/logx"
)

// EventResync is the Action of the synthetic ContainerEvent sent after the
// event stream came back from a drop: what happened in the gap was never
// seen, so the subscriber must treat every container as possibly changed.
const EventResync = "resync"

// ContainerEvent is one container lifecycle change the engine reported. It
// exists so appmgr can learn that an app crashed, was OOM-killed or was
// restarted by the restart policy without polling: the pulse's one container
// list counts a container in a restart backoff as running, so a crash loop is
// otherwise invisible.
type ContainerEvent struct {
	// Name is the container name without the leading slash, empty for a
	// resync.
	Name string
	// Action is "die", "oom", "start" or EventResync.
	Action string
}

// watchedActions are the events that change what app.list reports about a
// container: "die" covers crashes, OOM kills and stops alike (every stop
// passes through it), "start" covers the restart policy's restarts.
var watchedActions = []events.Action{events.ActionDie, events.ActionOOM, events.ActionStart}

// Event stream reconnect backoff: doubled per failed attempt, reset once a
// stream proved healthy (delivered an event, or stayed up eventBackoffMax).
const (
	eventBackoffMin = time.Second
	eventBackoffMax = 30 * time.Second
)

// WatchContainers streams container die, oom and start events to fn until
// ctx ends, reconnecting with backoff whenever the stream drops, and sends an
// EventResync after every reconnect that followed a drop. It blocks: the
// caller runs it on a goroutine it tracks and stops through ctx. fn runs on
// that goroutine and must return at once. A client whose engine was
// unavailable at construction returns immediately, like every other call.
func (c *Client) WatchContainers(ctx context.Context, fn func(ContainerEvent)) {
	if !c.available {
		return
	}
	w := eventWatch{
		api:   c.api,
		log:   c.log,
		min:   eventBackoffMin,
		max:   eventBackoffMax,
		now:   time.Now,
		wait:  waitContext,
		after: time.After,
	}
	w.run(ctx, fn)
}

// eventWatch is WatchContainers' loop with its clock and timers as fields,
// so the reconnect behavior is testable without waiting.
type eventWatch struct {
	api      API
	log      *logx.Logger
	min, max time.Duration
	now      func() time.Time
	// wait sleeps d unless ctx ends first, reporting whether it slept.
	wait func(ctx context.Context, d time.Duration) bool
	// after is time.After: a stream still open min after it was opened is
	// taken as accepted.
	after func(d time.Duration) <-chan time.Time
}

func waitContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (w eventWatch) run(ctx context.Context, fn func(ContainerEvent)) {
	backoff := w.min
	lost := false
	for ctx.Err() == nil {
		began := w.now()
		healthy, delivered, err := w.stream(ctx, fn, lost)
		if ctx.Err() != nil {
			return
		}
		if healthy {
			lost = false
		}
		if !lost {
			w.log.Error("Container event stream lost, retrying: %s", errText(err))
			lost = true
		}
		if delivered || w.now().Sub(began) >= w.max {
			backoff = w.min
		}
		if !w.wait(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, w.max)
	}
}

// stream reads one event subscription until it ends. The SDK cannot say
// when a subscription was accepted (Events returns before a refusal's error
// arrives), so a stream is healthy once it delivered an event or stayed open
// for min. That is also when a stream opened after a loss sends its
// EventResync, so a daemon that keeps refusing never produces one.
func (w eventWatch) stream(ctx context.Context, fn func(ContainerEvent), lost bool) (healthy, delivered bool, err error) {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()

	args := filters.NewArgs(filters.Arg("type", string(events.ContainerEventType)))
	for _, a := range watchedActions {
		args.Add("event", string(a))
	}
	msgs, errs := w.api.Events(sctx, events.ListOptions{Filters: args})

	settled := w.after(w.min)
	becameHealthy := func() {
		if healthy {
			return
		}
		healthy = true
		settled = nil
		if lost {
			w.log.Log("Container event stream restored")
			fn(ContainerEvent{Action: EventResync})
		}
	}
	for {
		select {
		case <-ctx.Done():
			return healthy, delivered, ctx.Err()
		case err, ok := <-errs:
			if !ok || err == nil {
				err = io.EOF
			}
			return healthy, delivered, err
		case <-settled:
			becameHealthy()
		case m, ok := <-msgs:
			// A closed message channel ends the stream: read on, it would
			// spin on zero messages and report each as a healthy delivery.
			if !ok {
				return healthy, delivered, io.EOF
			}
			delivered = true
			becameHealthy()
			if name := m.Actor.Attributes["name"]; name != "" {
				fn(ContainerEvent{Name: name, Action: string(m.Action)})
			}
		}
	}
}

func errText(err error) string {
	if err == nil {
		return "closed"
	}
	return err.Error()
}
