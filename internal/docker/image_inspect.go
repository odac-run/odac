package docker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"

	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
)

// maxImageInspect bounds one image inspect reply. The SDK reads the whole
// reply into memory, and its labels, env, ports and volumes are written by
// whoever built the image. A real image's reply is a few KiB.
const maxImageInspect = 1 << 20

// errImageInspectTooLarge reports a reply past maxImageInspect.
var errImageInspectTooLarge = errors.New("image metadata is too large")

// engineAPI is the SDK client with image inspects sent through a second
// client whose replies are bounded. A second one, because the SDK exposes no
// hook on a reply and wrapping the main client's transport would take its
// dialer away from the hijacked (attach, exec) connections.
type engineAPI struct {
	*client.Client
	inspector *client.Client
}

func newEngineAPI() (*engineAPI, error) {
	main, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, err
	}
	hc := main.HTTPClient()
	hc.Transport = boundedTransport{next: hc.Transport, limit: maxImageInspect}
	opts := []client.Opt{client.FromEnv, client.WithAPIVersionNegotiation(), client.WithHTTPClient(hc)}
	// The SDK reads the scheme off a transport it cannot see through ours.
	if os.Getenv(client.EnvOverrideCertPath) != "" {
		opts = append(opts, client.WithScheme("https"))
	}
	inspector, err := client.NewClientWithOpts(opts...)
	if err != nil {
		return nil, err
	}
	return &engineAPI{Client: main, inspector: inspector}, nil
}

func (e *engineAPI) ImageInspectWithRaw(ctx context.Context, ref string) (image.InspectResponse, []byte, error) {
	data, err := e.inspector.ImageInspect(ctx, ref)
	return data, nil, err
}

// boundedTransport fails the read of a reply body past limit bytes.
type boundedTransport struct {
	next  http.RoundTripper
	limit int64
}

func (t boundedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &boundedBody{ReadCloser: resp.Body, left: t.limit}
	return resp, nil
}

type boundedBody struct {
	io.ReadCloser
	left int64
}

func (b *boundedBody) Read(p []byte) (int, error) {
	if b.left < 0 {
		return 0, errImageInspectTooLarge
	}
	// One byte past the limit tells a body that ends there from a longer one.
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	if b.left < 0 {
		return n - 1, errImageInspectTooLarge
	}
	return n, err
}
