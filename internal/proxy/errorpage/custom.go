package errorpage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"odac/internal/backup/plainfile"
)

// MaxPageBytes bounds a domain's own page. The proxy keeps every page in memory and sends
// it to clients it is refusing, and 256 KB still holds a page with inline images.
const MaxPageBytes = 256 << 10

// Dir is the directory under ODAC's base directory that holds the domains' own pages.
const Dir = "error-pages"

// Path is where the page of a domain record is kept.
func Path(baseDir, domain string) string {
	return filepath.Join(baseDir, Dir, domain+".html")
}

// Reasons Check refuses a page.
var (
	ErrEmpty    = errors.New("the page is empty")
	ErrNotUTF8  = errors.New("the page is not UTF-8 text")
	ErrTooLarge = fmt.Errorf("the page is larger than %d KB", MaxPageBytes>>10)
)

// Check reports why src cannot be a domain's page, or nil. The CLI, the server and the
// proxy all ask it: a file can change between them.
func Check(src string) error {
	switch {
	case len(src) > MaxPageBytes:
		return ErrTooLarge
	case strings.TrimSpace(strings.TrimPrefix(src, "\ufeff")) == "":
		return ErrEmpty
	// A JSON decoder turns bytes that are not UTF-8 into U+FFFD, so on the server that
	// character is the only trace a wrongly encoded file leaves.
	case !utf8.ValidString(src), strings.ContainsAny(src, "\x00\uFFFD"):
		return ErrNotUTF8
	}
	return nil
}

// ReadFile returns the page stored at path if Check accepts it. It reads no more than
// the limit and only a regular file, so nothing placed there can hold up the caller.
func ReadFile(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, MaxPageBytes+1))
	if err != nil {
		return "", err
	}
	return checked(raw)
}

// ReadStored is ReadFile for a page in ODAC's own state. A restored backup decides what
// lies there and visitors see what is read, so a symlink is refused: it would publish
// whatever file of the server it names.
func ReadStored(path string) (string, error) {
	raw, err := plainfile.ReadSmall(path, MaxPageBytes)
	if err != nil {
		return "", err
	}
	return checked(raw)
}

func checked(raw []byte) (string, error) {
	src := string(raw)
	if err := Check(src); err != nil {
		return "", err
	}
	return src, nil
}
