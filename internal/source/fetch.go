package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// DefaultEdgeURL is the ODAC Cloud edge that hands uploads to agents, the host
// tunnels connect to as well. EdgeURLEnv overrides it.
const DefaultEdgeURL = "https://tunnel.odac.run"

// EdgeURLEnv points an agent at another edge, which is what a development
// Cloud needs. It is the server's own environment on purpose: an address in
// the command would let whoever can send one aim the server at any host.
const EdgeURLEnv = "ODAC_EDGE_URL"

// uploadPath is the edge's upload endpoint, followed by the upload's id
// (odac.cc README, "Uploads").
const uploadPath = "/_odac/upload/"

var (
	uploadIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	// tokenRe keeps a token to characters a header carries as is.
	tokenRe = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]{16,512}$`)
	// edgeCodeRe bounds the failure code taken from the edge's answer.
	edgeCodeRe = regexp.MustCompile(`^[a-z_]{1,32}$`)
)

// ValidID reports whether id can name an upload. It becomes a directory name
// and a URL path segment.
func ValidID(id string) bool { return uploadIDRe.MatchString(id) }

// ValidToken reports whether token has the shape of an upload token.
func ValidToken(token string) bool { return tokenRe.MatchString(token) }

// ParseEdgeURL reads an EdgeURLEnv value, "" meaning DefaultEdgeURL. It takes a
// scheme and host only. Plain http is accepted for this host alone, because
// the token and the code would cross the network readable.
func ParseEdgeURL(raw string) (string, error) {
	if raw == "" {
		return DefaultEdgeURL, nil
	}
	u, err := url.Parse(strings.TrimSuffix(raw, "/"))
	if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", errors.New("expected an address such as https://tunnel.example.com")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if ip := net.ParseIP(u.Hostname()); u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", errors.New("http is accepted for localhost only, use https")
		}
	default:
		return "", errors.New("expected an https address")
	}
	return u.Scheme + "://" + u.Host, nil
}

// TransferError is a download that did not complete.
type TransferError struct {
	// Code is the edge's reason ("no_peer", "quota", "denied"), "" when the
	// edge gave none, for example because the connection broke midway.
	Code string
	Err  error
}

func (e *TransferError) Error() string { return e.Err.Error() }
func (e *TransferError) Unwrap() error { return e.Err }

const (
	// headerWait covers the 30 s the edge holds the first side until the
	// browser connects.
	headerWait = 45 * time.Second
	// idleWait ends a download that stopped moving. The edge gives up after
	// 30 s, so this only fires when the edge itself is gone.
	idleWait = time.Minute
	// maxTransfer matches the edge's own cap on one upload.
	maxTransfer = 2 * time.Hour
)

// Fetcher downloads uploads from one edge.
type Fetcher struct {
	base   string
	client *http.Client
	idle   time.Duration
}

// NewFetcher downloads from base, a ParseEdgeURL result.
func NewFetcher(base string) *Fetcher {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = headerWait
	// The byte count is checked against Content-Length, which transparent
	// decompression drops.
	transport.DisableCompression = true
	// Uploads are rare and minutes apart: no connection is worth keeping.
	transport.DisableKeepAlives = true
	return &Fetcher{
		base: base,
		idle: idleWait,
		client: &http.Client{
			Transport: transport,
			// The token is for the edge alone, never for where it points.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Fetch downloads upload id into the new file dst and returns its SHA-256. The
// file must be exactly size bytes: the edge can only signal a transfer that
// failed midway by breaking the connection, so a short one is never taken as
// complete. dst is removed on failure.
func (f *Fetcher) Fetch(ctx context.Context, id, token string, size int64, dst string) (sum string, err error) {
	if !ValidID(id) || !ValidToken(token) || size <= 0 {
		return "", &TransferError{Err: errors.New("invalid upload request")}
	}
	ctx, cancel := context.WithTimeout(ctx, maxTransfer)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.base+uploadPath+id, nil)
	if err != nil {
		return "", &TransferError{Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := f.client.Do(req)
	if err != nil {
		return "", &TransferError{Err: fmt.Errorf("could not reach the upload server: %w", err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", refusal(resp)
	}
	if resp.ContentLength != size {
		return "", &TransferError{Err: fmt.Errorf("the upload server announced %d bytes instead of %d", resp.ContentLength, size)}
	}

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	defer func() {
		if cerr := out.Close(); err == nil && cerr != nil {
			err = cerr
		}
		if err != nil {
			sum = ""
			os.Remove(dst)
		}
	}()

	stalled := time.AfterFunc(f.idle, cancel)
	defer stalled.Stop()
	hash := sha256.New()
	buf := make([]byte, 256<<10)
	var got int64
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			stalled.Reset(f.idle)
			got += int64(n)
			hash.Write(buf[:n])
			if _, err := out.Write(buf[:n]); err != nil {
				return "", err
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return "", &TransferError{Err: fmt.Errorf("the transfer broke off after %d of %d bytes: %w", got, size, rerr)}
		}
	}
	if got != size {
		return "", &TransferError{Err: fmt.Errorf("received %d of %d bytes", got, size)}
	}
	// The app record will name this file by its hash, so it must survive a
	// power loss that the record survives.
	if err := out.Sync(); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// refusal reads the edge's {"ok":false,"code","message"} answer.
func refusal(resp *http.Response) error {
	var body struct {
		Code string `json:"code"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if json.Unmarshal(raw, &body) != nil || !edgeCodeRe.MatchString(body.Code) {
		return &TransferError{Err: fmt.Errorf("the upload server answered HTTP %d", resp.StatusCode)}
	}
	return &TransferError{Code: body.Code, Err: fmt.Errorf("the upload server refused the transfer (%s)", body.Code)}
}

// FileSHA256 hashes a stored archive, which must be a plain file.
func FileSHA256(path string) (string, error) {
	f, err := openRegular(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
