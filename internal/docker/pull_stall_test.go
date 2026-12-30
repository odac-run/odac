package docker

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/docker/docker/api/types/image"
)

// drippingAPI answers a pull with lines every step, then silence.
type drippingAPI struct {
	*fakeAPI
	lines int
	step  time.Duration
	end   bool
}

func (d *drippingAPI) ImagePull(ctx context.Context, _ string, _ image.PullOptions) (io.ReadCloser, error) {
	r, w := io.Pipe()
	go func() {
		for range d.lines {
			time.Sleep(d.step)
			io.WriteString(w, `{"status":"Downloading"}`+"\n")
		}
		if d.end {
			w.Close()
			return
		}
		<-ctx.Done()
		w.CloseWithError(ctx.Err())
	}()
	return r, nil
}

func TestPullEndsOnlyWhenItStalls(t *testing.T) {
	old := pullStallTimeout
	pullStallTimeout = 200 * time.Millisecond
	defer func() { pullStallTimeout = old }()

	c := newTestClient(t, newFakeAPI())
	// Longer than the stall limit in total, never silent for that long.
	c.api = &drippingAPI{fakeAPI: newFakeAPI(), lines: 12, step: 30 * time.Millisecond, end: true}
	if err := c.PullImage(context.Background(), "postgres:18", true); err != nil {
		t.Fatalf("a slow pull failed: %v", err)
	}
	c.api = &drippingAPI{fakeAPI: newFakeAPI(), lines: 1, step: time.Millisecond}
	if err := c.PullImage(context.Background(), "postgres:18", true); !errors.Is(err, errPullStalled) {
		t.Fatalf("err = %v, want the stall", err)
	}
	var refusal *ImageError
	if err := c.boundedPull("postgres:18", InstallOptions{}); !errors.As(err, &refusal) || refusal.Reason != ImageTimeout {
		t.Fatalf("err = %v, want reason timeout", err)
	}
}
