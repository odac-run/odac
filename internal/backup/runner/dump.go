package runner

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"odac/internal/docker"
)

// ErrStalled is a stream that delivered nothing for Config.DumpIdle while
// it was being read: a dump waiting on a lock, or a source that hung.
var ErrStalled = errors.New("runner: the stream delivered nothing for too long")

// dumpBurst is the most a dump reads ahead of its rate.
const dumpBurst = 256 << 10

// dumpStream is a backup's stream: a dump container started on the first
// Read, so a run that fails before it reaches its stream (a wrong
// password) never opens a transaction in the database, and read no faster
// than its rate. With an idle bound, a Read that waits longer than it for
// a byte kills the dump; only time spent inside the source's Read counts,
// so a helper that reads slowly (a slow upload) never trips it.
type dumpStream struct {
	start func() (io.ReadCloser, error)
	lim   *rate.Limiter
	ctx   context.Context
	stop  context.CancelFunc
	idle  time.Duration

	mu      sync.Mutex
	rc      io.ReadCloser
	closed  bool
	watch   *time.Timer
	stalled atomic.Bool
}

func newDumpStream(bytesPerSec int64, idle time.Duration, start func() (io.ReadCloser, error)) *dumpStream {
	ctx, stop := context.WithCancel(context.Background())
	return &dumpStream{
		start: start,
		lim:   rate.NewLimiter(rate.Limit(bytesPerSec), dumpBurst),
		ctx:   ctx,
		stop:  stop,
		idle:  idle,
	}
}

// source starts the stream on the first call. The start (a container
// start) runs outside the lock, so Close never waits on it; a stream that
// started after Close is closed at once. Only one Read runs at a time.
func (d *dumpStream) source() (io.ReadCloser, error) {
	d.mu.Lock()
	if d.closed || d.rc != nil {
		rc, closed := d.rc, d.closed
		d.mu.Unlock()
		if closed {
			return nil, io.ErrClosedPipe
		}
		return rc, nil
	}
	d.mu.Unlock()
	rc, err := d.start()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		rc.Close()
		return nil, io.ErrClosedPipe
	}
	d.rc = rc
	if d.idle > 0 {
		d.watch = time.AfterFunc(time.Hour, func() {
			d.stalled.Store(true)
			rc.Close()
		})
		d.watch.Stop()
	}
	return rc, nil
}

func (d *dumpStream) Read(p []byte) (int, error) {
	rc, err := d.source()
	if err != nil {
		return 0, err
	}
	if len(p) > dumpBurst {
		p = p[:dumpBurst]
	}
	// Armed under the lock Close takes, so a Read racing Close never
	// re-arms a watch Close has stopped.
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	if d.watch != nil {
		d.watch.Reset(d.idle)
	}
	d.mu.Unlock()
	n, err := rc.Read(p)
	if d.watch != nil {
		d.watch.Stop()
	}
	if d.stalled.Load() {
		return 0, ErrStalled
	}
	if n > 0 {
		if werr := d.lim.WaitN(d.ctx, n); werr != nil && err == nil {
			err = io.ErrClosedPipe
		}
	}
	return n, err
}

// Close kills the dump if it still runs. It is safe to call more than once
// and concurrently with Read, which it unblocks.
func (d *dumpStream) Close() error {
	d.mu.Lock()
	rc := d.rc
	already := d.closed
	d.closed = true
	if d.watch != nil {
		d.watch.Stop()
	}
	d.mu.Unlock()
	if already {
		return nil
	}
	d.stop()
	if rc != nil {
		return rc.Close()
	}
	return nil
}

// Load runs a load: spec's tool reads input on stdin, after spec.Stdin,
// inside a dump container with the dump limits. It returns the end of
// the tool's stderr, which on success can still hold errors the tool
// reported and moved past. input reaches the tool only when it ends with
// io.EOF; any other end kills the container and fails the load.
func (r *Runner) Load(ctx context.Context, spec docker.DumpSpec, input io.Reader, labels map[string]string) (string, error) {
	if r.cfg.Docker == nil {
		return "", errors.New("runner: a load needs Docker")
	}
	if r.isReleased() {
		return "", ErrReleased
	}
	spec.Limits = r.cfg.DumpLimits
	spec.Input = input
	spec.Labels = labels
	rc, err := r.cfg.Docker.StartDump(ctx, spec)
	if err != nil {
		return "", err
	}
	stop := context.AfterFunc(ctx, func() { rc.Close() })
	defer stop()
	defer rc.Close()
	_, err = io.Copy(io.Discard, rc)
	var stderr string
	if s, ok := rc.(interface{ Stderr() string }); ok {
		stderr = s.Stderr()
	}
	if ctx.Err() != nil {
		return stderr, ctx.Err()
	}
	return stderr, err
}
