package docker

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/build"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/system"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/pkg/stdcopy"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// notFoundErr mimics the SDK's 404 errors (client.IsErrNotFound matches
// errdefs.IsNotFound, which unwraps).
type notFoundErr struct{ msg string }

func (e notFoundErr) Error() string { return e.msg }
func (e notFoundErr) NotFound()     {}

// createCall records one ContainerCreate invocation.
type createCall struct {
	Config     *container.Config
	HostConfig *container.HostConfig
	Name       string
	ID         string
}

// fakeAPI implements the API interface with programmable behavior.
type fakeAPI struct {
	mu sync.Mutex

	// captureStdin records what is written to an attached stdin.
	captureStdin bool
	stdin        map[string][]byte
	// echoStdin makes an attached container write back to stdout each
	// chunk of stdin as it reads it, like a client answering queries,
	// until it has read that many bytes.
	echoStdin int
	// stderrFirst is what an attached container writes to stderr as soon
	// as the stream opens, before anything else.
	stderrFirst []byte

	pingErr error

	// createErr fails ContainerCreate (daemon refusals).
	createErr error

	// info answers docker-info calls; infoErr wins when set.
	info    system.Info
	infoErr error
	// infoCalls counts docker-info calls.
	infoCalls int

	// cachePrunes records each build cache prune; cachePruneErr fails them.
	cachePrunes   []build.CachePruneOptions
	cachePruneErr error
	// cachePruneHook runs once inside the next prune, before it is recorded.
	cachePruneHook func()

	// images that "exist locally".
	images map[string]image.InspectResponse
	// pull stream body per image (JSON lines); nil → not pullable.
	pullBodies map[string]string
	pulled     []string

	networks []string
	// netCreateOpts records the options each network was created with, so a
	// test can assert the `internal` flag and not just the name.
	netCreateOpts map[string]network.CreateOptions
	// preInternal marks pre-seeded `networks` entries as internal, letting a
	// test exercise the "exists but is not internal" branch.
	preInternal map[string]bool
	created     []createCall
	started     []string
	stopped     []string
	removed     []string
	// removedWithVolumes are the removed containers whose anonymous
	// volumes were to go with them.
	removedWithVolumes []string
	renamed            [][2]string
	nextID             int

	// waitCode per container ID (default 0).
	waitCodes map[string]int64
	// log output per container ID (mux'd on read).
	logOutputs map[string]string
	logOpts    []container.LogsOptions

	inspects map[string]container.InspectResponse
	list     []container.Summary // ContainerList result when set

	// startErrs fail the next ContainerStart calls, in order.
	startErrs []error

	volumes        []volume.CreateOptions
	removedVolumes []string

	execCmds    []string
	execOutputs map[string]string // command -> stdout
	execCodes   map[string]int    // command -> exit code

	statsBody string
	// statsQueue answers before statsBody, one entry per read.
	statsQueue []string

	netConnects    [][2]string
	netDisconnects [][2]string
	netConnectErr  error

	removedImages []string
	prunedImages  bool
	tagged        [][2]string // ImageTag source, target
	tagErr        error

	imageListErr     error
	imageListFilters []string

	imageInspects int

	// eventStreams answer Events calls in order; past the end a call gets a
	// stream that stays open until its context ends. eventFilters records
	// each call's filters.
	eventStreams []fakeEventStream
	eventFilters []filters.Args
}

// fakeEventStream is one scripted Events subscription.
type fakeEventStream struct {
	msgs chan events.Message
	errs chan error
}

func newFakeEventStream() fakeEventStream {
	return fakeEventStream{msgs: make(chan events.Message), errs: make(chan error, 1)}
}

func newFakeAPI() *fakeAPI {
	return &fakeAPI{
		images:      map[string]image.InspectResponse{},
		pullBodies:  map[string]string{},
		waitCodes:   map[string]int64{},
		logOutputs:  map[string]string{},
		inspects:    map[string]container.InspectResponse{},
		execOutputs: map[string]string{},
		execCodes:   map[string]int{},
	}
}

func (f *fakeAPI) Ping(context.Context) (types.Ping, error) {
	return types.Ping{}, f.pingErr
}

func (f *fakeAPI) Info(context.Context) (system.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.infoCalls++
	return f.info, f.infoErr
}

func (f *fakeAPI) BuildCachePrune(_ context.Context, opts build.CachePruneOptions) (*build.CachePruneReport, error) {
	f.mu.Lock()
	hook := f.cachePruneHook
	f.cachePruneHook = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cachePrunes = append(f.cachePrunes, opts)
	if f.cachePruneErr != nil {
		return nil, f.cachePruneErr
	}
	return &build.CachePruneReport{SpaceReclaimed: 1}, nil
}

func (f *fakeAPI) ContainerCreate(_ context.Context, cfg *container.Config, hc *container.HostConfig, _ *network.NetworkingConfig, _ *ocispec.Platform, name string) (container.CreateResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return container.CreateResponse{}, f.createErr
	}
	f.nextID++
	id := fmt.Sprintf("ctr%d", f.nextID)
	f.created = append(f.created, createCall{Config: cfg, HostConfig: hc, Name: name, ID: id})
	return container.CreateResponse{ID: id}, nil
}

func (f *fakeAPI) ContainerStart(_ context.Context, id string, _ container.StartOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.startErrs) > 0 {
		err := f.startErrs[0]
		f.startErrs = f.startErrs[1:]
		return err
	}
	f.started = append(f.started, id)
	return nil
}

func (f *fakeAPI) ContainerStop(_ context.Context, id string, _ container.StopOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, id)
	if _, ok := f.inspects[id]; !ok {
		return notFoundErr{"No such container: " + id}
	}
	return nil
}

func (f *fakeAPI) ContainerRemove(_ context.Context, id string, opts container.RemoveOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, id)
	if opts.RemoveVolumes {
		f.removedWithVolumes = append(f.removedWithVolumes, id)
	}
	return nil
}

func (f *fakeAPI) ContainerInspect(_ context.Context, id string) (container.InspectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if resp, ok := f.inspects[id]; ok {
		return resp, nil
	}
	return container.InspectResponse{}, notFoundErr{"No such container: " + id}
}

func (f *fakeAPI) ContainerStatPath(_ context.Context, _, _ string) (container.PathStat, error) {
	return container.PathStat{}, notFoundErr{"stat: no such path"}
}

func (f *fakeAPI) ContainerList(context.Context, container.ListOptions) ([]container.Summary, error) {
	if f.list != nil {
		return f.list, nil
	}
	return []container.Summary{
		{ID: "abcdef0123456789", Names: []string{"/one"}, Image: "img", State: "running", Status: "Up", Created: 5},
	}, nil
}

func muxBytes(stdout string) []byte {
	var buf bytes.Buffer
	w := stdcopy.NewStdWriter(&buf, stdcopy.Stdout)
	w.Write([]byte(stdout))
	return buf.Bytes()
}

func (f *fakeAPI) ContainerLogs(_ context.Context, id string, opts container.LogsOptions) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logOpts = append(f.logOpts, opts)
	out, ok := f.logOutputs[id]
	if !ok {
		out = ""
	}
	return io.NopCloser(bytes.NewReader(muxBytes(out))), nil
}

func (f *fakeAPI) ContainerWait(_ context.Context, id string, _ container.WaitCondition) (<-chan container.WaitResponse, <-chan error) {
	waitCh := make(chan container.WaitResponse, 1)
	errCh := make(chan error, 1)
	f.mu.Lock()
	code := f.waitCodes[id]
	f.mu.Unlock()
	waitCh <- container.WaitResponse{StatusCode: code}
	return waitCh, errCh
}

func (f *fakeAPI) ContainerRename(_ context.Context, id, newName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renamed = append(f.renamed, [2]string{id, newName})
	return nil
}

func (f *fakeAPI) ContainerStatsOneShot(context.Context, string) (container.StatsResponseReader, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body := f.statsBody
	if len(f.statsQueue) > 0 {
		body, f.statsQueue = f.statsQueue[0], f.statsQueue[1:]
	}
	return container.StatsResponseReader{
		Body: io.NopCloser(bytes.NewReader([]byte(body))),
	}, nil
}

func (f *fakeAPI) ContainerAttach(_ context.Context, id string, o container.AttachOptions) (types.HijackedResponse, error) {
	server, client := net.Pipe()
	f.mu.Lock()
	capture := f.captureStdin && o.Stdin
	echo := f.echoStdin
	first := f.stderrFirst
	f.mu.Unlock()
	if first != nil {
		go func() {
			defer server.Close()
			var buf bytes.Buffer
			stdcopy.NewStdWriter(&buf, stdcopy.Stderr).Write(first)
			server.Write(buf.Bytes())
		}()
		return types.NewHijackedResponse(client, ""), nil
	}
	if echo > 0 && o.Stdin {
		go func() {
			defer server.Close()
			buf := make([]byte, 32<<10)
			for read := 0; read < echo; {
				n, err := server.Read(buf)
				if n > 0 {
					read += n
					if _, werr := server.Write(muxBytes(string(buf[:n]))); werr != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()
		return types.NewHijackedResponse(client, ""), nil
	}
	if !capture {
		server.Close()
		return types.NewHijackedResponse(client, ""), nil
	}
	go func() {
		buf := make([]byte, 64<<10)
		n, _ := server.Read(buf)
		f.mu.Lock()
		if f.stdin == nil {
			f.stdin = map[string][]byte{}
		}
		f.stdin[id] = buf[:n]
		f.mu.Unlock()
		server.Close()
	}()
	return types.NewHijackedResponse(client, ""), nil
}

func (f *fakeAPI) ContainerExecCreate(_ context.Context, _ string, options container.ExecOptions) (container.ExecCreateResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := ""
	if len(options.Cmd) == 3 {
		cmd = options.Cmd[2]
	}
	f.execCmds = append(f.execCmds, cmd)
	return container.ExecCreateResponse{ID: "exec:" + cmd}, nil
}

func (f *fakeAPI) ContainerExecAttach(_ context.Context, execID string, _ container.ExecAttachOptions) (types.HijackedResponse, error) {
	f.mu.Lock()
	cmd := execID[len("exec:"):]
	out := f.execOutputs[cmd]
	f.mu.Unlock()

	server, cl := net.Pipe()
	go func() {
		server.Write(muxBytes(out))
		server.Close()
	}()
	return types.HijackedResponse{Conn: cl, Reader: bufio.NewReader(cl)}, nil
}

func (f *fakeAPI) ContainerExecInspect(_ context.Context, execID string) (container.ExecInspect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := execID[len("exec:"):]
	return container.ExecInspect{ExitCode: f.execCodes[cmd]}, nil
}

func (f *fakeAPI) ContainerExecResize(context.Context, string, container.ResizeOptions) error {
	return nil
}

func (f *fakeAPI) ImageInspectWithRaw(_ context.Context, id string) (image.InspectResponse, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.imageInspects++
	if resp, ok := f.images[id]; ok {
		return resp, nil, nil
	}
	return image.InspectResponse{}, nil, notFoundErr{"No such image: " + id}
}

func (f *fakeAPI) ImagePull(_ context.Context, ref string, _ image.PullOptions) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulled = append(f.pulled, ref)
	body, ok := f.pullBodies[ref]
	if !ok {
		body = `{"status":"Pulling from library"}` + "\n"
	}
	// The image becomes "local" after a pull that did not report an error;
	// a seeded image keeps its config, as a re-pull of the same tag would.
	if _, local := f.images[ref]; !local && !strings.Contains(body, `"error"`) {
		f.images[ref] = image.InspectResponse{}
	}
	return io.NopCloser(bytes.NewReader([]byte(body))), nil
}

func (f *fakeAPI) ImageList(_ context.Context, opts image.ListOptions) ([]image.Summary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.imageListErr != nil {
		return nil, f.imageListErr
	}
	f.imageListFilters = append(f.imageListFilters, opts.Filters.Get("reference")...)
	byID := map[string]*image.Summary{}
	var order []string
	for ref, img := range f.images {
		if img.ID == "" || strings.HasPrefix(ref, "sha256:") {
			continue
		}
		s := byID[img.ID]
		if s == nil {
			s = &image.Summary{ID: img.ID}
			byID[img.ID] = s
			order = append(order, img.ID)
		}
		s.RepoTags = append(s.RepoTags, ref)
	}
	out := make([]image.Summary, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out, nil
}

func (f *fakeAPI) ImageRemove(_ context.Context, id string, _ image.RemoveOptions) ([]image.DeleteResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.images[id]; !ok {
		return nil, notFoundErr{"No such image: " + id}
	}
	delete(f.images, id)
	f.removedImages = append(f.removedImages, id)
	return []image.DeleteResponse{{Deleted: id}}, nil
}

func (f *fakeAPI) ImageTag(_ context.Context, source, target string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tagErr != nil {
		return f.tagErr
	}
	img, ok := f.images[source]
	if !ok {
		for _, candidate := range f.images {
			if candidate.ID == source {
				img, ok = candidate, true
				break
			}
		}
	}
	if !ok {
		return notFoundErr{"No such image: " + source}
	}
	f.images[target] = img
	f.tagged = append(f.tagged, [2]string{source, target})
	return nil
}

func (f *fakeAPI) ImagesPrune(context.Context, filters.Args) (image.PruneReport, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prunedImages = true
	return image.PruneReport{}, nil
}

func (f *fakeAPI) NetworkList(context.Context, network.ListOptions) ([]network.Summary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []network.Summary
	for _, n := range f.networks {
		internal := f.preInternal[n]
		var options map[string]string
		if opts, ok := f.netCreateOpts[n]; ok {
			internal = opts.Internal
			options = opts.Options
		}
		out = append(out, network.Summary{Name: n, Internal: internal, Options: options})
	}
	return out, nil
}

func (f *fakeAPI) NetworkCreate(_ context.Context, name string, opts network.CreateOptions) (network.CreateResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.networks = append(f.networks, name)
	if f.netCreateOpts == nil {
		f.netCreateOpts = map[string]network.CreateOptions{}
	}
	f.netCreateOpts[name] = opts
	return network.CreateResponse{ID: name}, nil
}

func (f *fakeAPI) NetworkConnect(_ context.Context, networkID, containerID string, _ *network.EndpointSettings) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.netConnectErr != nil {
		return f.netConnectErr
	}
	f.netConnects = append(f.netConnects, [2]string{networkID, containerID})
	return nil
}

func (f *fakeAPI) NetworkDisconnect(_ context.Context, networkID, containerID string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.netDisconnects = append(f.netDisconnects, [2]string{networkID, containerID})
	return nil
}

func (f *fakeAPI) VolumeCreate(_ context.Context, opts volume.CreateOptions) (volume.Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumes = append(f.volumes, opts)
	return volume.Volume{Name: opts.Name, Driver: opts.Driver, Options: opts.DriverOpts, Labels: opts.Labels}, nil
}

func (f *fakeAPI) VolumeRemove(_ context.Context, id string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedVolumes = append(f.removedVolumes, id)
	return nil
}

func (f *fakeAPI) VolumeList(context.Context, volume.ListOptions) (volume.ListResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out volume.ListResponse
	for _, v := range f.volumes {
		out.Volumes = append(out.Volumes, &volume.Volume{Name: v.Name, Labels: v.Labels})
	}
	return out, nil
}

func (f *fakeAPI) Events(ctx context.Context, opts events.ListOptions) (<-chan events.Message, <-chan error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.eventFilters = append(f.eventFilters, opts.Filters)
	if len(f.eventStreams) > 0 {
		s := f.eventStreams[0]
		f.eventStreams = f.eventStreams[1:]
		return s.msgs, s.errs
	}
	s := newFakeEventStream()
	go func() {
		<-ctx.Done()
		s.errs <- ctx.Err()
	}()
	return s.msgs, s.errs
}

func (f *fakeAPI) eventCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.eventFilters)
}
