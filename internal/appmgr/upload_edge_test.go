package appmgr

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"odac/internal/api"
	"odac/internal/source"
)

// edgeBinEnv names a built odac-tunnel (odac.cc, ./cmd/odac-tunnel). The test
// below sends real archives through it to a real Docker daemon:
//
//	(cd ../odac.cc && go build -o /tmp/odac-tunnel ./cmd/odac-tunnel)
//	docker pull alpine:3.22
//	ODAC_DOCKER_TESTS=1 ODAC_EDGE_BIN=/tmp/odac-tunnel go test -v -timeout 15m ./internal/appmgr/ -run TestDockerUploadThroughEdge
const edgeBinEnv = "ODAC_EDGE_BIN"

// roomyDocker is a real engine whose disk has space left.
type roomyDocker struct{ Docker }

func (roomyDocker) DataRootSpace() (free, total uint64, ok bool) { return 1, 1, true }

// localEdge is an odac-tunnel process and the hub link that grants its uploads.
type localEdge struct {
	t    *testing.T
	url  string
	conn *websocket.Conn
	// granted carries the edge's answers to upload.grant.
	granted chan map[string]any
	next    int
}

func startLocalEdge(t *testing.T) *localEdge {
	t.Helper()
	bin := os.Getenv(edgeBinEnv)
	if bin == "" {
		t.Skipf("set %s to an odac-tunnel binary", edgeBinEnv)
	}
	conns := make(chan *websocket.Conn, 1)
	hub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil); err == nil {
			conns <- c
		}
	}))
	t.Cleanup(hub.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: hub.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	var out bytes.Buffer
	cmd := exec.Command(bin)
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), fmt.Sprintf("PORT=%d", port), "STORAGE_DIR=" + t.TempDir(), "SSL_CERT_FILE=" + ca,
		"ODAC_TUNNEL_SECRET=local-test-secret", "ODAC_EDGE_ID=local-test", "ODAC_AGENT_HOST=localhost",
		"ODAC_HUB_URL=wss" + strings.TrimPrefix(hub.URL, "https") + "/tunnel",
		"ODAC_UPLOAD_ORIGINS=https://app.example.test",
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			t.Logf("edge log:\n%s", out.String())
		}
	})
	e := &localEdge{t: t, url: fmt.Sprintf("http://localhost:%d", port), granted: make(chan map[string]any, 16)}
	select {
	case e.conn = <-conns:
	case <-time.After(20 * time.Second):
		t.Fatal("the edge did not connect to its hub")
	}
	t.Cleanup(func() { e.conn.Close() })
	// Reading is what answers the edge's pings. Without it the edge drops the
	// link after 75 silent seconds, in the middle of a slow build.
	go func() {
		for {
			var msg map[string]any
			if err := e.conn.ReadJSON(&msg); err != nil {
				return
			}
			if msg["action"] == "upload.granted" {
				e.granted <- msg
			}
		}
	}()
	return e
}

// grant asks the edge to expect one upload, as the hub will.
func (e *localEdge) grant(size int) (id, browser, agent string) {
	e.t.Helper()
	e.next++
	id = fmt.Sprintf("up-%d", e.next)
	browser, agent = "browser-"+generatePassword(32), "agent-"+generatePassword(32)
	digest := func(token string) string {
		sum := sha256.Sum256([]byte(token))
		return hex.EncodeToString(sum[:])
	}
	err := e.conn.WriteJSON(map[string]any{
		"action": "upload.grant", "id": id, "user": "workspace", "size": size, "ttl": 60,
		"browserHash": digest(browser), "agentHash": digest(agent),
	})
	if err != nil {
		e.t.Fatal(err)
	}
	select {
	case msg := <-e.granted:
		if msg["id"] != id || msg["ok"] != true {
			e.t.Fatalf("grant %s: %v", id, msg)
		}
	case <-time.After(10 * time.Second):
		e.t.Fatalf("the edge did not answer grant %s", id)
	}
	return id, browser, agent
}

// put sends body the way the dashboard's browser does. cut ends it early.
func (e *localEdge) put(id, token string, body []byte, cut int) (int, string) {
	var r io.Reader = bytes.NewReader(body)
	if cut > 0 {
		r = io.MultiReader(bytes.NewReader(body[:cut]), failingReader{})
	}
	req, _ := http.NewRequest(http.MethodPut, e.url+"/_odac/upload/"+id, r)
	req.ContentLength = int64(len(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Origin", "https://app.example.test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(text)
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func tarGzOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// TestDockerUploadThroughEdge deploys one archive per kind of project through
// a real edge, with grants made by hand, then a new version of one.
func TestDockerUploadThroughEdge(t *testing.T) {
	e := newDockerTestEnv(t, nil, nil, false, "alpine:3.22")
	edge := startLocalEdge(t)
	base, err := source.ParseEdgeURL(edge.url)
	if err != nil {
		t.Fatal(err)
	}
	e.m.deps.Sources = source.NewFetcher(base)

	fetch := func(t *testing.T, file string, body []byte) *api.Result {
		t.Helper()
		id, browser, agent := edge.grant(len(body))
		sent := make(chan string, 1)
		go func() {
			status, text := edge.put(id, browser, body, 0)
			sent <- fmt.Sprint(status, " ", text)
		}()
		r := e.m.FetchSource(SourceFetchPayload{ID: id, Token: agent, Size: int64(len(body)), File: file})
		if got := <-sent; !strings.HasPrefix(got, "200 ") {
			t.Fatalf("browser got %s", got)
		}
		return r
	}
	sourceID := func(t *testing.T, r *api.Result, strategy string) string {
		t.Helper()
		data, _ := r.Data.(map[string]any)
		if !r.Status || data["strategy"] != strategy {
			t.Fatalf("fetch = %+v, want a %s project", r, strategy)
		}
		return data["source"].(string)
	}
	// answers waits for the app's container to serve want.
	answers := func(t *testing.T, name string, port int, want string) {
		t.Helper()
		var last string
		for range 60 {
			if ip, err := e.client.GetIP(name); err == nil && ip != "" {
				if resp, err := http.Get(fmt.Sprintf("http://%s:%d/", ip, port)); err == nil {
					body, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					if last = string(body); strings.Contains(last, want) {
						return
					}
				}
			}
			time.Sleep(500 * time.Millisecond)
		}
		t.Fatalf("%s never answered %q, last %q\n%s", name, want, last, e.client.GetLastBuildLog(name))
	}

	for name, tc := range map[string]struct {
		file, strategy, want string
		body                 []byte
		port                 int
	}{
		"up-static": {"site.zip", "static", "static one", zipOf(t, map[string]string{"site/index.html": "static one", "site/.env": "SECRET=1"}), 80},
		"up-node": {"app.tar.gz", "node-npm", "node one", tarGzOf(t, map[string]string{
			"package.json": `{"name":"x","version":"1.0.0","scripts":{"start":"node index.js"}}`,
			"index.js":     `require("http").createServer((q,r)=>r.end("node one")).listen(process.env.PORT,"0.0.0.0")`,
		}), 3000},
		"up-docker": {"docker.zip", "dockerfile", "docker one", zipOf(t, map[string]string{
			"Dockerfile": "FROM alpine:3.22\nCOPY . /www\nEXPOSE 8099\nCMD [\"nc\",\"-lk\",\"-p\",\"8099\",\"-e\",\"/bin/sh\",\"/www/serve.sh\"]\n",
			"serve.sh":   "printf 'HTTP/1.0 200 OK\\r\\nConnection: close\\r\\n\\r\\ndocker one'\n",
		}), 8099},
	} {
		t.Run(name, func(t *testing.T) {
			e.trackContainer(name)
			e.trackImage(buildRepo(name))
			id := sourceID(t, fetch(t, tc.file, tc.body), tc.strategy)
			if r := e.m.Create(api.Operator, map[string]any{"type": "upload", "name": name, "source": id}); !r.Status {
				t.Fatalf("create: %v\n%s", r.Message, e.client.GetLastBuildLog(name))
			}
			answers(t, name, tc.port, tc.want)
		})
	}

	t.Run("the .env stays out of the image", func(t *testing.T) {
		if out, err := runDocker(e.dcDir, "exec", "up-static", "ls", "-A", "/app"); err != nil || strings.Contains(out, ".env") {
			t.Errorf("/app = %q, %v", out, err)
		}
	})

	t.Run("new version", func(t *testing.T) {
		id := sourceID(t, fetch(t, "site2.zip", zipOf(t, map[string]string{"index.html": "static two"})), "static")
		if r := e.m.Redeploy(RedeployPayload{Container: "up-static", Source: id}); !r.Status {
			t.Fatalf("redeploy: %v", r.Message)
		}
		answers(t, "up-static", 80, "static two")
		// Again from the stored archive, without the edge.
		if r := e.m.Redeploy(RedeployPayload{Container: "up-static"}); !r.Status {
			t.Fatalf("rebuild: %v", r.Message)
		}
		answers(t, "up-static", 80, "static two")
	})

	t.Run("what the new version dropped is gone", func(t *testing.T) {
		id := sourceID(t, fetch(t, "site3.zip", zipOf(t, map[string]string{"index.html": "static three", "old.html": "x"})), "static")
		if r := e.m.Redeploy(RedeployPayload{Container: "up-static", Source: id}); !r.Status {
			t.Fatalf("redeploy: %v", r.Message)
		}
		id = sourceID(t, fetch(t, "site4.zip", zipOf(t, map[string]string{"index.html": "static four"})), "static")
		if r := e.m.Redeploy(RedeployPayload{Container: "up-static", Source: id}); !r.Status {
			t.Fatalf("redeploy: %v", r.Message)
		}
		answers(t, "up-static", 80, "static four")
		ip, _ := e.client.GetIP("up-static")
		resp, err := http.Get("http://" + ip + "/old.html")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("old.html answers %d", resp.StatusCode)
		}
	})

	t.Run("a version that fails leaves the old one", func(t *testing.T) {
		for step, dockerfile := range map[string]string{
			"build": "FROM alpine:3.22\nRUN false\n",
			"start": "FROM alpine:3.22\nEXPOSE 8099\nCMD [\"/nope\"]\n",
		} {
			id := sourceID(t, fetch(t, step+".zip", zipOf(t, map[string]string{"Dockerfile": dockerfile})), "dockerfile")
			if r := e.m.Redeploy(RedeployPayload{Container: "up-docker", Source: id}); r.Status {
				t.Fatalf("%s: expected failure", step)
			}
			answers(t, "up-docker", 8099, "docker one")
			// A restart starts what the app's image reference names.
			if r := e.m.Restart("up-docker"); !r.Status {
				t.Fatalf("%s: restart: %v", step, r.Message)
			}
			answers(t, "up-docker", 8099, "docker one")
			os.RemoveAll(filepath.Join(e.m.uploadsPath(), id)) // the sweep's work, an hour later
		}
	})

	t.Run("another runtime, then back", func(t *testing.T) {
		// Under 10 percent free only the running build is kept, so the disk
		// of whoever runs this must not decide the test.
		engine := e.m.deps.Docker
		e.m.deps.Docker = roomyDocker{engine}
		defer func() { e.m.deps.Docker = engine }()
		first, _ := e.appRecord("up-node")[buildIDKey].(string)
		pin := map[string]any{"version": "22"}
		if r := e.m.Redeploy(RedeployPayload{Container: "up-node", Runtime: pin, HasRuntime: true}); !r.Status {
			t.Fatalf("rebuild: %v", r.Message)
		}
		answers(t, "up-node", 3000, "node one")
		if out, err := runDocker(e.dcDir, "exec", "up-node", "node", "--version"); err != nil || !strings.HasPrefix(out, "v22.") {
			t.Errorf("node = %q, %v", out, err)
		}
		if r := e.m.Rollback(RollbackPayload{Container: "up-node", BuildID: first}); !r.Success {
			t.Fatalf("rollback: %+v", r)
		}
		answers(t, "up-node", 3000, "node one")
	})

	t.Run("refusals", func(t *testing.T) {
		for want, files := range map[string]map[string]string{
			SourceUnrecognized: {"notes.txt": "x"},
			SourceArchive:      {"index.html": "x", "../../evil": "x"},
		} {
			if r := fetch(t, "bad.zip", zipOf(t, files)); r.Status || code(r) != want {
				t.Errorf("r = %+v, want %s", r, want)
			}
		}

		body := zipOf(t, map[string]string{"index.html": generatePassword(1 << 20)})
		id, browser, agent := edge.grant(len(body))
		go edge.put(id, browser, body, len(body)/2)
		if r := e.m.FetchSource(SourceFetchPayload{ID: id, Token: agent, Size: int64(len(body))}); r.Status || code(r) != SourceTransfer {
			t.Errorf("half a file: %+v", r)
		}
		id, _, _ = edge.grant(len(body))
		if r := e.m.FetchSource(SourceFetchPayload{ID: id, Token: "wrong-" + generatePassword(32), Size: int64(len(body))}); r.Status || r.Data.(map[string]any)["edge"] != "denied" {
			t.Errorf("wrong token: %+v", r)
		}
	})

	if left := dirNames(e.m.uploadsPath()); len(left) != 0 {
		t.Errorf("left in staging: %v", left)
	}
}
