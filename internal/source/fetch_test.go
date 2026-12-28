package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testToken = "token-0123456789abcdef"

func TestParseEdgeURL(t *testing.T) {
	for raw, want := range map[string]string{
		"":                              DefaultEdgeURL,
		"https://edge.example.test":     "https://edge.example.test",
		"https://edge.example.test/":    "https://edge.example.test",
		"https://edge.example.com:8443": "https://edge.example.com:8443",
		"http://127.0.0.1:8080":         "http://127.0.0.1:8080",
		"http://localhost:8080":         "http://localhost:8080",
		"http://edge.example.test":      "",
		"http://localhost.example.com":  "",
		"edge.example.test":             "",
		"wss://edge.example.test":       "",
		"https://user:pw@edge.example":  "",
		"https://edge.example/path":     "",
		"https://edge.example?x=1":      "",
		"file:///etc/passwd":            "",
		"https://":                      "",
	} {
		got, err := ParseEdgeURL(raw)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("ParseEdgeURL(%q) = %q, %v, want %q", raw, got, err, want)
		}
	}
}

func fetchFrom(t *testing.T, size int64, h http.HandlerFunc) (sum, dst string, err error) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	f := NewFetcher(srv.URL)
	f.idle = 100 * time.Millisecond
	dst = filepath.Join(t.TempDir(), "archive")
	sum, err = f.Fetch(context.Background(), "up_1", testToken, size, dst)
	return sum, dst, err
}

func TestFetchDownloadsAndHashes(t *testing.T) {
	body := strings.Repeat("data", 200_000)
	sum, dst, err := fetchFrom(t, int64(len(body)), func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/_odac/upload/up_1" || r.Header.Get("Authorization") != "Bearer "+testToken {
			t.Errorf("request = %s %s %v", r.Method, r.URL, r.Header)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		io.WriteString(w, body)
	})
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256([]byte(body))
	if sum != hex.EncodeToString(want[:]) {
		t.Errorf("sum = %s", sum)
	}
	if raw, err := os.ReadFile(dst); err != nil || string(raw) != body {
		t.Errorf("stored %d bytes, %v", len(raw), err)
	}
}

func TestFetchNeverTakesAnIncompleteFile(t *testing.T) {
	for name, tc := range map[string]struct {
		code string
		h    http.HandlerFunc
	}{
		"broken off": {"", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			io.WriteString(w, "half")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}},
		"other size announced": {"", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "short") }},
		"stalled": {"", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "100")
			io.WriteString(w, "half")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}},
		"no peer": {"no_peer", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusGatewayTimeout)
			io.WriteString(w, `{"ok":false,"code":"no_peer","message":"x"}`)
		}},
		"not the edge": {"", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			io.WriteString(w, `<html>`)
		}},
		"code that is no code": {"", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"code":"<script>"}`)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			_, dst, err := fetchFrom(t, 100, tc.h)
			var transfer *TransferError
			if !errors.As(err, &transfer) || transfer.Code != tc.code {
				t.Fatalf("err = %#v, want code %q", err, tc.code)
			}
			if _, err := os.Stat(dst); !os.IsNotExist(err) {
				t.Errorf("a partial file stayed: %v", err)
			}
		})
	}
}

// TestFetchDoesNotFollowRedirects: the token must not reach another host.
func TestFetchDoesNotFollowRedirects(t *testing.T) {
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked = true }))
	defer other.Close()
	_, _, err := fetchFrom(t, 4, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusFound)
	})
	if err == nil || leaked {
		t.Fatalf("err = %v, followed = %t", err, leaked)
	}
}

func TestFetchRefusesMalformedRequests(t *testing.T) {
	f := NewFetcher("http://127.0.0.1:1")
	for _, tc := range []struct {
		id, token string
		size      int64
	}{{"../x", testToken, 1}, {"", testToken, 1}, {"up", "a b", 1}, {"up", testToken + "\r\nX: y", 1}, {"up", testToken, 0}} {
		if _, err := f.Fetch(context.Background(), tc.id, tc.token, tc.size, filepath.Join(t.TempDir(), "x")); err == nil {
			t.Errorf("accepted %+v", tc)
		}
	}
}
