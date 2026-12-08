package analytics

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/klauspost/compress/gzip"
)

// mmdbFake is what the fake verify accepts as a database.
const mmdbFake = "FAKE-MMDB "

func fakeVerify(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.HasPrefix(b, []byte(mmdbFake)) {
		return errors.New("not a database")
	}
	return nil
}

func gz(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write(b)
	zw.Close()
	return buf.Bytes()
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// geoServer serves files by path over TLS and counts requests.
type geoServer struct {
	*httptest.Server
	mu    sync.Mutex
	files map[string][]byte
	hits  atomic.Int32
}

func (gs *geoServer) set(path string, b []byte) {
	gs.mu.Lock()
	gs.files[path] = b
	gs.mu.Unlock()
}

func newGeoServer(t *testing.T) *geoServer {
	gs := &geoServer{files: map[string][]byte{}}
	gs.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gs.hits.Add(1)
		if r.URL.Path == "/redirect-http" {
			http.Redirect(w, r, "http://"+r.Host+"/db.gz", http.StatusFound)
			return
		}
		gs.mu.Lock()
		b, ok := gs.files[r.URL.Path]
		gs.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(gs.Close)
	return gs
}

func (gs *geoServer) installer(t *testing.T) *GeoInstaller {
	return NewGeoInstaller(filepath.Join(t.TempDir(), "geo"), gs.Client(), fakeVerify)
}

func TestGeoInstallHashesAGzipContentEncodingAsServed(t *testing.T) {
	v1 := gz(t, []byte(mmdbFake+"v1"))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(v1)
	}))
	t.Cleanup(srv.Close)
	g := NewGeoInstaller(filepath.Join(t.TempDir(), "geo"), srv.Client(), fakeVerify)
	if err := g.Install(context.Background(), Geo{URL: srv.URL + "/v1.mmdb.gz", SHA256: sum(v1), Version: "2026-11"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(g.Path()); string(b) != mmdbFake+"v1" {
		t.Fatalf("installed %q", b)
	}
}

func TestGeoInstallGzipByRename(t *testing.T) {
	gs := newGeoServer(t)
	g := gs.installer(t)
	v1 := gz(t, []byte(mmdbFake+"v1"))
	gs.set("/v1.mmdb.gz", v1)
	if err := g.Install(context.Background(), Geo{URL: gs.URL + "/v1.mmdb.gz", SHA256: sum(v1), Version: "2026-11"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(g.Path()); string(b) != mmdbFake+"v1" {
		t.Fatalf("installed %q", b)
	}

	// The proxy holds the old file open (mapped); a new release must arrive as a new
	// inode, leaving what it reads intact.
	held, err := os.Open(g.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	before, _ := held.Stat()

	v2 := []byte(mmdbFake + "v2, served uncompressed")
	gs.set("/v2.mmdb", v2)
	if err := g.Install(context.Background(), Geo{URL: gs.URL + "/v2.mmdb", SHA256: sum(v2), Version: "2026-12"}); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(g.Path())
	if os.SameFile(before, after) {
		t.Fatal("the release was written into the old inode")
	}
	old := make([]byte, len(mmdbFake)+2)
	if _, err := held.ReadAt(old, 0); err != nil || string(old) != mmdbFake+"v1" {
		t.Fatalf("the open file changed under its reader: %q, %v", old, err)
	}
	if b, _ := os.ReadFile(g.Path()); string(b) != string(v2) {
		t.Fatalf("installed %q", b)
	}
	if left, _ := filepath.Glob(filepath.Join(g.dir, ".download-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestGeoInstallRefusalsKeepTheInstalledFile(t *testing.T) {
	gs := newGeoServer(t)
	g := gs.installer(t)
	good := gz(t, []byte(mmdbFake+"good"))
	gs.set("/good.gz", good)
	if err := g.Install(context.Background(), Geo{URL: gs.URL + "/good.gz", SHA256: sum(good), Version: "1"}); err != nil {
		t.Fatal(err)
	}

	garbage := gz(t, []byte("not a database"))
	gs.set("/garbage.gz", garbage)
	big := bytes.Repeat([]byte("x"), 4096)
	gs.set("/big", big)
	bomb := gz(t, append([]byte(mmdbFake), bytes.Repeat([]byte{0}, 1<<20)...))
	gs.set("/bomb.gz", bomb)

	small := gs.installer(t)
	small.dir = g.dir
	small.maxDownload = 1024
	small.maxFile = 64 << 10

	cases := []struct {
		name string
		g    *GeoInstaller
		rel  Geo
		want error
	}{
		{"bad hash", g, Geo{URL: gs.URL + "/good.gz", SHA256: sum([]byte("other")), Version: "2"}, errGeoHash},
		{"not a database", g, Geo{URL: gs.URL + "/garbage.gz", SHA256: sum(garbage), Version: "2"}, nil},
		{"download over the cap", small, Geo{URL: gs.URL + "/big", SHA256: sum(big), Version: "2"}, errGeoTooLarge},
		{"inflates over the cap", small, Geo{URL: gs.URL + "/bomb.gz", SHA256: sum(bomb), Version: "2"}, errGeoTooLarge},
		{"plain http", g, Geo{URL: strings.Replace(gs.URL, "https://", "http://", 1) + "/good.gz", SHA256: sum(good), Version: "2"}, errGeo},
		{"redirect to http", g, Geo{URL: gs.URL + "/redirect-http", SHA256: sum(good), Version: "2"}, nil},
		{"missing", g, Geo{URL: gs.URL + "/nope.gz", SHA256: sum(good), Version: "2"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits := gs.hits.Load()
			err := tc.g.Install(context.Background(), tc.rel)
			if err == nil {
				t.Fatal("installed")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if tc.name == "plain http" && gs.hits.Load() != hits {
				t.Fatal("an http URL was fetched")
			}
			if b, _ := os.ReadFile(g.Path()); string(b) != mmdbFake+"good" {
				t.Fatalf("installed file changed to %q", b)
			}
			if left, _ := filepath.Glob(filepath.Join(g.dir, ".download-*")); len(left) != 0 {
				t.Fatalf("temp files left: %v", left)
			}
		})
	}
}
