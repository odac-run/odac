// Package source brings the code of an uploaded app onto this server: it
// downloads the archive a browser sent through the ODAC Cloud edge and unpacks
// it into a directory the builder can use.
//
// Nothing in an archive is trusted. Whoever made it decides its names, links,
// sizes and entry count, so paths are checked before anything is written, the
// limits count what is really written rather than what the archive declares,
// and every write goes through an os.Root that cannot leave the target.
package source

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Format is an archive format Extract reads.
type Format string

const (
	Zip   Format = "zip"
	TarGz Format = "tar.gz"
)

// ErrArchive is wrapped by every refusal that is about the archive itself, so
// a caller can tell a bad file from a full disk or a cancelled context. The
// text after it is meant for the person who uploaded the file.
var ErrArchive = errors.New("archive refused")

// ErrNoRoom is Limits.Room ending an extraction.
var ErrNoRoom = errors.New("not enough free disk space")

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrArchive}, args...)...)
}

// Limits bounds what unpacking one archive may cost.
type Limits struct {
	Bytes   int64 // written to disk
	Entries int   // files, directories and links created
	// Room, when set, is asked every roomEvery bytes whether the disk can take
	// more: what else writes to it meanwhile is not known up front.
	Room func() bool
}

// DefaultLimits fits a large monorepo with its assets, and stops an archive
// that unpacks to far more than anyone deploys.
var DefaultLimits = Limits{Bytes: 8 << 30, Entries: 200_000}

const (
	// maxScanEntries and maxScanBytes bound the entries and unpacked bytes
	// that are only read, skipped ones (node_modules) included.
	maxScanEntries = 2_000_000
	maxScanBytes   = 16 << 30
	// maxZipIndex bounds the bytes read to open a zip. Its index is parsed
	// into memory whole, whatever entry count it declares.
	maxZipIndex = 32 << 20
	// maxPathBytes, maxNameBytes (what file systems take) and maxPathDepth
	// bound one entry's path.
	maxPathBytes = 4096
	maxNameBytes = 255
	maxPathDepth = 100
	// maxLinkTarget bounds a symlink's target, which a zip stores as content.
	maxLinkTarget = 4096
	// maxHeldNames bounds the memory one pass keeps in names. Entry counts do not:
	// a path takes up to 4 KB and packs to almost nothing.
	maxHeldNames = 64 << 20
	// nameOverhead is what a held name costs besides its bytes, rounded up.
	nameOverhead = 64
	// roomEvery is how much is written between two calls of Limits.Room, an
	// entry counting as entryCost, about the block it takes on disk.
	roomEvery = 16 << 20
	entryCost = 4 << 10
	// maxLinkHops is how many links one path may lead through, as on Linux, and
	// maxLinkSteps bounds the path elements walked to check all of them.
	maxLinkHops  = 40
	maxLinkSteps = 5_000_000
	// maxEnvFiles bounds the names Result.EnvFiles reports.
	maxEnvFiles = 20
)

// Result is what Extract did.
type Result struct {
	Bytes   int64
	Entries int
	// EnvFiles are the .env files left out, relative to the project. Their
	// values belong in the app's environment, not in an image layer.
	EnvFiles []string
}

// Detect reads an archive's format from its first bytes. The file's name says
// nothing reliable, since the browser and the user choose it.
func Detect(archive string) (Format, error) {
	f, err := openRegular(archive)
	if err != nil {
		return "", err
	}
	defer f.Close()
	head := make([]byte, 4)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", err
	}
	head = head[:n]
	switch {
	case n == 4 && (string(head) == "PK\x03\x04" || string(head) == "PK\x05\x06"):
		return Zip, nil
	case n >= 2 && head[0] == 0x1f && head[1] == 0x8b:
		return TarGz, nil
	}
	return "", refuse("the file is not a zip or tar.gz archive")
}

// Extract unpacks archive into dest, which must be an empty directory.
//
// A single top-level directory is taken as the project root, version control
// data, operating system clutter, .env files and the node_modules next to a
// package.json are left out, and an entry that would leave dest, a hard link
// or a device refuses the whole archive. On an error dest holds a partial
// tree the caller removes.
func Extract(ctx context.Context, archive, dest string, limits Limits) (Result, error) {
	format, err := Detect(archive)
	if err != nil {
		return Result{}, err
	}
	f, err := openRegular(archive)
	if err != nil {
		return Result{}, err
	}
	defer f.Close()

	walk := walkZip
	if format == TarGz {
		walk = walkTarGz
	}
	// Two passes: where the root is and which node_modules belong to a
	// package.json is known only once every name was seen.
	var pl plan
	if err := walk(ctx, f, pl.see); err != nil {
		return Result{}, err
	}
	if err := pl.finish(); err != nil {
		return Result{}, err
	}

	root, err := os.OpenRoot(dest)
	if err != nil {
		return Result{}, err
	}
	defer root.Close()
	w := &writer{ctx: ctx, plan: &pl, root: root, limits: limits, dirs: map[string]bool{".": true}}
	if err := walk(ctx, f, w.write); err != nil {
		return w.res, err
	}
	return w.res, w.link()
}

// openRegular opens path only when it is a plain file. A stored archive lives
// next to the app's volumes, where a container could have put a link.
func openRegular(p string) (*os.File, error) {
	info, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", p)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		f.Close()
		return nil, errors.Join(err, fmt.Errorf("%s changed while it was opened", p))
	}
	return f, nil
}

type kind int

const (
	kindFile kind = iota
	kindDir
	kindLink
	kindHardLink
	kindSpecial
)

// entry is one member of an archive, whatever its format.
type entry struct {
	name string // cleaned, slash separated, never absolute or above the root
	kind kind
	exec bool
	link string // symlink target
	open func() (io.ReadCloser, error)
}

// cleanName checks an entry's name and returns it relative and clean. The
// archive root itself comes back as ".".
func cleanName(name string) (string, error) {
	if strings.ContainsRune(name, 0) || len(name) > maxPathBytes {
		return "", refuse("it holds an invalid file name")
	}
	if strings.HasPrefix(name, "/") || (len(name) >= 2 && name[1] == ':' && isLetter(name[0])) {
		return "", refuse("%s is an absolute path", quote(name))
	}
	depth := 0
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return "", refuse("%s points outside the archive", quote(name))
		}
		if len(part) > maxNameBytes {
			return "", refuse("%s is too long a name", quote(part))
		}
		if part != "" && part != "." {
			depth++
		}
	}
	if depth > maxPathDepth {
		return "", refuse("%s is nested too deeply", quote(name))
	}
	return path.Clean(name), nil
}

func isLetter(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }

// quote renders an archive's own name in a message, bounded and with control
// characters escaped.
func quote(name string) string {
	if r := []rune(name); len(r) > 120 {
		name = string(r[:120]) + "..."
	}
	return fmt.Sprintf("%q", name)
}

// scanBudget counts what one pass reads.
type scanBudget struct {
	entries int
	bytes   int64
}

func (b *scanBudget) entry() error {
	if b.entries++; b.entries > maxScanEntries {
		return refuse("it holds too many files")
	}
	return nil
}

// nameBudget counts the names a pass keeps in memory, see maxHeldNames.
type nameBudget struct{ held int }

func (b *nameBudget) hold(names ...string) error {
	for _, n := range names {
		b.held += len(n) + nameOverhead
	}
	if b.held > maxHeldNames {
		return refuse("its file names take too much memory")
	}
	return nil
}

// budgetReader fails once a tar stream unpacked past maxScanBytes, skipped
// members included, since a gzip stream has to be unpacked to be skipped.
type budgetReader struct {
	ctx context.Context
	r   io.Reader
	b   *scanBudget
}

func (r *budgetReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.r.Read(p)
	if r.b.bytes += int64(n); r.b.bytes > maxScanBytes {
		return n, refuse("it unpacks to too much data")
	}
	return n, err
}

func walkTarGz(ctx context.Context, f *os.File, fn func(entry) error) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		return refuse("the file is damaged")
	}
	defer gz.Close()
	budget := &scanBudget{}
	tr := tar.NewReader(&budgetReader{ctx: ctx, r: gz, b: budget})
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return readError(ctx, err)
		}
		if err := budget.entry(); err != nil {
			return err
		}
		e := entry{exec: h.Mode&0o111 != 0, link: h.Linkname}
		switch h.Typeflag {
		case tar.TypeXGlobalHeader:
			continue // git archive's comment, not a file
		case tar.TypeReg, tar.TypeRegA, tar.TypeGNUSparse, tar.TypeCont: //nolint:staticcheck // old archives use TypeRegA
			e.kind = kindFile
		case tar.TypeDir:
			e.kind = kindDir
		case tar.TypeSymlink:
			e.kind = kindLink
		case tar.TypeLink:
			e.kind = kindHardLink
		default:
			e.kind = kindSpecial
		}
		if e.name, err = cleanName(h.Name); err != nil {
			return err
		}
		e.open = func() (io.ReadCloser, error) { return io.NopCloser(tr), nil }
		if err := fn(e); err != nil {
			return err
		}
	}
}

// indexReader bounds what opening a zip may read, see maxZipIndex.
type indexReader struct {
	r    io.ReaderAt
	left int64
	open bool // the index was read, entry contents follow
}

func (r *indexReader) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.r.ReadAt(p, off)
	if !r.open {
		if r.left -= int64(n); r.left < 0 {
			return n, refuse("it holds too many files")
		}
	}
	return n, err
}

func walkZip(ctx context.Context, f *os.File, fn func(entry) error) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	index := &indexReader{r: f, left: maxZipIndex}
	zr, err := zip.NewReader(index, info.Size())
	if err != nil {
		return readError(ctx, err)
	}
	index.open = true
	budget := &scanBudget{}
	for _, zf := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := budget.entry(); err != nil {
			return err
		}
		// Some Windows tools write backslashes, which the format forbids.
		name := strings.ReplaceAll(zf.Name, `\`, "/")
		mode := zf.Mode()
		e := entry{exec: mode&0o111 != 0}
		switch {
		case mode.IsDir() || strings.HasSuffix(name, "/"):
			e.kind = kindDir
		case mode&fs.ModeSymlink != 0:
			e.kind = kindLink
		case mode.IsRegular():
			e.kind = kindFile
		default:
			e.kind = kindSpecial
		}
		if e.name, err = cleanName(name); err != nil {
			return err
		}
		e.open = func() (io.ReadCloser, error) {
			if zf.Flags&1 != 0 {
				return nil, refuse("it is password protected")
			}
			rc, err := zf.Open()
			if errors.Is(err, zip.ErrAlgorithm) {
				return nil, refuse("it uses a compression method that is not supported. Create it as a standard zip")
			}
			return rc, err
		}
		if err := fn(e); err != nil {
			return err
		}
	}
	return nil
}

// readError words a failed read: the context's own error, a refusal as is,
// and anything else as a damaged file.
func readError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, ErrArchive) {
		return err
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return err // the disk, not the archive
	}
	return refuse("the file is damaged (%s)", err.Error())
}

// plan is what the first pass learned: the directory that is the project root
// and the directories holding a package.json.
type plan struct {
	root     string // "" when the archive's own root is the project's
	packages map[string]bool
	names    nameBudget

	top      string // first path element shared by everything seen so far
	mixed    bool   // more than one top-level name, or a file at the top
	contents bool
}

// clutter are names left out wherever they appear.
var clutter = map[string]bool{"__MACOSX": true, ".DS_Store": true, ".git": true}

func isClutter(name string) bool {
	for _, part := range strings.Split(name, "/") {
		if clutter[part] {
			return true
		}
	}
	return false
}

func (p *plan) see(e entry) error {
	if e.name == "." || isClutter(e.name) {
		return nil
	}
	if e.kind != kindDir {
		p.contents = true
	}
	if path.Base(e.name) == "package.json" && e.kind == kindFile {
		if p.packages == nil {
			p.packages = map[string]bool{}
		}
		if dir := path.Dir(e.name); !p.packages[dir] {
			if err := p.names.hold(e.name); err != nil {
				return err
			}
			p.packages[dir] = true
		}
	}
	first, rest, nested := strings.Cut(e.name, "/")
	if p.top == "" {
		p.top = first
	}
	if first != p.top || (rest == "" && !nested && e.kind != kindDir) {
		p.mixed = true
	}
	return nil
}

func (p *plan) finish() error {
	if !p.contents {
		return refuse("it holds no files")
	}
	if !p.mixed {
		p.root = p.top
	}
	return nil
}

// skip reports whether an entry is left out. node_modules goes only next to a
// package.json, which is how it can be installed again.
func (p *plan) skip(name string) bool {
	if name == "." || name == p.root || isClutter(name) {
		return true
	}
	for i, parts := 0, strings.Split(name, "/"); i < len(parts); i++ {
		if parts[i] != "node_modules" {
			continue
		}
		dir := "."
		if i > 0 {
			dir = strings.Join(parts[:i], "/")
		}
		if p.packages[dir] {
			return true
		}
	}
	return false
}

// relative is an entry's path inside the project.
func (p *plan) relative(name string) string {
	if p.root == "" {
		return name
	}
	return strings.TrimPrefix(name, p.root+"/")
}

// isEnvFile matches .env and .env.<stage>, but not the samples a repository
// ships on purpose.
func isEnvFile(name string) bool {
	base := path.Base(name)
	if base == ".env" {
		return true
	}
	stage, ok := strings.CutPrefix(base, ".env.")
	if !ok {
		return false
	}
	for _, sample := range []string{"example", "sample", "template", "dist"} {
		if stage == sample || strings.HasSuffix(stage, "."+sample) {
			return false
		}
	}
	return true
}

// writer is the second pass: it creates what the plan keeps.
type writer struct {
	ctx    context.Context
	plan   *plan
	root   *os.Root
	limits Limits
	res    Result
	dirs   map[string]bool
	links  []entry
	names  nameBudget
	spent  int64 // since Limits.Room was last asked
}

func (w *writer) write(e entry) error {
	if w.plan.skip(e.name) {
		return nil
	}
	name := w.plan.relative(e.name)
	switch e.kind {
	case kindHardLink:
		return refuse("%s is a hard link, which is not supported", quote(name))
	case kindSpecial:
		return refuse("%s is not a file, directory or link", quote(name))
	case kindDir:
		return w.mkdir(name)
	}
	if isEnvFile(name) {
		if len(w.res.EnvFiles) < maxEnvFiles {
			w.res.EnvFiles = append(w.res.EnvFiles, name)
		}
		return nil
	}
	if e.kind == kindLink {
		return w.queueLink(name, e)
	}
	return w.file(name, e)
}

func (w *writer) count() error {
	if w.res.Entries++; w.res.Entries > w.limits.Entries {
		return refuse("it holds more than %d files", w.limits.Entries)
	}
	return w.spend(entryCost)
}

// spend counts bytes that go to disk toward the next look at the free space.
func (w *writer) spend(n int64) error {
	if w.spent += n; w.limits.Room == nil || w.spent < roomEvery {
		return nil
	}
	w.spent = 0
	if !w.limits.Room() {
		return ErrNoRoom
	}
	return nil
}

// mkdir creates name and its missing parents, each of them counted, since a
// file's path creates directories the archive never lists.
func (w *writer) mkdir(name string) error {
	if w.dirs[name] {
		return nil
	}
	if err := w.mkdir(path.Dir(name)); err != nil {
		return err
	}
	if err := w.count(); err != nil {
		return err
	}
	if err := w.names.hold(name); err != nil {
		return err
	}
	if err := w.root.Mkdir(filepath.FromSlash(name), 0o755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return refuse("%s is both a file and a directory", quote(name))
		}
		return err
	}
	w.dirs[name] = true
	return nil
}

func (w *writer) file(name string, e entry) error {
	if w.dirs[name] {
		return refuse("%s is both a file and a directory", quote(name))
	}
	if err := w.mkdir(path.Dir(name)); err != nil {
		return err
	}
	if err := w.count(); err != nil {
		return err
	}
	src, err := e.open()
	if err != nil {
		return readError(w.ctx, err)
	}
	defer src.Close()

	local := filepath.FromSlash(name)
	// An archive that was appended to holds a name twice, and the last one
	// counts. No link exists yet, so this never writes through one.
	if err := w.root.Remove(local); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	perm := os.FileMode(0o644)
	if e.exec {
		perm = 0o755
	}
	dst, err := w.root.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	err = w.copy(dst, src)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	return err
}

// copy counts bytes as they are written: the size an archive declares is not
// evidence of what it unpacks to.
func (w *writer) copy(dst io.Writer, src io.Reader) error {
	buf := make([]byte, 128<<10)
	for {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			if w.res.Bytes += int64(n); w.res.Bytes > w.limits.Bytes {
				return refuse("it unpacks to more than %d MB, the most this server accepts now", w.limits.Bytes>>20)
			}
			if _, err := dst.Write(buf[:n]); err != nil {
				return err
			}
			if err := w.spend(int64(n)); err != nil {
				return err
			}
		}
		if errors.Is(rerr, io.EOF) {
			return nil
		}
		if rerr != nil {
			return readError(w.ctx, rerr)
		}
	}
}

func (w *writer) queueLink(name string, e entry) error {
	if err := w.count(); err != nil {
		return err
	}
	target := e.link
	if target == "" {
		src, err := e.open()
		if err != nil {
			return readError(w.ctx, err)
		}
		defer src.Close()
		raw, err := io.ReadAll(io.LimitReader(src, maxLinkTarget+1))
		if err != nil {
			return readError(w.ctx, err)
		}
		target = string(raw)
	}
	if target == "" || len(target) > maxLinkTarget || strings.ContainsRune(target, 0) {
		return refuse("the link %s has an invalid target", quote(name))
	}
	if path.IsAbs(target) || !filepath.IsLocal(filepath.FromSlash(path.Join(path.Dir(name), target))) {
		return refuse("the link %s points outside the project", quote(name))
	}
	if err := w.names.hold(name, target); err != nil {
		return err
	}
	w.links = append(w.links, entry{name: name, link: target})
	return nil
}

// link creates the symlinks once every file is written, so nothing is ever
// written through one, then resolves each. The check in queueLink reads the
// target as text; two links together can still climb out (a -> x/.. through
// x -> b/c), and only following them shows it. The file system alone cannot
// say either: it stops at a missing directory, which may exist later.
func (w *writer) link() error {
	for _, l := range w.links {
		if err := w.mkdir(path.Dir(l.name)); err != nil {
			return err
		}
		if err := w.root.Symlink(l.link, filepath.FromSlash(l.name)); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return refuse("%s appears more than once", quote(l.name))
			}
			return err
		}
	}
	targets := make(map[string]string, len(w.links))
	for _, l := range w.links {
		targets[l.name] = l.link
	}
	steps := 0
	for _, l := range w.links {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		if !staysInside(l.name, targets, &steps) {
			return refuse("the link %s points outside the project", quote(l.name))
		}
		if _, err := w.root.Stat(filepath.FromSlash(l.name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return refuse("the link %s points outside the project", quote(l.name))
		}
	}
	return nil
}

// staysInside follows name through links (path to target) and reports whether
// it never climbs above the root. An element that does not exist counts as a
// directory. steps adds up over all calls, see maxLinkSteps.
func staysInside(name string, links map[string]string, steps *int) bool {
	var at []string
	rest := strings.Split(name, "/")
	for hops := 0; len(rest) > 0; {
		if *steps++; *steps > maxLinkSteps {
			return false
		}
		part := rest[0]
		rest = rest[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if len(at) == 0 {
				return false
			}
			at = at[:len(at)-1]
			continue
		}
		at = append(at, part)
		target, ok := links[strings.Join(at, "/")]
		if !ok {
			continue
		}
		if hops++; hops > maxLinkHops {
			return false
		}
		at = at[:len(at)-1]
		rest = append(strings.Split(target, "/"), rest...)
	}
	return true
}
