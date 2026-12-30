package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/docker/go-connections/nat"
)

// The closed reasons an image is refused for. They are a wire contract: the
// callers show their own text for each and never the engine's.
const (
	ImageInvalid     = "invalid_image"
	ImageRegistry    = "registry"
	ImageNotFound    = "not_found"
	ImageRateLimited = "rate_limited"
	ImagePlatform    = "platform"
	ImageTooLarge    = "too_large"
	ImageDisk        = "disk"
	ImageTimeout     = "timeout"
)

// ImageError is a refusal with its closed reason. Err is the engine's text,
// which can quote the registry: for the app's build log only.
type ImageError struct {
	Reason string
	Err    error
}

func (e *ImageError) Error() string { return "image refused: " + e.Reason }
func (e *ImageError) Unwrap() error { return e.Err }

const (
	// installPullTimeout bounds one pull. A multi-gigabyte image on a slow
	// line needs hours; a registry that drips bytes must still end.
	installPullTimeout = 6 * time.Hour
	// A pull starts with at least pullDiskStart free on the engine's disk
	// and is cancelled below pullDiskFloor: layers are compressed, so
	// nothing announced before the pull says how large they unpack.
	pullDiskStart = 1 << 30
	pullDiskFloor = 512 << 20

	imageInspectTimeout = 15 * time.Second
	discardTimeout      = time.Minute
	seedTimeout         = 10 * time.Minute

	maxImagePorts   = 32
	maxImageVolumes = 16
)

// pullWatchInterval is how often a running pull looks at the disk and asks
// whether it is still wanted. A variable for the tests.
var pullWatchInterval = 2 * time.Second

// pullStallTimeout is how long a pull may report nothing. The engine is silent
// while it verifies and commits a large layer, which a slow disk takes minutes
// for. A variable for the tests.
var pullStallTimeout = 15 * time.Minute

var (
	errPullTimeout   = errors.New("the pull took too long")
	errPullStalled   = errors.New("the pull stopped making progress")
	errPullDisk      = errors.New("the disk is nearly full")
	errPullCancelled = errors.New("the operation was cancelled")
)

// InstallOptions says how InstallImage treats a local copy.
type InstallOptions struct {
	// Fresh is a new app's first start: a local image only counts when the
	// engine knows it by a digest of the reference's own repository. Without
	// it any local copy is used, since a restart must not change an image.
	Fresh bool
	// Shared is true when another app runs the same reference. A pull would
	// move the tag under it, so a local copy Fresh does not accept is then
	// a refusal.
	Shared bool
	// Log receives progress and the engine's own error text; may be nil.
	Log io.Writer
	// Cancelled ends a pull nobody wants any more; may be nil.
	Cancelled func() bool
}

// InstalledImage is what an install needs of an accepted image's metadata.
type InstalledImage struct {
	// Volumes are the declared paths that are safe to mount, sorted.
	Volumes []string
	// RefusedVolumes counts the declared paths left out.
	RefusedVolumes int
	// Size is the image's size in bytes, the most its volumes can hold.
	Size int64
}

// InstallImage makes ref available locally and checks it before a container
// may exist: the image is one nobody vetted, its metadata is bounded here,
// and every later container list repeats its labels. A refused image that
// this call downloaded is removed again. A refusal is an *ImageError.
func (c *Client) InstallImage(ref string, opts InstallOptions) (InstalledImage, error) {
	if !c.available {
		return InstalledImage{}, errUnavailable
	}
	note := func(format string, args ...any) {
		if opts.Log != nil {
			fmt.Fprintf(opts.Log, format+"\n", args...)
		}
	}

	data, err := c.inspectForInstall(ref)
	previous := ""
	switch {
	case err == nil && (!opts.Fresh || matchRepoDigest(data.RepoDigests, ref) != ""):
		note("Image %s already exists locally.", ref)
		return c.acceptImage(data)
	case err == nil && opts.Shared:
		return InstalledImage{}, &ImageError{Reason: ImageInvalid, Err: errors.New("a local image of this name is used by another app")}
	case err == nil:
		previous = data.ID
	case !client.IsErrNotFound(err):
		return InstalledImage{}, err
	}

	c.log.Log("Pulling image %s...", ref)
	note("Pulling image %s...", ref)
	if err := c.boundedPull(ref, opts); err != nil {
		reason := "cancelled"
		var refusal *ImageError
		if errors.As(err, &refusal) {
			reason = refusal.Reason
		}
		c.log.Error("Failed to pull image %s: %s", ref, reason)
		if cause := errors.Unwrap(err); cause != nil {
			note("Failed to pull image %s: %s", ref, logLine(cause.Error()))
		}
		return InstalledImage{}, err
	}

	data, err = c.inspectForInstall(ref)
	var info InstalledImage
	if err == nil {
		info, err = c.acceptImage(data)
	}
	if err != nil {
		c.log.Error("Image %s was refused after its pull: %s", ref, logLine(err.Error()))
		c.discardPulled(ref, previous)
		return InstalledImage{}, err
	}
	note("Image %s pulled successfully.", ref)
	c.log.Log("Image %s pulled successfully.", ref)
	return info, nil
}

func (c *Client) inspectForInstall(ref string) (image.InspectResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), imageInspectTimeout)
	defer cancel()
	data, _, err := c.api.ImageInspectWithRaw(ctx, ref)
	if errors.Is(err, errImageInspectTooLarge) {
		return data, &ImageError{Reason: ImageTooLarge, Err: err}
	}
	return data, err
}

// acceptImage checks an image's platform and reads what an install uses.
func (c *Client) acceptImage(data image.InspectResponse) (InstalledImage, error) {
	if err := c.checkPlatform(data); err != nil {
		return InstalledImage{}, err
	}
	info := InstalledImage{Size: data.Size}
	if data.Config != nil {
		info.Volumes, info.RefusedVolumes = declaredVolumes(data.Config.Volumes)
	}
	return info, nil
}

// checkPlatform refuses an image built for another CPU: a single-platform
// image is pulled whatever the host is, and only fails once it runs. What
// either side does not say is no mismatch.
func (c *Client) checkPlatform(data image.InspectResponse) error {
	if data.Os != "" && data.Os != "linux" {
		return &ImageError{Reason: ImagePlatform, Err: errors.New("the image is not a Linux image")}
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	info, err := c.api.Info(ctx)
	if err != nil {
		return nil
	}
	host, want := normalizeArch(info.Architecture), normalizeArch(data.Architecture)
	if host == "" || want == "" || host == want || (host == "amd64" && want == "386") {
		return nil
	}
	return &ImageError{Reason: ImagePlatform, Err: errors.New("the image is built for another CPU architecture")}
}

// normalizeArch maps the kernel's machine names, which the engine reports
// for the host, to the names images carry; "" is unknown.
func normalizeArch(arch string) string {
	switch arch {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	case "i386", "i486", "i586", "i686", "386":
		return "386"
	case "arm", "armhf", "armv5l", "armv6l", "armv7l", "armv8l":
		return "arm"
	case "ppc64le", "s390x", "riscv64", "loong64", "mips64le":
		return arch
	}
	return ""
}

// boundedPull pulls within a time and disk budget. No credentials are sent.
func (c *Client) boundedPull(ref string, opts InstallOptions) error {
	low := func(limit uint64) bool {
		free, _, ok := c.DataRootSpace()
		return ok && free < limit
	}
	if low(pullDiskStart) {
		return &ImageError{Reason: ImageDisk, Err: errPullDisk}
	}

	timed, stopTimer := context.WithTimeoutCause(context.Background(), installPullTimeout, errPullTimeout)
	defer stopTimer()
	ctx, cancel := context.WithCancelCause(timed)
	defer cancel(nil)

	tick := time.NewTicker(pullWatchInterval)
	go func() {
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if opts.Cancelled != nil && opts.Cancelled() {
					cancel(errPullCancelled)
				} else if low(pullDiskFloor) {
					cancel(errPullDisk)
				}
			}
		}
	}()

	err := c.pull(ctx, ref, opts.Log)
	if err == nil {
		return nil
	}
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errPullCancelled):
		return errPullCancelled
	case errors.Is(cause, errPullDisk):
		return &ImageError{Reason: ImageDisk, Err: cause}
	case errors.Is(cause, errPullTimeout):
		return &ImageError{Reason: ImageTimeout, Err: cause}
	}
	if errors.Is(err, errPullStalled) {
		return &ImageError{Reason: ImageTimeout, Err: err}
	}
	return &ImageError{Reason: pullReason(err), Err: err}
}

// pullReason sorts the engine's error text into the closed reasons. The
// engine has no codes for these. A registry answers "denied" for a private
// repository and for one that does not exist alike, so both are not_found.
func pullReason(err error) string {
	msg := strings.ToLower(err.Error())
	has := func(parts ...string) bool {
		return slices.ContainsFunc(parts, func(p string) bool { return strings.Contains(msg, p) })
	}
	switch {
	case has("toomanyrequests", "too many requests", "rate limit"):
		return ImageRateLimited
	case has("no space left on device"):
		return ImageDisk
	case has("no matching manifest", "does not match the specified platform", "no match for platform"):
		return ImagePlatform
	case has("not found", "manifest unknown", "name unknown", "denied", "unauthorized", "403 forbidden", "does not exist"):
		return ImageNotFound
	}
	return ImageRegistry
}

// discardPulled undoes a refused pull: the tag goes back to the image it
// named before, or goes away. Never forced, so an image a container came to
// use meanwhile stays.
func (c *Client) discardPulled(ref, previous string) {
	ctx, cancel := context.WithTimeout(context.Background(), discardTimeout)
	defer cancel()
	var err error
	if previous != "" {
		err = c.api.ImageTag(ctx, previous, ref)
	} else {
		_, err = c.api.ImageRemove(ctx, ref, image.RemoveOptions{PruneChildren: true})
	}
	if err != nil && !client.IsErrNotFound(err) {
		c.log.Error("Failed to discard image %s: %s", ref, logLine(err.Error()))
	}
}

// logLine makes foreign text safe to write as one log line.
func logLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 500 {
		s = string(r[:500]) + "..."
	}
	return s
}

// httpPortOrder is the order known HTTP ports are preferred in. 443 is last:
// a plain request to it is answered, but with an error.
var httpPortOrder = []int{80, 8080, 3000, 5000, 8000, 443}

// declaredPorts returns the TCP ports of an EXPOSE set, known HTTP ports
// first, then ascending, at most maxImagePorts.
func declaredPorts(set nat.PortSet) []int {
	seen := map[int]bool{}
	var out []int
	for p := range set {
		num, proto, _ := strings.Cut(string(p), "/")
		n, err := strconv.Atoi(num)
		if err != nil || n < 1 || n > 65535 || (proto != "" && proto != "tcp") || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	rank := func(p int) int {
		if i := slices.Index(httpPortOrder, p); i >= 0 {
			return i
		}
		return len(httpPortOrder) + p
	}
	slices.SortFunc(out, func(a, b int) int { return rank(a) - rank(b) })
	return out[:min(len(out), maxImagePorts)]
}

var volumePathRE = regexp.MustCompile(`^(?:/[A-Za-z0-9._-]+)+$`)

// reservedVolumeTrees may not be mounted over at or below; reservedVolumes
// only themselves. The first are the kernel's, the engine's and ODAC's own
// mounts, the second are what the image cannot run without.
var (
	reservedVolumeTrees = []string{"/proc", "/sys", "/dev", "/run", "/var/run", "/odac", "/odac-proxy"}
	reservedVolumes     = []string{"/etc", "/etc/hosts", "/etc/hostname", "/etc/resolv.conf", "/usr", "/bin", "/sbin", "/lib", "/lib64", "/boot", "/var"}
)

// declaredVolumes returns the paths of a VOLUME set that are safe to mount
// and how many were left out: over the limit, reserved, inside another one,
// or anything but a clean absolute path of plain characters. A `:` would
// change what the bind string means.
func declaredVolumes(set map[string]struct{}) (accepted []string, refused int) {
	paths := make([]string, 0, len(set))
	for p := range set {
		// The engine cleans these itself, so `/data/` is `/data`.
		paths = append(paths, strings.TrimSuffix(p, "/"))
	}
	sort.Strings(paths)
	for _, p := range paths {
		if slices.Contains(accepted, p) {
			continue
		}
		if len(accepted) >= maxImageVolumes || !mountableVolume(p) ||
			slices.ContainsFunc(accepted, func(outer string) bool { return strings.HasPrefix(p, outer+"/") }) {
			refused++
			continue
		}
		accepted = append(accepted, p)
	}
	return accepted, refused
}

func mountableVolume(p string) bool {
	if len(p) > 255 || !volumePathRE.MatchString(p) || path.Clean(p) != p || slices.Contains(reservedVolumes, p) {
		return false
	}
	return !slices.ContainsFunc(reservedVolumeTrees, func(tree string) bool {
		return p == tree || strings.HasPrefix(p, tree+"/")
	})
}

// SeedVolumes fills new host directories with what the image ships at their
// mount paths, which a bind mount would hide. The engine does the copy: it
// fills an empty volume when a container is created, so the directories are
// given to it as volumes of a container that is never started. No code of
// the image runs, and ODAC opens none of its files. A directory that already
// holds something is left alone by the engine. Removing such a volume leaves
// the directory.
func (c *Client) SeedVolumes(app, ref string, mounts []Mount) error {
	if !c.available {
		return errUnavailable
	}
	// An app name has no underscore, so this never names an app's container.
	helper := "odac_seed_" + app
	volumeName := func(i int) string { return helper + "_" + strconv.Itoa(i) }
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), discardTimeout)
		defer cancel()
		// RemoveVolumes covers the anonymous ones of refused paths.
		if err := c.api.ContainerRemove(ctx, helper, container.RemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !client.IsErrNotFound(err) {
			c.log.Error("Failed to remove container %s: %s", helper, logLine(err.Error()))
		}
		for i := range mounts {
			if err := c.api.VolumeRemove(ctx, volumeName(i), true); err != nil && !client.IsErrNotFound(err) {
				c.log.Error("Failed to remove volume %s: %s", volumeName(i), logLine(err.Error()))
			}
		}
	}
	cleanup() // what a crash left behind
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), seedTimeout)
	defer cancel()
	binds := make([]string, 0, len(mounts))
	for i, m := range mounts {
		if _, err := c.api.VolumeCreate(ctx, volume.CreateOptions{
			Name:       volumeName(i),
			Driver:     "local",
			DriverOpts: map[string]string{"type": "none", "o": "bind", "device": c.ResolveHostPath(m.Host)},
		}); err != nil {
			return err
		}
		binds = append(binds, volumeName(i)+":"+m.Container)
	}
	_, err := c.api.ContainerCreate(ctx,
		// A command only so that an image without one is accepted.
		&container.Config{Image: ref, Cmd: []string{"true"}},
		&container.HostConfig{Binds: binds, NetworkMode: "none"},
		nil, nil, helper)
	return err
}
