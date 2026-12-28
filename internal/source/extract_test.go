package source

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type member struct {
	name string
	body string
	mode fs.FileMode
	typ  byte   // tar type, 0 = by mode
	link string // symlink or hard link target
}

func writeTar(t *testing.T, members ...member) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, m := range members {
		h := &tar.Header{Name: m.name, Mode: int64(m.mode.Perm()), Typeflag: m.typ, Linkname: m.link}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		switch {
		case m.typ != 0:
		case m.mode.IsDir():
			h.Typeflag = tar.TypeDir
		case m.link != "":
			h.Typeflag = tar.TypeSymlink
		default:
			h.Typeflag = tar.TypeReg
			h.Size = int64(len(m.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(m.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	return save(t, buf.Bytes())
}

func writeZip(t *testing.T, members ...member) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, m := range members {
		h := &zip.FileHeader{Name: m.name, Method: zip.Deflate}
		mode, body := m.mode, m.body
		if mode == 0 {
			mode = 0o644
		}
		if m.link != "" {
			mode, body = fs.ModeSymlink|0o777, m.link
		}
		h.SetMode(mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil && !mode.IsDir() {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return save(t, buf.Bytes())
}

func save(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "archive")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// tree lists what is below dir, directories excluded.
func tree(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// eachFormat runs fn for the same members packed as zip and as tar.gz.
func eachFormat(t *testing.T, members []member, fn func(t *testing.T, archive string)) {
	t.Run("zip", func(t *testing.T) { fn(t, writeZip(t, members...)) })
	t.Run("tar.gz", func(t *testing.T) { fn(t, writeTar(t, members...)) })
}

func TestExtractKeepsTheProjectAndLeavesTheRestOut(t *testing.T) {
	eachFormat(t, []member{
		{name: "site/", mode: fs.ModeDir | 0o755},
		{name: "__MACOSX/site/._index.html", body: "x"},
		{name: ".DS_Store", body: "x"},
		// Before package.json on purpose: a stream reveals it only later.
		{name: "site/node_modules/left-pad/index.js", body: "x"},
		{name: "site/package.json", body: "{}"},
		{name: "site/.git/config", body: "x"},
		{name: "site/.env", body: "SECRET=1"},
		{name: "site/.env.production", body: "SECRET=1"},
		{name: "site/.env.example", body: "SECRET="},
		{name: "site/vendored/node_modules/kept.js", body: "x"},
		{name: "site/bin/run.sh", body: "#!/bin/sh", mode: 0o4755},
		{name: "site/current", link: "bin/run.sh"},
	}, func(t *testing.T, archive string) {
		dest := t.TempDir()
		res, err := Extract(context.Background(), archive, dest, DefaultLimits)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{".env.example", "bin/run.sh", "current", "package.json", "vendored/node_modules/kept.js"}
		if got := tree(t, dest); !slices.Equal(got, want) {
			t.Errorf("tree = %v, want %v", got, want)
		}
		if want := []string{".env", ".env.production"}; !slices.Equal(res.EnvFiles, want) {
			t.Errorf("EnvFiles = %v, want %v", res.EnvFiles, want)
		}
		info, err := os.Stat(filepath.Join(dest, "bin/run.sh"))
		if err != nil || info.Mode() != 0o755 {
			t.Errorf("run.sh mode = %v, %v: want executable and no setuid", info.Mode(), err)
		}
	})
}

func TestExtractFindsTheRoot(t *testing.T) {
	for name, tc := range map[string]struct {
		members []member
		want    []string
	}{
		"files at the top": {
			[]member{{name: "index.html"}, {name: "css/a.css"}}, []string{"css/a.css", "index.html"}},
		"dot prefix": {
			[]member{{name: "./index.html"}, {name: "./css/a.css"}}, []string{"css/a.css", "index.html"}},
		"one directory without its own entry": {
			[]member{{name: "app/index.html"}, {name: "app/css/a.css"}}, []string{"css/a.css", "index.html"}},
		"two directories": {
			[]member{{name: "a/x"}, {name: "b/x"}}, []string{"a/x", "b/x"}},
		"only one level is taken off": {
			[]member{{name: "app/dist/index.html"}}, []string{"dist/index.html"}},
		"a name sharing the prefix": {
			[]member{{name: "app/x"}, {name: "app-two/x"}}, []string{"app/x", "app-two/x"}},
	} {
		t.Run(name, func(t *testing.T) {
			eachFormat(t, tc.members, func(t *testing.T, archive string) {
				dest := t.TempDir()
				if _, err := Extract(context.Background(), archive, dest, DefaultLimits); err != nil {
					t.Fatal(err)
				}
				if got := tree(t, dest); !slices.Equal(got, tc.want) {
					t.Errorf("tree = %v, want %v", got, tc.want)
				}
			})
		})
	}
}

func TestExtractRefusesHostileArchives(t *testing.T) {
	ok := member{name: "index.html", body: "x"}
	both := map[string][]member{
		"parent path":           {ok, {name: "../evil", body: "x"}},
		"parent path inside":    {ok, {name: "a/../../evil", body: "x"}},
		"parent in skipped dir": {ok, {name: ".git/../../evil", body: "x"}},
		"absolute path":         {ok, {name: "/etc/cron.d/evil", body: "x"}},
		"drive path":            {ok, {name: "C:/evil", body: "x"}},
		"link out":              {ok, {name: "a", link: "../../etc/passwd"}},
		"absolute link":         {ok, {name: "a", link: "/etc/passwd"}},
		"links that climb together": {ok, {name: "d/e/f", body: "x"},
			{name: "d/e/up", link: ".."}, {name: "z", link: "d/e/up/../.."}},
		"links that climb past a missing directory": {ok, {name: "d/e/f", body: "x"},
			{name: "d/e/up", link: ".."}, {name: "z", link: "d/e/up/missing/../../../etc/passwd"}},
		"link loop":            {ok, {name: "a", link: "b"}, {name: "b", link: "a"}},
		"write through a link": {ok, {name: "a", link: "."}, {name: "a/evil", body: "x"}},
		"file as directory":    {ok, {name: "index.html/evil", body: "x"}},
		"too deep":             {ok, {name: strings.Repeat("a/", 200) + "x", body: "x"}},
		"name too long":        {ok, {name: strings.Repeat("a", 300), body: "x"}},
		"nothing inside":       {{name: "a/", mode: fs.ModeDir | 0o755}},
		"only clutter":         {{name: ".DS_Store", body: "x"}, {name: ".git/config", body: "x"}},
	}
	for name, members := range both {
		t.Run(name, func(t *testing.T) {
			eachFormat(t, members, func(t *testing.T, archive string) { refused(t, archive, DefaultLimits) })
		})
	}
	for name, m := range map[string]member{
		"hard link": {name: "a", typ: tar.TypeLink, link: "index.html"},
		"char dev":  {name: "a", typ: tar.TypeChar},
		"block dev": {name: "a", typ: tar.TypeBlock},
		"fifo":      {name: "a", typ: tar.TypeFifo},
	} {
		t.Run(name, func(t *testing.T) { refused(t, writeTar(t, ok, m), DefaultLimits) })
	}
	t.Run("zip device", func(t *testing.T) {
		refused(t, writeZip(t, ok, member{name: "a", mode: fs.ModeDevice | fs.ModeCharDevice | 0o666}), DefaultLimits)
	})
	t.Run("backslash parent path", func(t *testing.T) {
		refused(t, writeZip(t, ok, member{name: `..\evil`, body: "x"}), DefaultLimits)
	})
	t.Run("not an archive", func(t *testing.T) { refused(t, save(t, []byte("FROM alpine")), DefaultLimits) })
	t.Run("empty file", func(t *testing.T) { refused(t, save(t, nil), DefaultLimits) })
	t.Run("truncated", func(t *testing.T) {
		for _, p := range []string{writeZip(t, ok), writeTar(t, ok)} {
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			refused(t, save(t, raw[:len(raw)/2]), DefaultLimits)
		}
	})
}

// refused expects ErrArchive and that nothing was written beside dest.
func refused(t *testing.T, archive string, limits Limits) {
	t.Helper()
	parent := t.TempDir()
	dest := filepath.Join(parent, "a", "dest")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Extract(context.Background(), archive, dest, limits); !errors.Is(err, ErrArchive) {
		t.Fatalf("err = %v, want ErrArchive", err)
	}
	for _, p := range tree(t, parent) {
		if !strings.HasPrefix(p, "a/dest/") {
			t.Errorf("%s was written outside the target", p)
		}
	}
}

func TestExtractKeepsLinksThatStayInside(t *testing.T) {
	members := []member{{name: "d/e/f", body: "x"}, {name: "index.html", body: "x"},
		{name: "d/e/up", link: ".."}, {name: "z", link: "d/e/up/e/f"}, {name: "later", link: "dist/missing/../app.js"}}
	eachFormat(t, members, func(t *testing.T, archive string) {
		dest := t.TempDir()
		if _, err := Extract(context.Background(), archive, dest, DefaultLimits); err != nil {
			t.Fatal(err)
		}
		if got, err := os.Readlink(filepath.Join(dest, "later")); err != nil || got != "dist/missing/../app.js" {
			t.Errorf("dangling link: %q, %v", got, err)
		}
	})
}

func TestExtractCountsWhatItWrites(t *testing.T) {
	bomb := member{name: "zeros", body: strings.Repeat("\x00", 4<<20)}
	eachFormat(t, []member{bomb}, func(t *testing.T, archive string) {
		if info, _ := os.Stat(archive); info.Size() > 64<<10 {
			t.Fatalf("the bomb is %d bytes packed", info.Size())
		}
		dest := t.TempDir()
		res, err := Extract(context.Background(), archive, dest, Limits{Bytes: 1 << 20, Entries: 10})
		if !errors.Is(err, ErrArchive) {
			t.Fatalf("err = %v", err)
		}
		info, err := os.Stat(filepath.Join(dest, "zeros"))
		if err != nil || info.Size() > 1<<20 {
			t.Errorf("wrote %d bytes past the limit (counted %d)", info.Size(), res.Bytes)
		}
	})
	// The directories of a path count too, or one name makes a hundred.
	eachFormat(t, []member{{name: "a/b/c/d/e/x"}, {name: "y"}}, func(t *testing.T, archive string) {
		refused(t, archive, Limits{Bytes: 1 << 20, Entries: 5})
	})
}

func TestExtractBoundsTheZipIndex(t *testing.T) {
	r := &indexReader{r: strings.NewReader(strings.Repeat("x", 100)), left: 50}
	if _, err := r.ReadAt(make([]byte, 40), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadAt(make([]byte, 40), 40); !errors.Is(err, ErrArchive) {
		t.Fatalf("err = %v, want a refusal past the bound", err)
	}
}

// A million long names pack into a small archive, so what is kept of them is
// bounded by its size and not only by the number of entries.
func TestExtractStopsWhenTheDiskFillsUp(t *testing.T) {
	big := member{name: "a", body: strings.Repeat("x", 2*roomEvery)}
	asked := 0
	limits := DefaultLimits
	limits.Room = func() bool { asked++; return asked < 2 }
	if _, err := Extract(context.Background(), writeZip(t, big), t.TempDir(), limits); !errors.Is(err, ErrNoRoom) || asked != 2 {
		t.Fatalf("err = %v after %d questions", err, asked)
	}
}

func TestHeldNamesAreBounded(t *testing.T) {
	long := strings.Repeat(strings.Repeat("d", 250)+"/", 15)
	const most = maxHeldNames/3000 + 1

	var pl plan
	n, err := 0, error(nil)
	for ; err == nil && n < most; n++ {
		err = pl.see(entry{name: fmt.Sprintf("%s%d/package.json", long, n), kind: kindFile})
	}
	if !errors.Is(err, ErrArchive) {
		t.Errorf("%d package directories were kept: %v", n, err)
	}

	w := &writer{ctx: context.Background(), plan: &plan{}, limits: DefaultLimits, dirs: map[string]bool{".": true}}
	for n, err = 0, nil; err == nil && n < most; n++ {
		err = w.queueLink(fmt.Sprintf("l%d", n), entry{link: long + "x"})
	}
	if !errors.Is(err, ErrArchive) {
		t.Errorf("%d links were kept: %v", n, err)
	}
}

func TestExtractStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	eachFormat(t, []member{{name: "x", body: "x"}}, func(t *testing.T, archive string) {
		_, err := Extract(ctx, archive, t.TempDir(), DefaultLimits)
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrArchive) {
			t.Fatalf("err = %v, want the cancellation and not a bad archive", err)
		}
	})
}

func TestDetectRefusesALinkedArchive(t *testing.T) {
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(writeZip(t, member{name: "x"}), link); err != nil {
		t.Skip(err)
	}
	if _, err := Detect(link); err == nil {
		t.Fatal("a symlink was opened as an archive")
	}
}

func FuzzExtract(f *testing.F) {
	f.Add([]byte("PK\x05\x06" + strings.Repeat("\x00", 18)))
	f.Add([]byte("\x1f\x8b"))
	f.Fuzz(func(t *testing.T, data []byte) {
		parent := t.TempDir()
		dest := filepath.Join(parent, "dest")
		if err := os.Mkdir(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		_, _ = Extract(context.Background(), save(t, data), dest, Limits{Bytes: 1 << 20, Entries: 100})
		if entries, _ := os.ReadDir(parent); len(entries) != 1 {
			t.Fatal("wrote outside the target")
		}
	})
}
