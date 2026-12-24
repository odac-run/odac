package docker

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/docker/docker/client"
)

// These run against a real engine and pull small public images. Off unless
// ODAC_DOCKER_TESTS=1.
func realClient(t *testing.T) *Client {
	t.Helper()
	if os.Getenv("ODAC_DOCKER_TESTS") != "1" {
		t.Skip("set ODAC_DOCKER_TESTS=1 to run against a real Docker engine")
	}
	c, err := Connect(Options{LogsRoot: t.TempDir()})
	if err != nil || !c.Available() {
		t.Fatalf("no engine: %v", err)
	}
	return c
}

func buildTestImage(t *testing.T, tag, dockerfile string) {
	t.Helper()
	cmd := exec.Command("docker", "build", "-q", "-t", tag, "-")
	cmd.Stdin = strings.NewReader(dockerfile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", tag, err, out)
	}
	t.Cleanup(func() { exec.Command("docker", "rmi", "-f", tag).Run() })
}

func TestDockerInstallImage(t *testing.T) {
	c := realClient(t)
	missing := func(ref string) {
		t.Helper()
		if _, err := c.inspectForInstall(ref); !client.IsErrNotFound(err) {
			t.Errorf("%s stayed on the server: %v", ref, err)
		}
	}

	if _, err := c.InstallImage("busybox:1.37", InstallOptions{Fresh: true}); err != nil {
		t.Fatalf("busybox: %v", errorsText(err))
	}

	_, err := c.InstallImage("busybox:no-such-tag-odac", InstallOptions{Fresh: true})
	if got := reasonOf(t, err); got != ImageNotFound {
		t.Errorf("missing tag: %s (%s)", got, errorsText(err))
	}
	_, err = c.InstallImage("ghcr.io/odac-run/no-such-image-odac:latest", InstallOptions{Fresh: true})
	if got := reasonOf(t, err); got != ImageNotFound {
		t.Errorf("missing repository: %s (%s)", got, errorsText(err))
	}

	other := "amd64/busybox:1.36.0"
	if runtime.GOARCH == "amd64" {
		other = "arm64v8/busybox:1.36.0"
	}
	_, err = c.InstallImage(other, InstallOptions{Fresh: true})
	if got := reasonOf(t, err); got != ImagePlatform {
		t.Errorf("other platform: %s (%s)", got, errorsText(err))
	}
	missing(other)
}

func TestDockerInstallRefusesOversizedMetadata(t *testing.T) {
	c := realClient(t)
	const tag = "odac-install-test-labels:1"
	var b strings.Builder
	b.WriteString("FROM busybox:1.37\n")
	for i := range 40 {
		b.WriteString("LABEL l" + string(rune('a'+i%26)) + strings.Repeat("x", i) + "=" + strings.Repeat("y", 40<<10) + "\n")
	}
	buildTestImage(t, tag, b.String())
	_, err := c.InstallImage(tag, InstallOptions{})
	if got := reasonOf(t, err); got != ImageTooLarge {
		t.Fatalf("reason = %s", got)
	}
}

func TestDockerSeedVolumes(t *testing.T) {
	c := realClient(t)
	const tag = "odac-install-test-seed:1"
	buildTestImage(t, tag, "FROM busybox:1.37\n"+
		"RUN mkdir -p /data /empty && echo shipped > /data/f && chown -R 1000:1000 /data\n"+
		"VOLUME /data /empty /proc/x\n"+
		"ENTRYPOINT [\"/bin/false\"]\n")
	info, err := c.InstallImage(tag, InstallOptions{})
	if err != nil || strings.Join(info.Volumes, " ") != "/data /empty" || info.RefusedVolumes != 1 {
		t.Fatalf("info = %+v, %v", info, err)
	}
	dir := t.TempDir()
	mounts := []Mount{{filepath.Join(dir, "a"), "/data"}, {filepath.Join(dir, "b"), "/empty"}}
	for _, m := range mounts {
		if err := os.Mkdir(m.Host, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // the second finds the directory filled and leaves it alone
		if err := c.SeedVolumes("install-test", tag, mounts); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "a", "f"))
		if err != nil || strings.TrimSpace(string(got)) != "shipped" && strings.TrimSpace(string(got)) != "changed" {
			t.Fatalf("seeded file: %q, %v", got, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a", "f"), []byte("changed"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "a", "f")); string(got) != "changed" {
		t.Fatalf("data was overwritten: %q", got)
	}
	for _, list := range [][]string{{"ps", "-aq", "-f", "name=odac_seed_install-test"}, {"volume", "ls", "-q", "-f", "name=odac_seed_install-test"}} {
		if out, err := exec.Command("docker", list...).Output(); err != nil || len(out) != 0 {
			t.Errorf("left behind: %q, %v", out, err)
		}
	}
}

func errorsText(err error) string {
	if refusal, ok := err.(*ImageError); ok && refusal.Err != nil {
		return refusal.Err.Error()
	}
	if err == nil {
		return ""
	}
	return err.Error()
}
