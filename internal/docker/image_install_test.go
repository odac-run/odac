package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/image"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
)

const installDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func reasonOf(t *testing.T, err error) string {
	t.Helper()
	var refusal *ImageError
	if !errors.As(err, &refusal) {
		t.Fatalf("err = %v, want an ImageError", err)
	}
	return refusal.Reason
}

func TestInstallImageLocalCopy(t *testing.T) {
	pulled := image.InspectResponse{ID: "sha256:aa", RepoDigests: []string{"nginx@" + installDigest}}
	built := image.InspectResponse{ID: "sha256:bb"}
	for _, tc := range []struct {
		name  string
		local image.InspectResponse
		opts  InstallOptions
		pulls int
		fail  string
	}{
		{"known to the registry", pulled, InstallOptions{Fresh: true}, 0, ""},
		{"local build is replaced", built, InstallOptions{Fresh: true}, 1, ""},
		{"local build another app runs", built, InstallOptions{Fresh: true, Shared: true}, 0, ImageInvalid},
		{"restart keeps any copy", built, InstallOptions{}, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAPI()
			c := newTestClient(t, f)
			f.images["nginx:latest"] = tc.local
			_, err := c.InstallImage("nginx:latest", tc.opts)
			if tc.fail != "" {
				if got := reasonOf(t, err); got != tc.fail {
					t.Fatalf("reason = %s", got)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if len(f.pulled) != tc.pulls {
				t.Fatalf("pulled = %v", f.pulled)
			}
		})
	}
}

func TestInstallImagePullErrors(t *testing.T) {
	for msg, want := range map[string]string{
		"toomanyrequests: You have reached your pull rate limit":                                    ImageRateLimited,
		"pull access denied for x, repository does not exist or may require 'docker login'":         ImageNotFound,
		"manifest for nginx:nope not found: manifest unknown":                                       ImageNotFound,
		"error from registry: denied\\ndenied":                                                      ImageNotFound,
		"no matching manifest for linux/arm64/v8 in the manifest list entries":                      ImagePlatform,
		"write /var/lib/docker/tmp/x: no space left on device":                                      ImageDisk,
		"Get \\\"https://registry-1.docker.io/v2/\\\": dial tcp: lookup: temporary failure in name": ImageRegistry,
	} {
		f := newFakeAPI()
		c := newTestClient(t, f)
		f.pullBodies = map[string]string{"x:1": `{"error":"` + msg + `"}` + "\n"}
		var log strings.Builder
		_, err := c.InstallImage("x:1", InstallOptions{Fresh: true, Log: &log})
		if got := reasonOf(t, err); got != want {
			t.Errorf("%s: reason = %s, want %s", msg, got, want)
		}
		if strings.Contains(err.Error(), "denied") || !strings.Contains(log.String(), "Failed to pull") {
			t.Errorf("%s: the engine's text belongs in the build log only: %v / %s", msg, err, log.String())
		}
	}
}

func TestInstallImageRefusesPlatformAndDiscards(t *testing.T) {
	f := newFakeAPI()
	c := newTestClient(t, f)
	f.info.Architecture = "aarch64"
	f.images["x:1"] = image.InspectResponse{ID: "sha256:old", Architecture: "amd64"}
	_, err := c.InstallImage("x:1", InstallOptions{Fresh: true})
	if got := reasonOf(t, err); got != ImagePlatform {
		t.Fatalf("reason = %s", got)
	}
	// The name goes back to the image it had before the pull.
	if !reflect.DeepEqual(f.tagged, [][2]string{{"sha256:old", "x:1"}}) || len(f.removedImages) != 0 {
		t.Fatalf("tagged = %v, removed = %v", f.tagged, f.removedImages)
	}
}

// inspectAfterPull answers inspects of a pulled image with an error.
type inspectAfterPull struct {
	*fakeAPI
	err error
}

func (f inspectAfterPull) ImageInspectWithRaw(ctx context.Context, ref string) (image.InspectResponse, []byte, error) {
	if data, raw, err := f.fakeAPI.ImageInspectWithRaw(ctx, ref); err != nil {
		return data, raw, err
	}
	return image.InspectResponse{}, nil, f.err
}

func TestInstallImageRemovesOversizedMetadata(t *testing.T) {
	f := newFakeAPI()
	c := New(inspectAfterPull{f, fmt.Errorf("read: %w", errImageInspectTooLarge)}, Options{LogsRoot: t.TempDir()})
	_, err := c.InstallImage("x:1", InstallOptions{Fresh: true})
	if got := reasonOf(t, err); got != ImageTooLarge {
		t.Fatalf("reason = %s", got)
	}
	if !reflect.DeepEqual(f.removedImages, []string{"x:1"}) {
		t.Fatalf("removed = %v", f.removedImages)
	}
}

// hangingPull never ends a pull before its context does.
type hangingPull struct{ *fakeAPI }

func (f hangingPull) ImagePull(ctx context.Context, _ string, _ image.PullOptions) (io.ReadCloser, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestInstallImageCancelled(t *testing.T) {
	old := pullWatchInterval
	pullWatchInterval = time.Millisecond
	defer func() { pullWatchInterval = old }()
	c := New(hangingPull{newFakeAPI()}, Options{LogsRoot: t.TempDir()})
	_, err := c.InstallImage("x:1", InstallOptions{Fresh: true, Cancelled: func() bool { return true }})
	if !errors.Is(err, errPullCancelled) {
		t.Fatalf("err = %v", err)
	}
}

func TestDeclaredVolumes(t *testing.T) {
	set := func(paths ...string) map[string]struct{} {
		out := map[string]struct{}{}
		for _, p := range paths {
			out[p] = struct{}{}
		}
		return out
	}
	got, refused := declaredVolumes(set("/var/lib/app", "/data/", "/data/logs", "/data-x", "/etc/nginx"))
	if want := []string{"/data", "/data-x", "/etc/nginx", "/var/lib/app"}; !reflect.DeepEqual(got, want) || refused != 1 {
		t.Fatalf("accepted = %v, refused = %d", got, refused)
	}
	for _, bad := range []string{
		"", "/", "data", "//data", "/a//b", "/a/../b", "/./a", "/a:/b", "/a:ro", "/a b", "/a\nb", "/a$b", "/é",
		"/proc", "/proc/1", "/sys/fs", "/dev/shm", "/run", "/var/run/docker.sock", "/etc", "/etc/hosts", "/usr", "/odac", "/odac-proxy/x",
		"/" + strings.Repeat("a", 300),
	} {
		if got, refused := declaredVolumes(set(bad)); len(got) != 0 || refused != 1 {
			t.Errorf("%q accepted as %v", bad, got)
		}
	}
	many := map[string]struct{}{}
	for i := range 1000 {
		many[fmt.Sprintf("/v%04d", i)] = struct{}{}
	}
	if got, refused := declaredVolumes(many); len(got) != maxImageVolumes || refused != 1000-maxImageVolumes {
		t.Fatalf("accepted %d, refused %d", len(got), refused)
	}
}

func TestExposedPortsAreCapped(t *testing.T) {
	f := newFakeAPI()
	c := newTestClient(t, f)
	cfg := &dockerspec.DockerOCIImageConfig{}
	cfg.ExposedPorts = map[string]struct{}{}
	for p := 1; p <= 5000; p++ {
		cfg.ExposedPorts[fmt.Sprintf("%d/tcp", p)] = struct{}{}
	}
	f.images["img"] = image.InspectResponse{Config: cfg}
	got := c.GetImageExposedPorts("img")
	if len(got) != maxImagePorts || got[0] != 80 {
		t.Fatalf("ports = %v", got)
	}
}

func TestSeedVolumes(t *testing.T) {
	f := newFakeAPI()
	c := New(f, Options{HostRoot: "/srv/odac", LogsRoot: t.TempDir()})
	if err := c.SeedVolumes("web", "img:1", []Mount{{Host: "/app/apps/web/data-1", Container: "/data"}}); err != nil {
		t.Fatal(err)
	}
	if len(f.volumes) != 1 || f.volumes[0].DriverOpts["device"] != "/srv/odac/apps/web/data-1" {
		t.Fatalf("volumes = %+v", f.volumes)
	}
	if len(f.created) != 1 || len(f.started) != 0 {
		t.Fatalf("created %d, started %v: the image must never run", len(f.created), f.started)
	}
	if len(f.removed) == 0 || len(f.removedVolumes) == 0 {
		t.Fatalf("left behind: removed %v, volumes %v", f.removed, f.removedVolumes)
	}
}

func TestBoundedInspectReply(t *testing.T) {
	size := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, strings.Repeat("x", size))
	}))
	defer srv.Close()
	hc := &http.Client{Transport: boundedTransport{next: http.DefaultTransport, limit: 100}}
	for n, tooLarge := range map[int]bool{0: false, 99: false, 100: false, 101: true, 100000: true} {
		size = n
		resp, err := hc.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if errors.Is(err, errImageInspectTooLarge) != tooLarge || len(got) != min(n, 100) {
			t.Errorf("%d bytes: read %d, %v", n, len(got), err)
		}
	}
}

// The bounded client is what a real connection uses, and only for images.
func TestEngineAPIBoundsImageInspect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/_ping") {
			w.Header().Set("Api-Version", "1.47")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"Id":"%s"}`, strings.Repeat("x", 2*maxImageInspect))
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_CERT_PATH", "")
	api, err := newEngineAPI()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := api.ImageInspectWithRaw(context.Background(), "x"); !errors.Is(err, errImageInspectTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

func TestExecOutputIsBounded(t *testing.T) {
	b := &execBuffer{limit: 4}
	if n, err := b.Write([]byte("abcdef")); n != 4 || !errors.Is(err, errExecOutput) || b.String() != "abcd" {
		t.Fatalf("n = %d, err = %v, kept %q", n, err, b.String())
	}
}
