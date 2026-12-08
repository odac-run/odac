package analytics

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/gzip"
)

const (
	// GeoFileName is the installed database under the geo directory. The proxy reads it by
	// this one path and notices a new release by its replaced inode.
	GeoFileName = "city.mmdb"

	// DefaultGeoMaxDownload caps the bytes fetched for one release. DB-IP City Lite is well
	// under 200 MB gzipped; the hub caps its own digest at the same 512 MiB.
	DefaultGeoMaxDownload = 512 << 20

	// DefaultGeoMaxFile caps the database after decompression.
	DefaultGeoMaxFile = 1 << 30

	// geoTimeout bounds one download, the hub's own 15 minutes.
	geoTimeout = 15 * time.Minute

	geoDirMode  = 0o755
	geoFileMode = 0o644
)

var (
	errGeoTooLarge = errors.New("GeoIP release over the size cap")
	errGeoHash     = errors.New("GeoIP release does not match its sha256")
)

// GeoInstaller downloads a GeoIP release, checks it and installs it by rename (D22).
// Rename is the only way in: the proxy memory-maps the file, and a lookup on a mapping
// whose file was truncated or rewritten is a SIGBUS (internal/proxy/AGENTS.md). A failure
// at any step leaves the installed file as it was.
type GeoInstaller struct {
	dir         string
	client      *http.Client
	maxDownload int64
	maxFile     int64
	verify      func(path string) error
}

// NewGeoInstaller installs into dir. client may be nil (a default one with https-only
// redirects); verify checks a candidate file the way the proxy will open it.
func NewGeoInstaller(dir string, client *http.Client, verify func(path string) error) *GeoInstaller {
	if client == nil {
		client = &http.Client{}
	}
	c := *client
	c.CheckRedirect = httpsRedirects
	return &GeoInstaller{dir: dir, client: &c, maxDownload: DefaultGeoMaxDownload, maxFile: DefaultGeoMaxFile, verify: verify}
}

// httpsRedirects follows at most five redirects, all to https.
func httpsRedirects(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	if req.URL.Scheme != "https" {
		return errors.New("GeoIP download left https")
	}
	return nil
}

// Path is where the installed database lives.
func (g *GeoInstaller) Path() string { return filepath.Join(g.dir, GeoFileName) }

// Installed reports whether a database file is in place.
func (g *GeoInstaller) Installed() bool {
	info, err := os.Stat(g.Path())
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

// Clean removes temporary files a crash left behind.
func (g *GeoInstaller) Clean() {
	matches, _ := filepath.Glob(filepath.Join(g.dir, ".download-*"))
	for _, m := range matches {
		os.Remove(m)
	}
}

// Install fetches rel, checks the sha256 of the bytes as served (the .gz), decompresses a
// gzip body, verifies the database and renames it over the installed one.
func (g *GeoInstaller) Install(ctx context.Context, rel Geo) error {
	if err := checkURL(rel.URL); err != nil {
		return err
	}
	if err := os.MkdirAll(g.dir, geoDirMode); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, geoTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rel.URL, nil)
	if err != nil {
		return err
	}
	// The hash is of the bytes as served: a transport that asked for gzip
	// would unpack a Content-Encoding body before it is hashed.
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GeoIP download answered %d", resp.StatusCode)
	}
	if resp.Request != nil && resp.Request.URL.Scheme != "https" {
		return errors.New("GeoIP download left https")
	}
	if resp.ContentLength > g.maxDownload {
		return errGeoTooLarge
	}

	tmp, err := os.CreateTemp(g.dir, ".download-*")
	if err != nil {
		return err
	}
	installed := false
	defer func() {
		if !installed {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()

	hash := sha256.New()
	counted := &countingReader{r: io.LimitReader(resp.Body, g.maxDownload+1)}
	body := bufio.NewReader(io.TeeReader(counted, hash))
	var src io.Reader = body
	if magic, _ := body.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		zr, err := gzip.NewReader(body)
		if err != nil {
			return err
		}
		defer zr.Close()
		src = zr
	}
	n, err := io.Copy(tmp, io.LimitReader(src, g.maxFile+1))
	if err != nil {
		return err
	}
	if n > g.maxFile {
		return errGeoTooLarge
	}
	// The hash covers every byte served, past the end of the gzip stream too.
	if _, err := io.Copy(io.Discard, body); err != nil {
		return err
	}
	if counted.n > g.maxDownload {
		return errGeoTooLarge
	}
	if n == 0 {
		return errors.New("GeoIP release is empty")
	}
	if got := hex.EncodeToString(hash.Sum(nil)); !strings.EqualFold(got, rel.SHA256) {
		return errGeoHash
	}
	if err := tmp.Chmod(geoFileMode); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if g.verify != nil {
		if err := g.verify(tmp.Name()); err != nil {
			return fmt.Errorf("GeoIP release is not a usable database: %w", err)
		}
	}
	if err := os.Rename(tmp.Name(), g.Path()); err != nil {
		return err
	}
	installed = true
	syncDir(g.dir)
	return nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
