// Package docker is the Go port of server/src/Container.js (plus
// Container/Builder.js in builder.go): app container lifecycle, image
// management, git clone/fetch sandboxes and the native two-stage builder,
// backed by the official Docker SDK instead of dockerode.
//
// API style: like Node, methods are context-less (the orchestrator has no
// cancellation story — the watchdog restarts the whole process) and most
// getters swallow errors into zero values, logging anything that is not a
// 404. Availability is probed once at construction: a host whose Docker
// engine is down when odac-server starts stays "unavailable" until the next
// restart, exactly like Node's constructor-time ping.
//
// Deviations from Node (deliberate): Env lists are assembled in sorted key
// order (Node: object insertion order — Docker does not care); the
// availability flag lives on the Client, not in config.container (contract
// 0.6: ephemeral runtime state must not hit the config file).
package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/build"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/strslice"
	"github.com/docker/docker/api/types/system"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/docker/go-connections/nat"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"odac/internal/applog"
	"odac/internal/gpu"
	"odac/internal/kernel"
	"odac/internal/logx"
	"odac/internal/netmode"
	"odac/internal/ports"
	"odac/internal/resources"
	"odac/internal/rundir"
)

// DefaultNetwork is the shared bridge an app joins when its record names no
// networks of its own. Exported because appmgr leaves a list that names only
// this one unpersisted, so the record of an untouched app does not change.
const DefaultNetwork = "odac-network"

// IsolatedNetwork is the shared `internal` bridge for isolated apps: same
// driver, no route off the host. Kept separate from DefaultNetwork because
// `internal` is a network-level property — it cannot be toggled per container,
// so no-egress apps need a bridge of their own. Exported because appmgr names
// it when telling an operator where to attach a peer app.
const IsolatedNetwork = "odac-network-isolated"

// infoTimeout caps the daemon-info call behind Runtimes(); the caller is on
// the Hub's payload path and must not wait on a wedged daemon.
const infoTimeout = 2 * time.Second

// probeTimeout caps the state probes (IsRunning, RunningNames, GetIP). They
// run on the 1-second tick and on the proxy sync, and the SDK sets no
// deadline of its own, so a daemon stalled under I/O pressure would hold
// those paths forever.
const probeTimeout = 3 * time.Second

// API is the narrow slice of the Docker SDK client the orchestrator uses.
// *client.Client satisfies it; tests inject fakes.
type API interface {
	Ping(ctx context.Context) (types.Ping, error)
	Info(ctx context.Context) (system.Info, error)
	ContainerCreate(ctx context.Context, config *container.Config, hostConfig *container.HostConfig, networkingConfig *network.NetworkingConfig, platform *ocispec.Platform, containerName string) (container.CreateResponse, error)
	ContainerStart(ctx context.Context, containerID string, options container.StartOptions) error
	ContainerStop(ctx context.Context, containerID string, options container.StopOptions) error
	ContainerRemove(ctx context.Context, containerID string, options container.RemoveOptions) error
	ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error)
	ContainerStatPath(ctx context.Context, containerID, path string) (container.PathStat, error)
	ContainerList(ctx context.Context, options container.ListOptions) ([]container.Summary, error)
	ContainerLogs(ctx context.Context, containerID string, options container.LogsOptions) (io.ReadCloser, error)
	ContainerWait(ctx context.Context, containerID string, condition container.WaitCondition) (<-chan container.WaitResponse, <-chan error)
	ContainerRename(ctx context.Context, containerID, newContainerName string) error
	ContainerStatsOneShot(ctx context.Context, containerID string) (container.StatsResponseReader, error)
	ContainerAttach(ctx context.Context, containerID string, options container.AttachOptions) (types.HijackedResponse, error)
	ContainerExecCreate(ctx context.Context, containerID string, options container.ExecOptions) (container.ExecCreateResponse, error)
	ContainerExecAttach(ctx context.Context, execID string, config container.ExecAttachOptions) (types.HijackedResponse, error)
	ContainerExecInspect(ctx context.Context, execID string) (container.ExecInspect, error)
	ContainerExecResize(ctx context.Context, execID string, options container.ResizeOptions) error
	ImageInspectWithRaw(ctx context.Context, imageID string) (image.InspectResponse, []byte, error)
	ImagePull(ctx context.Context, refStr string, options image.PullOptions) (io.ReadCloser, error)
	ImageList(ctx context.Context, options image.ListOptions) ([]image.Summary, error)
	ImageRemove(ctx context.Context, imageID string, options image.RemoveOptions) ([]image.DeleteResponse, error)
	ImageTag(ctx context.Context, source, target string) error
	ImagesPrune(ctx context.Context, pruneFilter filters.Args) (image.PruneReport, error)
	BuildCachePrune(ctx context.Context, opts build.CachePruneOptions) (*build.CachePruneReport, error)
	NetworkList(ctx context.Context, options network.ListOptions) ([]network.Summary, error)
	NetworkCreate(ctx context.Context, name string, options network.CreateOptions) (network.CreateResponse, error)
	NetworkConnect(ctx context.Context, networkID, containerID string, config *network.EndpointSettings) error
	NetworkDisconnect(ctx context.Context, networkID, containerID string, force bool) error
	VolumeCreate(ctx context.Context, options volume.CreateOptions) (volume.Volume, error)
	VolumeRemove(ctx context.Context, volumeID string, force bool) error
	VolumeList(ctx context.Context, options volume.ListOptions) (volume.ListResponse, error)
	Events(ctx context.Context, options events.ListOptions) (<-chan events.Message, <-chan error)
}

// Mount is one volume mapping. Container may carry a ":ro" suffix.
type Mount struct{ Host, Container string }

// Device is one host-device mapping; an empty Container defaults to Host.
type Device struct{ Host, Container string }

// RunOptions ports Container.runApp's options object.
type RunOptions struct {
	Image string
	// Ports holds the app's port entries (decoded config JSON). Only
	// published entries become Docker PortBindings; proxy-routed ones are
	// routing metadata and are skipped (defense in depth — App filters too).
	Ports   []map[string]any
	Volumes []Mount
	Devices []Device
	Env     map[string]string
	Cmd     []string
	User    string
	// GPU is the validated accelerator request, nil for a CPU app.
	GPU *gpu.Spec
	// Privileged enables Docker Privileged mode. SECURITY: full host
	// device/kernel access; CLI-only escape hatch.
	Privileged bool
	// NetworkMode selects the container's network namespace, empty meaning
	// ODAC's shared bridge. SECURITY: netmode.Host removes network isolation
	// — the app shares the host namespace and can reach every service bound
	// to loopback, ODAC's own API among them.
	NetworkMode string
	// Isolated puts a bridge container on ODAC's `internal` network, cutting
	// off all outbound access. Orthogonal to NetworkMode and meaningful only
	// alongside the bridge: a host-namespace container has no bridge to
	// isolate, so the two never combine (appmgr refuses it).
	Isolated bool
	// Networks is the app's persisted network list: nil means DefaultNetwork
	// alone, a non-nil empty list means PrivateNetwork. Bridge apps only:
	// host networking has no bridge to join and isolation would lose its
	// guarantee, so both ignore it.
	Networks []string
	// Kernel is the validated capability / sysctl request, nil for an app
	// that asked for neither — which must produce byte-identical container
	// config to what it produced before the field existed. SECURITY: every
	// name in it passed kernel's allowlist; do not fill it from raw payload.
	Kernel *kernel.Spec
	// Resources is the validated sizing request, nil for an app that asked
	// for none, which must produce byte-identical container config to what
	// it produced before the field existed.
	Resources *resources.Spec
}

// BuildLog is the phase-aware build log control the container operations
// stream into; *applog.BuildControl satisfies it. Nil is allowed everywhere.
type BuildLog interface {
	io.Writer
	StartPhase(name string)
	EndPhase(name string, success bool)
}

// HostPathResolver converts a container-internal path to the host-native
// path Docker needs (DooD). Exposed so appmgr can reuse it in list().
type HostPathResolver interface {
	ResolveHostPath(localPath string) string
}

// Client wraps the Docker API with Container.js semantics.
type Client struct {
	api       API
	log       *logx.Logger
	available bool

	// hostRoot is ODAC_HOST_ROOT: the host path that the orchestrator's
	// /app directory is bind-mounted from (empty on bare metal).
	hostRoot string

	// logsRoot feeds the builder's self-created loggers (<base>/logs).
	logsRoot string

	// netMu makes ensureNetwork's look and create one step, so two
	// starts never both create a network of one name.
	netMu sync.Mutex

	mu           sync.Mutex
	activeBuilds map[string]bool
	buildLoggers map[string]*applog.Logger

	// cpuSamples holds the last CPU counters of each container by name, the
	// baseline of the next GetStats; guarded by mu.
	cpuSamples map[string]cpuSample

	// images caches what app.list reports per image ID (ImageDigest,
	// ImageVersionMeta), one inspect per ID.
	images imageInfoCache

	// dockerRoot is the engine's DockerRootDir once read (DataRootSpace),
	// logDriver its default logging driver from the same docker info;
	// guarded by mu.
	dockerRoot string
	logDriver  string

	appLogMaxSize  int64
	buildCacheKeep int64
	cachePruning   atomic.Bool
	// cachePruneEmpty is a lowDisk trim asked for while another ran.
	cachePruneEmpty atomic.Bool

	// appNames resolves managed app names for CreateTerminalSession
	// (injected by main; see SetAppNames).
	appNames func() []string

	// selfImage caches SelfImage: a container's image never changes.
	selfImage string
	// noIOWeight is set once a backup container failed to start for want
	// of I/O weight support (see startAttached).
	noIOWeight bool
}

// Options configures New.
type Options struct {
	// HostRoot is the ODAC_HOST_ROOT env value (may be empty).
	HostRoot string
	// LogsRoot is where per-app logs live, e.g. <baseDir>/logs.
	LogsRoot string
	// AppLogMaxSize caps each app container's json-file log in bytes; zero
	// or negative leaves the engine's default (ODAC_APP_LOG_MAX_SIZE).
	AppLogMaxSize int64
	// BuildCacheKeep is the build cache a trim leaves, negative never
	// trimming (ODAC_BUILD_CACHE_MAX).
	BuildCacheKeep int64
}

// Connect builds a Client over the real Docker engine (env-configured, API
// version negotiated) and probes availability once.
func Connect(opts Options) (*Client, error) {
	api, err := newEngineAPI()
	if err != nil {
		return nil, err
	}
	return New(api, opts), nil
}

// New builds a Client over any API implementation and probes availability
// once, mirroring Node's constructor-time ping.
func New(api API, opts Options) *Client {
	c := &Client{
		api:            api,
		log:            logx.New("Container"),
		hostRoot:       opts.HostRoot,
		logsRoot:       opts.LogsRoot,
		appLogMaxSize:  opts.AppLogMaxSize,
		buildCacheKeep: opts.BuildCacheKeep,
		activeBuilds:   map[string]bool{},
		buildLoggers:   map[string]*applog.Logger{},
		cpuSamples:     map[string]cpuSample{},
	}
	if _, err := api.Ping(context.Background()); err == nil {
		c.available = true
		c.log.Log("Docker is available")
	} else {
		c.log.Error("Docker is not available")
	}
	return c
}

// Available reports whether Docker answered the construction-time ping.
func (c *Client) Available() bool { return c.available }

// Runtimes reports the OCI runtimes the daemon has registered (`docker info`
// → Runtimes), sorted. It exists for the GPU gate in sysinfo: only a daemon
// that knows the `nvidia` runtime can hand a card to an app container, and
// that fact is visible from inside ODAC's own container while the host's
// driver state often is not. Empty when Docker is unavailable or the daemon
// does not answer within infoTimeout.
func (c *Client) Runtimes() []string {
	if !c.available {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), infoTimeout)
	defer cancel()
	info, err := c.api.Info(ctx)
	if err != nil {
		c.log.Error("Failed to read docker info: %s", err.Error())
		return nil
	}
	names := make([]string, 0, len(info.Runtimes))
	for name := range info.Runtimes {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ResolveHostPath ports Container.resolveHostPath (DooD support): a
// container-internal /app path is rewritten under ODAC_HOST_ROOT so the
// host's Docker daemon can bind-mount it.
func (c *Client) ResolveHostPath(localPath string) string {
	if c.hostRoot == "" {
		return localPath
	}
	if strings.HasPrefix(localPath, "/app") {
		return filepath.Join(c.hostRoot, localPath[4:])
	}
	if !filepath.IsAbs(localPath) {
		if abs, err := filepath.Abs(localPath); err == nil && strings.HasPrefix(abs, "/app") {
			return filepath.Join(c.hostRoot, abs[4:])
		}
	}
	return localPath
}

// StatPathIsDir stats a path inside the named container's filesystem and
// reports whether it is a directory. ok is false when Docker is unavailable,
// the container is not present/running, or the path does not exist there —
// callers treat !ok as "unknown" and fall back to other signals. Used to
// classify a volume's file-vs-directory intent from the app's live container.
func (c *Client) StatPathIsDir(name, containerPath string) (isDir bool, ok bool) {
	if !c.available {
		return false, false
	}
	stat, err := c.api.ContainerStatPath(context.Background(), name, containerPath)
	if err != nil {
		return false, false
	}
	return stat.Mode.IsDir(), true
}

// RegisterBuildLogger / UnregisterBuildLogger / SubscribeToBuildLogs /
// GetLastBuildLog port the build-log registry the Hub reads through.

func (c *Client) RegisterBuildLogger(appName string, logger *applog.Logger) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buildLoggers[appName] = logger
}

func (c *Client) UnregisterBuildLogger(appName string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.buildLoggers, appName)
}

// SubscribeToBuildLogs attaches cb to the app's registered build logger;
// nil unsubscribe when no build logger is registered.
func (c *Client) SubscribeToBuildLogs(appName string, cb func(applog.Entry)) func() {
	c.mu.Lock()
	logger := c.buildLoggers[appName]
	c.mu.Unlock()
	if logger == nil {
		return nil
	}
	return logger.Subscribe(cb, applog.Build)
}

// GetLastBuildLog reads the app's most recent build log from disk ("" when
// none or unreadable).
func (c *Client) GetLastBuildLog(appName string) string {
	logger := applog.New(c.logsRoot, appName)
	if err := logger.Init(); err != nil {
		return ""
	}
	return logger.ReadLastBuildLog()
}

// EnsureImage pulls the image when it is missing locally, streaming pull
// progress into logw (Node's followProgress rendering: raw `stream` events
// verbatim, `status [progress]` lines otherwise). Safe to call repeatedly.
func (c *Client) EnsureImage(imageName string, logw io.Writer) error {
	ctx := context.Background()
	if _, _, err := c.api.ImageInspectWithRaw(ctx, imageName); err == nil {
		if logw != nil {
			fmt.Fprintf(logw, "Image %s already exists locally.\n", imageName)
		}
		return nil
	}

	c.log.Log("Pulling image %s...", imageName)
	if logw != nil {
		fmt.Fprintf(logw, "Pulling image %s...\n", imageName)
	}
	if err := c.pull(ctx, imageName, logw); err != nil {
		return c.pullFailed(imageName, logw, err)
	}
	if logw != nil {
		fmt.Fprintf(logw, "Image %s pulled successfully.\n", imageName)
	}
	c.log.Log("Image %s pulled successfully.", imageName)
	return nil
}

// RefreshImage pulls a tag even when a local copy exists, because a floating
// tag such as golang:1.26-alpine or node:lts-alpine moves upstream and the
// cached copy never does: a go.mod asking for the next patch release then
// fails to build forever. An unreachable or rate-limited registry falls back
// to the local copy, noted in logw, so a refresh never fails a build that
// would have worked before. Digest-pinned images need only EnsureImage.
func (c *Client) RefreshImage(imageName string, logw io.Writer) error {
	ctx := context.Background()
	err := c.pull(ctx, imageName, nil)
	if err == nil {
		return nil
	}
	if _, _, ierr := c.api.ImageInspectWithRaw(ctx, imageName); ierr != nil {
		return c.pullFailed(imageName, logw, err)
	}
	c.log.Warn("Could not refresh image %s, using the local copy: %s", imageName, err.Error())
	if logw != nil {
		fmt.Fprintf(logw, "Could not refresh image %s, using the local copy: %s\n", imageName, err.Error())
	}
	return nil
}

// pull streams one image pull, rendering progress into logw the way Node's
// followProgress did: raw `stream` events verbatim, `status [progress]`
// lines otherwise. A pull has no time limit of its own, since a large image on a
// slow line or disk needs long, but one that reports nothing for
// pullStallTimeout ends with errPullStalled.
func (c *Client) pull(parent context.Context, imageName string, logw io.Writer) (err error) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	stall := time.AfterFunc(pullStallTimeout, func() { cancel(errPullStalled) })
	defer stall.Stop()
	defer func() {
		// The engine's error for an aborted pull is a transport error.
		if err != nil && errors.Is(context.Cause(ctx), errPullStalled) {
			err = errPullStalled
		}
	}()

	rc, err := c.api.ImagePull(ctx, imageName, image.PullOptions{})
	if err != nil {
		return err
	}
	defer rc.Close()

	dec := json.NewDecoder(rc)
	for {
		var msg struct {
			Stream   string `json:"stream"`
			Status   string `json:"status"`
			Progress string `json:"progress"`
			Error    string `json:"error"`
		}
		if err := dec.Decode(&msg); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		stall.Reset(pullStallTimeout)
		if msg.Error != "" {
			return errors.New(msg.Error)
		}
		if logw == nil {
			continue
		}
		if msg.Stream != "" {
			io.WriteString(logw, msg.Stream)
		} else if msg.Status != "" {
			line := msg.Status
			if msg.Progress != "" {
				line += " " + msg.Progress
			}
			io.WriteString(logw, line+"\n")
		}
	}
}

// PullError is a failed pull of an image ODAC or the catalog chose. Its text is the
// engine's; Reason is one of the closed Image reasons.
type PullError struct {
	Reason string
	Err    error
}

func (e *PullError) Error() string { return e.Err.Error() }
func (e *PullError) Unwrap() error { return e.Err }

func (c *Client) pullFailed(imageName string, logw io.Writer, err error) error {
	c.log.Error("Failed to pull image %s: %s", imageName, err.Error())
	if logw != nil {
		fmt.Fprintf(logw, "Failed to pull image %s: %s\n", imageName, err.Error())
	}
	return &PullError{Reason: pullReason(err), Err: err}
}

// ErrGPUUnavailable reports that the daemon refused a container's GPU
// request: the hardware may be present, but the engine has no way to hand it
// over (NVIDIA: nvidia-container-toolkit missing or never registered with
// dockerd; ROCm/Intel: the device nodes are absent). Callers match it with
// errors.Is to name the missing piece instead of "failed to start". The
// create-time pre-flight catches this earlier; this covers the rest —
// redeploys, and hosts that lost their toolkit after the app was created.
var ErrGPUUnavailable = errors.New("the container engine cannot provide the requested GPU")

// gpuRefusalSignatures are the daemon's ways of saying "I cannot give this
// container a GPU". Narrow on purpose: a GPU app also fails for ordinary
// reasons (missing image, port clash) and those must not be mislabelled.
var gpuRefusalSignatures = []string{
	"could not select device driver",     // --gpus with no nvidia device driver registered
	"unknown runtime specified",          // nvidia runtime missing from daemon.json
	"error gathering device information", // /dev/kfd or /dev/dri absent (ROCm, Intel)
	"no such device",
}

// gpuRefusal wraps a create error in ErrGPUUnavailable when the refusal is
// about the GPU request, keeping the daemon's own words attached.
func gpuRefusal(spec *gpu.Spec, err error) error {
	if spec == nil || err == nil {
		return err
	}
	message := strings.ToLower(err.Error())
	for _, signature := range gpuRefusalSignatures {
		if strings.Contains(message, signature) {
			return fmt.Errorf("%w (%s): %w", ErrGPUUnavailable, spec.Runtime, err)
		}
	}
	return err
}

// renderDeviceNodes are the DRM nodes ROCm and Intel compute need. Passing
// the directory lets the daemon expand it to every card/render node on the
// host — the same thing `docker run --device /dev/dri` does.
var renderDeviceNodes = map[string][]string{
	gpu.RuntimeROCm:  {"/dev/kfd", "/dev/dri"},
	gpu.RuntimeIntel: {"/dev/dri"},
}

// renderGroups is a test seam over the host's render group ids.
var renderGroups = gpu.RenderGroups

// kernelHostSpec is the host-config contribution of a capability / sysctl
// request.
type kernelHostSpec struct {
	caps    strslice.StrSlice
	sysctls map[string]string
}

// kernelHostConfig translates a validated kernel request into host config,
// logging what a container is being handed: an added capability is host
// privilege crossing into a container, and the only place an operator can
// later see that it happened is this log line.
//
// Host networking drops the net.* sysctls. The container joins the host's
// network namespace, so those settings would retune the host itself and the
// daemon refuses the create outright — and a refused create is not a visible
// failure here, it is a container the app manager recreates on every check
// tick. appmgr already drops them when an app switches to host mode; this is
// the second door, for a hand-edited config that never passed through it.
func (c *Client) kernelHostConfig(name string, spec *kernel.Spec, hostNetwork bool) kernelHostSpec {
	if spec == nil {
		return kernelHostSpec{}
	}
	if hostNetwork {
		if dropped := spec.NetSysctls(); len(dropped) > 0 {
			c.log.Log("App %s uses host networking: ignoring the network sysctls %s (they would configure the host's own namespace, which the engine refuses).",
				name, strings.Join(dropped, ", "))
			spec = spec.WithoutNetSysctls()
		}
	}
	if spec == nil {
		return kernelHostSpec{}
	}
	out := kernelHostSpec{}
	if len(spec.Caps) > 0 {
		c.log.Log("App %s runs with extra kernel capabilities: %s.", name, strings.Join(spec.Caps, ", "))
		out.caps = strslice.StrSlice(append([]string(nil), spec.Caps...))
	}
	if len(spec.Sysctls) > 0 {
		keys := make([]string, 0, len(spec.Sysctls))
		for k := range spec.Sysctls {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out.sysctls = make(map[string]string, len(spec.Sysctls))
		pairs := make([]string, 0, len(keys))
		for _, k := range keys {
			out.sysctls[k] = spec.Sysctls[k]
			pairs = append(pairs, k+"="+spec.Sysctls[k])
		}
		c.log.Log("App %s sets container sysctls: %s.", name, strings.Join(pairs, ", "))
	}
	return out
}

// shmHostConfig translates a validated sizing request into the /dev/shm
// size, 0 meaning "leave the engine's 64 MiB default alone", which is what
// every app that never asked for this gets, byte for byte.
//
// It is logged because /dev/shm is a RAM-backed tmpfs: the pages a container
// puts there come out of the host's memory, so a host under pressure needs a
// record of which containers were handed a bigger one.
func (c *Client) shmHostConfig(name string, spec *resources.Spec) int64 {
	size := spec.Shm()
	if size <= 0 {
		return 0
	}
	c.log.Log("App %s runs with a %s /dev/shm (default is %s).", name, resources.FormatSize(size), resources.FormatSize(resources.DefaultShmSize))
	return size
}

// gpuHostSpec is the host-config contribution of a GPU request.
type gpuHostSpec struct {
	requests []container.DeviceRequest
	devices  []container.DeviceMapping
	groups   []string
}

// gpuHostConfig translates a GPU request into Docker's two very different
// passthrough shapes. NVIDIA goes through DeviceRequests — the wire form of
// `docker run --gpus`, where the container runtime injects the host's driver
// userspace. ROCm and Intel need nothing of the sort: their userspace ships
// inside the image, so the contract is plain device nodes plus the
// supplementary groups that own them (see gpu.RenderGroups) — without those,
// an image that drops to a non-root user cannot open the render node it was
// just handed.
//
// Nothing here checks that the host can honour the request. That is
// deliberate: Docker refuses the create with "could not select device
// driver", which surfaces in the app's build log as a real failure instead
// of a container that silently ran on the CPU.
func (c *Client) gpuHostConfig(name string, spec *gpu.Spec) (gpuHostSpec, error) {
	if spec == nil {
		return gpuHostSpec{}, nil
	}
	c.log.Log("App %s requests GPU access (%s).", name, spec.String())

	if spec.Runtime == gpu.RuntimeNvidia {
		return gpuHostSpec{requests: []container.DeviceRequest{{
			Driver:       gpu.RuntimeNvidia,
			Count:        spec.Count, // gpu.CountAll and Docker's "all" are both -1
			Capabilities: [][]string{{"gpu"}},
		}}}, nil
	}

	nodes := renderDeviceNodes[spec.Runtime]
	if len(nodes) == 0 {
		// Parse() rejects unknown runtimes, so this is unreachable from the
		// wire; a hand-edited config lands here. Failing beats starting the
		// app on the CPU while the Cloud believes it has a card.
		return gpuHostSpec{}, fmt.Errorf("unsupported GPU runtime %q requested by app %s", spec.Runtime, name)
	}
	if spec.Count != gpu.CountAll {
		// Device nodes are all-or-nothing without knowing which render node
		// maps to which card; honouring "2" would be a guess.
		c.log.Log("App %s: the %s runtime cannot limit device count, passing every render node.", name, spec.Runtime)
	}

	devices := make([]container.DeviceMapping, 0, len(nodes))
	for _, node := range nodes {
		devices = append(devices, container.DeviceMapping{
			PathOnHost:        node,
			PathInContainer:   node,
			CgroupPermissions: "rwm",
		})
	}
	groups := renderGroups()
	if len(groups) == 0 {
		c.log.Log("App %s: no render group id resolved, %s access needs a root container.", name, spec.Runtime)
	}
	return gpuHostSpec{devices: devices, groups: groups}, nil
}

// RunApp ports Container.runApp: force-replace any container with this
// name, assemble Binds/Devices/PortBindings, ensure the shared network and
// image, create and start. Only published port entries reach Docker; public
// ones bind every interface, the rest loopback. isCancelled (optional) is
// consulted at three points — before the image pull, after it, and between
// create and start (the created container is removed) — and aborts the run;
// the bool reports whether the container actually started.
func (c *Client) RunApp(name string, options RunOptions, buildLog BuildLog, isCancelled func() bool) (bool, error) {
	if !c.available {
		return false, nil
	}
	ctx := context.Background()

	c.Remove(name)

	var binds []string
	for _, vol := range options.Volumes {
		binds = append(binds, c.ResolveHostPath(vol.Host)+":"+vol.Container)
	}

	hostNetwork := netmode.IsHost(options.NetworkMode)

	portBindings := nat.PortMap{}
	exposedPorts := nat.PortSet{}
	for _, entry := range options.Ports {
		// Defense in depth: a proxy-routed entry has no host binding to publish.
		if !ports.IsPublished(entry) {
			continue
		}
		// A host-namespace container binds host ports itself; the daemon
		// discards any PortBindings sent with it. Dropping them here keeps
		// the create call honest instead of relying on that silent discard.
		if hostNetwork {
			c.log.Log("App %s uses host networking: ignoring the published mapping for port %s (the app binds the host port directly).",
				name, jsString(entry["container"]))
			continue
		}
		proto := ports.Proto(entry)
		portKey := nat.Port(jsString(entry["container"]) + "/" + proto)
		if ports.IsPublic(entry) {
			c.log.Log("Publishing %s port %s/%s on every interface (public).", name, jsString(entry["host"]), proto)
		}
		// Append: Docker takes a list of host bindings per container port, so a
		// single container port may be published on several host ports.
		binding := nat.PortBinding{HostIP: ports.BindIP(entry), HostPort: jsString(entry["host"])}
		portBindings[portKey] = append(portBindings[portKey], binding)
		exposedPorts[portKey] = struct{}{}
	}

	var devices []container.DeviceMapping
	for _, dev := range options.Devices {
		inContainer := dev.Container
		if inContainer == "" {
			inContainer = dev.Host
		}
		devices = append(devices, container.DeviceMapping{
			PathOnHost:        dev.Host,
			PathInContainer:   inContainer,
			CgroupPermissions: "rwm",
		})
	}

	gpuCfg, err := c.gpuHostConfig(name, options.GPU)
	if err != nil {
		c.log.Error("Failed to start app container %s: %s", name, err.Error())
		return false, err
	}
	devices = append(devices, gpuCfg.devices...)

	netMode := DefaultNetwork
	var extraNetworks []string
	switch {
	case hostNetwork:
		// No shared bridge to ensure: the container joins the host namespace.
		netMode = netmode.Host
		c.log.Log("App %s runs with HOST networking: no network isolation from the host.", name)
		c.ignoreNetworks(name, options.Networks, "host networking")
	case options.Isolated:
		netMode = IsolatedNetwork
		c.ensureNetwork(ctx, IsolatedNetwork)
		c.log.Log("App %s runs ISOLATED on %s: no outbound network access.", name, IsolatedNetwork)
		// Any ordinary bridge would hand the app its egress back.
		c.ignoreNetworks(name, options.Networks, "isolation")
	default:
		nets := c.appNetworks(name, options.Networks)
		for _, n := range nets {
			c.ensureNetwork(ctx, n)
		}
		netMode, extraNetworks = nets[0], nets[1:]
	}

	kernelSpec := c.kernelHostConfig(name, options.Kernel, hostNetwork)
	shmSize := c.shmHostConfig(name, options.Resources)

	c.log.Log("Starting app container %s (%s)...", name, options.Image)

	if isCancelled != nil && isCancelled() {
		c.log.Log("Container creation for %s aborted before image pull.", name)
		return false, nil
	}

	if buildLog != nil {
		buildLog.StartPhase("pull_image")
	}
	if err := c.EnsureImage(options.Image, writerOrNil(buildLog)); err != nil {
		c.log.Error("Failed to start app container %s: %s", name, err.Error())
		return false, err
	}
	if buildLog != nil {
		buildLog.EndPhase("pull_image", true)
	}

	if isCancelled != nil && isCancelled() {
		c.log.Log("Container creation for %s aborted: operation was cancelled.", name)
		return false, nil
	}

	if buildLog != nil {
		buildLog.StartPhase("start_new_container")
	}

	cfg := &container.Config{
		Image:        options.Image,
		Env:          envList(options.Env),
		ExposedPorts: exposedPorts,
		Cmd:          options.Cmd,
		User:         options.User,
	}
	hostCfg := &container.HostConfig{
		RestartPolicy: container.RestartPolicy{Name: "unless-stopped"},
		Binds:         binds,
		Resources:     container.Resources{Devices: devices, DeviceRequests: gpuCfg.requests},
		PortBindings:  portBindings,
		NetworkMode:   container.NetworkMode(netMode),
		GroupAdd:      gpuCfg.groups,
		Privileged:    options.Privileged,
		CapAdd:        kernelSpec.caps,
		Sysctls:       kernelSpec.sysctls,
		ShmSize:       shmSize,
		LogConfig:     c.appLogConfig(),
	}

	created, err := c.api.ContainerCreate(ctx, cfg, hostCfg, nil, nil, name)
	if err != nil {
		err = gpuRefusal(options.GPU, err)
		c.log.Error("Failed to start app container %s: %s", name, err.Error())
		if buildLog != nil {
			// The daemon's reason is the only actionable part of this
			// failure; without this it lived in the server log alone and the
			// phase stayed open forever.
			fmt.Fprintf(buildLog, "%s\n", err.Error())
			buildLog.EndPhase("start_new_container", false)
		}
		return false, err
	}

	// Joined before start, so the app never runs without a network it was given.
	for _, n := range extraNetworks {
		if err := c.api.NetworkConnect(ctx, n, created.ID, nil); err != nil {
			c.log.Error("Failed to connect app container %s to network %s: %s", name, n, err.Error())
			c.removeUnstarted(ctx, created.ID)
			if buildLog != nil {
				fmt.Fprintf(buildLog, "%s\n", err.Error())
				buildLog.EndPhase("start_new_container", false)
			}
			return false, err
		}
	}

	if isCancelled != nil && isCancelled() {
		c.log.Log("Container creation for %s aborted before starting. Removing created container.", name)
		c.removeUnstarted(ctx, created.ID)
		return false, nil
	}

	if err := c.api.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		c.log.Error("Failed to start app container %s: %s", name, err.Error())
		// A green's name is never used again, so what it left stays.
		c.removeUnstarted(ctx, created.ID)
		return false, err
	}
	if buildLog != nil {
		buildLog.EndPhase("start_new_container", true)
	}
	return true, nil
}

// envList renders an env map as KEY=VALUE strings in sorted key order.
func envList(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}

// writerOrNil narrows a possibly-nil BuildLog interface to io.Writer.
func writerOrNil(b BuildLog) io.Writer {
	if b == nil {
		return nil
	}
	return b
}

// Stop stops the container; 404/304 are silent like Node.
func (c *Client) Stop(name string) {
	if !c.available {
		return
	}
	if err := c.api.ContainerStop(context.Background(), name, container.StopOptions{}); err != nil {
		if !client.IsErrNotFound(err) {
			c.log.Error("Failed to stop container %s: %s", name, err.Error())
		}
	}
}

// removeUnstarted removes an app container that never ran, with the
// anonymous volumes the engine created for it: nothing wrote to them yet.
func (c *Client) removeUnstarted(ctx context.Context, id string) {
	if err := c.api.ContainerRemove(ctx, id, container.RemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !client.IsErrNotFound(err) {
		c.log.Error("Failed to remove container %s: %s", id, err.Error())
	}
}

// Remove force-removes the container; 404 is silent. Its anonymous volumes
// stay: the app ran, so they may hold data of a path nobody mounted.
func (c *Client) Remove(name string) {
	if !c.available {
		return
	}
	if err := c.api.ContainerRemove(context.Background(), name, container.RemoveOptions{Force: true}); err != nil {
		if !client.IsErrNotFound(err) {
			c.log.Error("Failed to remove container %s: %s", name, err.Error())
		}
	}
}

// RemoveImage deletes an app's built image (odac-app-<name>) so that
// create/delete churn does not leak orphaned images onto the host disk —
// Container.js only ever removed the container, letting images pile up until
// the engine filled the disk. Force covers the tag still being referenced by
// stopped containers we already removed; PruneChildren clears the now-untagged
// parent layers. A 404 (image never built, or already gone) is not an error.
func (c *Client) RemoveImage(imageName string) {
	if !c.available {
		return
	}
	if _, err := c.api.ImageRemove(context.Background(), imageName, image.RemoveOptions{
		Force:         true,
		PruneChildren: true,
	}); err != nil {
		if !client.IsErrNotFound(err) {
			c.log.Error("Failed to remove image %s: %s", imageName, err.Error())
		}
	}
}

// PruneDanglingImages removes untagged (<none>) images — the layers orphaned
// every time a redeploy retags odac-app-<name> onto a freshly built image.
// Docker never prunes an image still referenced by a container, so this is
// safe to call after a successful deploy. Mirrors `docker image prune -f`.
func (c *Client) PruneDanglingImages() {
	if !c.available {
		return
	}
	report, err := c.api.ImagesPrune(context.Background(), filters.NewArgs(filters.Arg("dangling", "true")))
	if err != nil {
		c.log.Error("Failed to prune dangling images: %s", err.Error())
		return
	}
	if report.SpaceReclaimed > 0 {
		c.log.Log("Pruned %d dangling image(s), reclaimed %d bytes", len(report.ImagesDeleted), report.SpaceReclaimed)
	}
}

// Rename renames a container (used by the Blue-Green switch).
func (c *Client) Rename(oldName, newName string) error {
	return c.api.ContainerRename(context.Background(), oldName, newName)
}

// StreamLogs follows the container's stdout/stderr, demuxing into the two
// writers, until the stream ends or stop() is called. A non-zero since
// starts at that moment instead of the container's first line. stop()
// returns once the copy has ended, so nothing is written after it. Returns
// nil when the container does not exist (Node returns a nil stream on 404).
func (c *Client) StreamLogs(name string, since time.Time, stdout, stderr io.Writer) (stop func(), err error) {
	if !c.available {
		return nil, nil
	}
	opts := container.LogsOptions{ShowStdout: true, ShowStderr: true, Follow: true}
	if !since.IsZero() {
		opts.Since = fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond())
	}
	ctx, cancel := context.WithCancel(context.Background())
	rc, err := c.api.ContainerLogs(ctx, name, opts)
	if err != nil {
		cancel()
		if !client.IsErrNotFound(err) {
			c.log.Error("Failed to get logs for %s: %s", name, err.Error())
		}
		return nil, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer rc.Close()
		stdcopy.StdCopy(stdout, stderr, rc)
	}()
	return func() { cancel(); rc.Close(); <-done }, nil
}

// IsRunning reports the container's State.Running (false on any error;
// non-404 errors logged).
func (c *Client) IsRunning(name string) bool {
	if !c.available {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	data, err := c.api.ContainerInspect(ctx, name)
	if err != nil {
		if !client.IsErrNotFound(err) {
			c.log.Error("Failed to check if running %s: %s", name, err.Error())
		}
		return false
	}
	return data.State != nil && data.State.Running
}

// RunningNames returns the names of every running container in one daemon
// call. It exists for the app pulse, which used to inspect each app in turn:
// one bounded list costs the same for any number of apps, and an error means
// "unknown", which the caller must not read as "stopped".
func (c *Client) RunningNames() (map[string]bool, error) {
	if !c.available {
		return map[string]bool{}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	list, err := c.api.ContainerList(ctx, container.ListOptions{})
	if err != nil {
		return nil, err
	}
	// Without All the daemon lists what inspect reports as State.Running
	// (paused and restarting included), the same answer IsRunning gives.
	out := make(map[string]bool, len(list))
	for _, ct := range list {
		for _, name := range ct.Names {
			out[strings.TrimPrefix(name, "/")] = true
		}
	}
	return out, nil
}

// ContainerInfo is one row of List.
type ContainerInfo struct {
	ID      string   `json:"id"`
	Names   []string `json:"names"`
	Image   string   `json:"image"`
	State   string   `json:"state"`
	Status  string   `json:"status"`
	Created int64    `json:"created"`
	Ports   any      `json:"ports"`
}

// List returns all containers (running or not), Node's trimmed projection.
func (c *Client) List() []ContainerInfo {
	if !c.available {
		return nil
	}
	list, err := c.api.ContainerList(context.Background(), container.ListOptions{All: true})
	if err != nil {
		c.log.Error("Failed to list containers: %s", err.Error())
		return nil
	}
	out := make([]ContainerInfo, 0, len(list))
	for _, ct := range list {
		id := ct.ID
		if len(id) > 12 {
			id = id[:12]
		}
		out = append(out, ContainerInfo{
			ID: id, Names: ct.Names, Image: ct.Image, State: ct.State,
			Status: ct.Status, Created: ct.Created, Ports: ct.Ports,
		})
	}
	return out
}

// GetIP resolves the container's IP: DefaultNetwork first, then the first
// network with an address. ("", error) mirrors Node's null.
func (c *Client) GetIP(nameOrID string) (string, error) {
	ip, _, err := c.GetBackend(nameOrID, "")
	return ip, err
}

// GetBackend is GetIP plus the container's backend socket directory, read
// from the same inspect. The directory is the source of the mount at
// rundir.BackendMount when it sits directly under socketRoot, translated back
// to socketRoot; "" otherwise. It comes from the engine rather than the
// container's name because a Blue-Green rename keeps the mount it was
// created with.
func (c *Client) GetBackend(nameOrID, socketRoot string) (ip, socketDir string, err error) {
	if !c.available {
		return "", "", fmt.Errorf("docker not available")
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	data, err := c.api.ContainerInspect(ctx, nameOrID)
	if err != nil {
		if !client.IsErrNotFound(err) {
			c.log.Error("Failed to get IP for %s: %s", nameOrID, err.Error())
		}
		return "", "", err
	}
	if socketRoot != "" {
		for _, m := range data.Mounts {
			if name := c.socketDirName(m, socketRoot); name != "" {
				socketDir = filepath.Join(socketRoot, name)
				break
			}
		}
	}
	if data.NetworkSettings == nil {
		return "", "", fmt.Errorf("no network settings")
	}
	if n := data.NetworkSettings.Networks[DefaultNetwork]; n != nil && n.IPAddress != "" {
		return n.IPAddress, socketDir, nil
	}
	// Fallback: first network, in sorted name order for determinism (Node
	// takes JS object order).
	names := make([]string, 0, len(data.NetworkSettings.Networks))
	for name := range data.NetworkSettings.Networks {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if n := data.NetworkSettings.Networks[name]; n != nil && n.IPAddress != "" {
			return n.IPAddress, socketDir, nil
		}
	}
	return "", "", fmt.Errorf("no IP address")
}

// ProxySocketDirs names the directories that some container, running or not,
// mounts as its backend socket directory. It errs toward keeping: the list API
// reports a different Source than inspect on Docker Desktop (/host_mnt/...),
// so any mount at rundir.BackendMount counts by its base name, wherever it
// comes from.
func (c *Client) ProxySocketDirs() (map[string]bool, error) {
	if !c.available {
		return nil, fmt.Errorf("docker not available")
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	list, err := c.api.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	for _, ct := range list {
		for _, m := range ct.Mounts {
			if m.Destination == rundir.BackendMount {
				used[filepath.Base(filepath.Clean(m.Source))] = true
			}
		}
	}
	return used, nil
}

func (c *Client) socketDirName(m container.MountPoint, socketRoot string) string {
	if m.Destination != rundir.BackendMount {
		return ""
	}
	src := filepath.Clean(m.Source)
	if filepath.Dir(src) != filepath.Clean(c.ResolveHostPath(socketRoot)) {
		return ""
	}
	return filepath.Base(src)
}

// GetEnv returns the container's environment as a map (empty on errors).
func (c *Client) GetEnv(name string) map[string]string {
	env := map[string]string{}
	if !c.available {
		return env
	}
	data, err := c.api.ContainerInspect(context.Background(), name)
	if err != nil {
		if !client.IsErrNotFound(err) {
			c.log.Error("Failed to get Env for %s: %s", name, err.Error())
		}
		return env
	}
	if data.Config == nil {
		return env
	}
	for _, e := range data.Config.Env {
		key, val, _ := strings.Cut(e, "=")
		env[key] = val
	}
	return env
}

// GetImageExposedPorts returns the TCP ports of the image's EXPOSE metadata,
// the likeliest HTTP port first (empty on errors).
func (c *Client) GetImageExposedPorts(imageName string) []int {
	if !c.available {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	data, _, err := c.api.ImageInspectWithRaw(ctx, imageName)
	if err != nil {
		if !client.IsErrNotFound(err) {
			c.log.Error("Failed to inspect image %s: %s", imageName, err.Error())
		}
		return nil
	}
	if data.Config == nil {
		return nil
	}
	set := make(nat.PortSet, len(data.Config.ExposedPorts))
	for p := range data.Config.ExposedPorts {
		set[nat.Port(p)] = struct{}{}
	}
	return declaredPorts(set)
}

// Status is Container.getStatus's shape.
type Status struct {
	Running   bool           `json:"running"`
	Restarts  int            `json:"restarts"`
	StartTime string         `json:"startTime,omitempty"`
	Networks  []string       `json:"networks,omitempty"`
	GPU       *GPUAttachment `json:"gpu,omitempty"`
	// ImageID is the image the container was created from (sha256:<hex>),
	// read off the same inspect so List needs no second call to name it.
	ImageID string `json:"imageId,omitempty"`
	// Exists is true when the inspect answered, so Restarts is the engine's
	// count and not the zero value of a failed or 404 inspect. app.list
	// reports restarts only then: a placeholder 0 would read as "healthy".
	Exists bool `json:"-"`
	// ExitCode and OOMKilled describe the container's last exit, read off
	// the same inspect. Both are nil while the container runs normally or
	// when it never exited: the engine resets them to 0/false on every
	// start, so a running container's values say nothing about its past.
	// A container waiting out a restart-policy backoff (Restarting) still
	// carries the exit that put it there.
	ExitCode  *int  `json:"exitCode,omitempty"`
	OOMKilled *bool `json:"oomKilled,omitempty"`
}

// GPUAttachment is the accelerator a container actually holds, read back from
// the engine instead of from the app's request.
//
// The two genuinely differ. An optional reservation falls back to the CPU on
// a host that cannot serve it, and the fallback can happen at the engine's
// refusal rather than at ODAC's pre-flight, so the config alone can no longer
// answer "is this app using a GPU right now". Only the container can.
type GPUAttachment struct {
	// Vendor is inferred from the passthrough shape, which is unambiguous:
	// only NVIDIA uses DeviceRequests, and only ROCm carries /dev/kfd.
	Vendor string `json:"vendor"`
	// Nodes are the device paths the container holds, empty for NVIDIA
	// (whose runtime injects the devices itself). These are the paths as
	// passed, so Intel and ROCm report the /dev/dri directory rather than
	// the individual renderD* nodes the daemon expands it into.
	Nodes []string `json:"nodes,omitempty"`
	// Count is the NVIDIA device count, gpu.CountAll for every device.
	Count int `json:"count,omitempty"`
}

// gpuNodePaths is the set of device paths that mean "this is GPU passthrough"
// rather than an app-declared device. Derived from renderDeviceNodes so the
// reader and the writer can never drift apart.
var gpuNodePaths = func() map[string]bool {
	set := map[string]bool{}
	for _, nodes := range renderDeviceNodes {
		for _, node := range nodes {
			set[node] = true
		}
	}
	return set
}()

// gpuAttachment reads a container's GPU passthrough back out of its host
// config, nil when it has none. It runs off an inspect the caller already
// made: List calls GetStatus once per app, and a second round-trip per app
// to answer the same question would be a Docker call per row.
func gpuAttachment(hostConfig *container.HostConfig) *GPUAttachment {
	if hostConfig == nil {
		return nil
	}
	for _, request := range hostConfig.Resources.DeviceRequests {
		if strings.EqualFold(request.Driver, gpu.RuntimeNvidia) || requestsGPUCapability(request) {
			return &GPUAttachment{Vendor: gpu.VendorNvidia, Count: request.Count}
		}
	}

	var nodes []string
	for _, device := range hostConfig.Resources.Devices {
		if gpuNodePaths[device.PathOnHost] {
			nodes = append(nodes, device.PathOnHost)
		}
	}
	if len(nodes) == 0 {
		return nil
	}
	// /dev/kfd is the ROCm compute interface; Intel passthrough is DRM only.
	vendor := gpu.VendorIntel
	if slices.Contains(nodes, "/dev/kfd") {
		vendor = gpu.VendorAMD
	}
	return &GPUAttachment{Vendor: vendor, Nodes: nodes}
}

// requestsGPUCapability recognises a DeviceRequest that names no driver but
// asks for the "gpu" capability, the shape `docker run --gpus all` produces.
func requestsGPUCapability(request container.DeviceRequest) bool {
	for _, set := range request.Capabilities {
		if slices.Contains(set, "gpu") {
			return true
		}
	}
	return false
}

// GetStatus returns run state, restart count, start time, networks and the
// GPU the container actually holds (zero Status on errors).
func (c *Client) GetStatus(name string) Status {
	if !c.available {
		return Status{}
	}
	data, err := c.api.ContainerInspect(context.Background(), name)
	if err != nil {
		if !client.IsErrNotFound(err) {
			c.log.Error("Failed to get status for %s: %s", name, err.Error())
		}
		return Status{}
	}

	var networks []string
	joined := 0
	if data.NetworkSettings != nil {
		joined = len(data.NetworkSettings.Networks)
		for n := range data.NetworkSettings.Networks {
			// ODAC's own placement, never reported: the app's list is empty.
			if n != PrivateNetwork {
				networks = append(networks, n)
			}
		}
		sort.Strings(networks)
	}
	if joined == 0 && data.HostConfig != nil && data.HostConfig.NetworkMode != "" && string(data.HostConfig.NetworkMode) != PrivateNetwork {
		networks = []string{string(data.HostConfig.NetworkMode)}
	}

	st := Status{Exists: true, Restarts: data.RestartCount, Networks: networks, GPU: gpuAttachment(data.HostConfig)}
	if imageIDRe.MatchString(data.Image) {
		st.ImageID = data.Image
	}
	if data.State != nil {
		st.Running = data.State.Running
		st.StartTime = data.State.StartedAt
		st.ExitCode, st.OOMKilled = lastExit(data.State)
	}
	return st
}

// lastExit reads the container's last exit off its state, nil for both
// when there is none to report: a container that never finished (zero
// FinishedAt), or one running normally, whose code and OOM flag the engine
// reset to 0/false when it started. Restarting counts as exited, since the
// engine marks a container in a restart-policy backoff as Running too.
func lastExit(state *container.State) (*int, *bool) {
	if state.Running && !state.Restarting {
		return nil, nil
	}
	finished, err := time.Parse(time.RFC3339Nano, state.FinishedAt)
	if err != nil || finished.Year() <= 1 {
		return nil, nil
	}
	code, oom := state.ExitCode, state.OOMKilled
	return &code, &oom
}

// SetNetworksResult is Container.setNetworks's shape.
type SetNetworksResult struct {
	Success  bool
	Message  string
	Networks []string
}

// SetNetworks reconciles the container's networks with the desired list:
// missing target networks are created, new ones connected, extra ones
// disconnected; returns the final list. Connecting comes first so a failure
// part way never leaves the container on fewer networks than either list.
// An empty list means PrivateNetwork, which the returned list never names.
func (c *Client) SetNetworks(name string, networks []string) SetNetworksResult {
	if !c.available {
		return SetNetworksResult{Success: false, Message: "Docker is not available"}
	}
	ctx := context.Background()
	networks = withPrivateFallback(networks)

	fail := func(err error) SetNetworksResult {
		c.log.Error("Failed to set networks for %s: %s", name, err.Error())
		return SetNetworksResult{Success: false, Message: err.Error()}
	}

	data, err := c.api.ContainerInspect(ctx, name)
	if err != nil {
		return fail(err)
	}
	current := map[string]bool{}
	if data.NetworkSettings != nil {
		for n := range data.NetworkSettings.Networks {
			current[n] = true
		}
	}
	desired := map[string]bool{}
	for _, n := range networks {
		desired[n] = true
		if err := c.ensureNetwork(ctx, n); err != nil {
			return fail(err)
		}
	}

	for _, n := range networks {
		if !current[n] {
			c.log.Log("Connecting %s to network %s", name, n)
			if err := c.api.NetworkConnect(ctx, n, name, nil); err != nil {
				return fail(err)
			}
		}
	}
	currentSorted := make([]string, 0, len(current))
	for n := range current {
		currentSorted = append(currentSorted, n)
	}
	sort.Strings(currentSorted)
	for _, n := range currentSorted {
		if !desired[n] {
			c.log.Log("Disconnecting %s from network %s", name, n)
			if err := c.api.NetworkDisconnect(ctx, n, name, false); err != nil {
				return fail(err)
			}
		}
	}

	updated, err := c.api.ContainerInspect(ctx, name)
	if err != nil {
		return fail(err)
	}
	final := []string{}
	if updated.NetworkSettings != nil {
		for n := range updated.NetworkSettings.Networks {
			if n != PrivateNetwork {
				final = append(final, n)
			}
		}
		sort.Strings(final)
	}
	c.log.Log("Networks updated for %s: [%s]", name, strings.Join(final, ", "))
	return SetNetworksResult{Success: true, Networks: final}
}

// Stats is Container.getStats's shape (JSON keys match Node).
type Stats struct {
	CPUPercent float64 `json:"cpu_percent"`
	// Disk is absent when the engine reported no block I/O entries (no
	// blkio controller, Windows, nothing read yet): zeros would claim a
	// measurement that was never made.
	Disk   *DiskIO `json:"disk,omitempty"`
	Memory struct {
		Usage   uint64  `json:"usage"`
		Limit   uint64  `json:"limit"`
		Percent float64 `json:"percent"`
	} `json:"memory"`
	Network struct {
		RxBytes uint64 `json:"rx_bytes"`
		TxBytes uint64 `json:"tx_bytes"`
	} `json:"network"`
	Pids      uint64 `json:"pids"`
	Timestamp int64  `json:"timestamp"`
}

// DiskIO is a container's cumulative block I/O, in bytes since the
// container started. Counters, not rates: the Cloud keeps the previous
// sample and derives the rate itself, so a missed or late app.stats never
// distorts one.
type DiskIO struct {
	Read  uint64 `json:"read"`
	Write uint64 `json:"write"`
}

const (
	// cpuSampleGap is how far apart the two reads of a container without a
	// usable baseline are.
	cpuSampleGap = 250 * time.Millisecond
	// cpuSampleMin is the shortest span worth a percentage: the counters move
	// in 10 ms steps. A call sooner than that repeats the last answer.
	cpuSampleMin = 100 * time.Millisecond
	// cpuSampleMax is the age past which a baseline would answer with an
	// average of the gap (an agent that was offline) instead of the load now.
	cpuSampleMax = 5 * time.Minute
)

// cpuSample is one read of a container's cumulative CPU counters.
type cpuSample struct {
	id      string
	at      time.Time
	cpu     container.CPUStats
	percent float64
}

// GetStats returns current CPU/memory/network stats (nil on errors). CPU is
// the load since the previous call for the same container: the engine fills
// precpu_stats only when it is asked to wait a second or two per container,
// which app.stats, sent every second to an open panel, cannot afford.
func (c *Client) GetStats(name string, nowMs int64) *Stats {
	if !c.available {
		return nil
	}
	raw := c.readStats(name)
	if raw == nil {
		return nil
	}
	// Engines older than API 1.41 ignore one-shot and send both reads.
	if raw.PreCPUStats.SystemUsage > 0 {
		return computeStats(raw, nowMs)
	}

	now := time.Now()
	c.mu.Lock()
	last, ok := c.cpuSamples[name]
	c.mu.Unlock()
	age := now.Sub(last.at)
	if ok && last.id == raw.ID && age < cpuSampleMin {
		s := computeStats(raw, nowMs)
		s.CPUPercent = last.percent
		return s
	}
	// A counter that went back means the container was restarted.
	if !ok || last.id != raw.ID || age > cpuSampleMax ||
		raw.CPUStats.CPUUsage.TotalUsage < last.cpu.CPUUsage.TotalUsage {
		last.cpu = raw.CPUStats
		time.Sleep(cpuSampleGap)
		if raw = c.readStats(name); raw == nil {
			return nil
		}
		now = time.Now()
	}
	raw.PreCPUStats = last.cpu
	s := computeStats(raw, nowMs)
	c.mu.Lock()
	c.cpuSamples[name] = cpuSample{id: raw.ID, at: now, cpu: raw.CPUStats, percent: s.CPUPercent}
	c.mu.Unlock()
	return s
}

// readStats reads a container's counters once (nil on errors).
func (c *Client) readStats(name string) *container.StatsResponse {
	resp, err := c.api.ContainerStatsOneShot(context.Background(), name)
	if err != nil {
		if !client.IsErrNotFound(err) {
			c.log.Error("Failed to get stats for %s: %s", name, err.Error())
		} else {
			c.mu.Lock()
			delete(c.cpuSamples, name)
			c.mu.Unlock()
		}
		return nil
	}
	defer resp.Body.Close()

	var raw container.StatsResponse
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		c.log.Error("Failed to get stats for %s: %s", name, err.Error())
		return nil
	}
	return &raw
}

// computeStats ports the stats math so it is testable without a daemon.
func computeStats(raw *container.StatsResponse, nowMs int64) *Stats {
	s := &Stats{Timestamp: nowMs}

	cpuDelta := float64(raw.CPUStats.CPUUsage.TotalUsage) - float64(raw.PreCPUStats.CPUUsage.TotalUsage)
	systemDelta := float64(raw.CPUStats.SystemUsage) - float64(raw.PreCPUStats.SystemUsage)
	onlineCPUs := float64(raw.CPUStats.OnlineCPUs)
	if onlineCPUs == 0 {
		onlineCPUs = float64(len(raw.CPUStats.CPUUsage.PercpuUsage))
	}
	if onlineCPUs == 0 {
		onlineCPUs = 1
	}
	if systemDelta > 0 && cpuDelta > 0 {
		s.CPUPercent = round2(cpuDelta / systemDelta * onlineCPUs * 100)
	}

	s.Memory.Usage = raw.MemoryStats.Usage
	s.Memory.Limit = raw.MemoryStats.Limit
	if s.Memory.Limit > 0 {
		s.Memory.Percent = round2(float64(s.Memory.Usage) / float64(s.Memory.Limit) * 100)
	}

	for _, n := range raw.Networks {
		s.Network.RxBytes += n.RxBytes
		s.Network.TxBytes += n.TxBytes
	}
	s.Pids = raw.PidsStats.Current
	s.Disk = blkioBytes(raw.BlkioStats.IoServiceBytesRecursive)
	return s
}

// blkioBytes sums the read and write bytes of every device. cgroup v1
// reports the ops as "Read"/"Write" and cgroup v2 (the engine translates
// io.stat into the same field) as "read"/"write"; the other ops ("Sync",
// "Async", "Total", "Discard") would count the same bytes twice. nil when
// the engine sent no read or write entry.
func blkioBytes(entries []container.BlkioStatEntry) *DiskIO {
	var out DiskIO
	seen := false
	for _, e := range entries {
		switch {
		case strings.EqualFold(e.Op, "read"):
			out.Read += e.Value
			seen = true
		case strings.EqualFold(e.Op, "write"):
			out.Write += e.Value
			seen = true
		}
	}
	if !seen {
		return nil
	}
	return &out
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

// jsString renders a decoded-JSON scalar the way JS string interpolation
// would (numbers without a trailing ".0").
func jsString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x))
		}
		return fmt.Sprintf("%v", x)
	case int:
		return fmt.Sprintf("%d", x)
	case nil:
		return ""
	}
	return fmt.Sprintf("%v", v)
}
