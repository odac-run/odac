package appmgr

// Apps deployed from an uploaded archive. Transfer and deploy are two steps:
// app.source.fetch brings the archive to this server and says what it holds,
// then app.create or app.redeploy names it by id. A build that fails can
// therefore be retried without sending the file again.
//
//	<apps>/.uploads/<id>/          a fetched archive no app runs yet
//	<apps>/.uploads/build-<id>/    the unpacked copy one build works on
//	<apps>/<app>/.source/<sha256>.<format>  the running version's archive
//
// No app name starts with a dot, so .uploads never collides with one.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"odac/internal/api"
	"odac/internal/applog"
	"odac/internal/backup/plainfile"
	"odac/internal/docker"
	"odac/internal/report"
	"odac/internal/source"
)

const (
	uploadsDir   = ".uploads" // under the apps directory
	keptDir      = ".source"  // under the app's directory
	stagedFile   = "archive"
	stagedMeta   = "meta.json"
	buildTreePfx = "build-"

	// uploadKey is the record member, and the build summary's, that says
	// which file an uploaded app runs.
	uploadKey = "upload"

	// sourceTTL is how long a fetched archive waits for its deploy.
	sourceTTL = time.Hour
	// sourceSweepEvery is how often expired ones are looked for.
	sourceSweepEvery = 10 * time.Minute
	// diskReserve stays free on the apps' disk whatever is uploaded.
	diskReserve = 512 << 20
	// maxFetches bounds the downloads running at once.
	maxFetches = 4
	// maxFileName bounds the uploaded file's reported name, in bytes.
	maxFileName = 255
)

// Failure codes of app.source.fetch, a closed set the Cloud words for the user.
const (
	SourceInvalid      = "bad_request"
	SourceUnavailable  = "unavailable"  // no edge is configured
	SourceBusy         = "busy"         // too many downloads, or this one runs
	SourceDisk         = "disk"         // not enough space, or a write failed
	SourceTransfer     = "transfer"     // did not arrive; `edge` has its code
	SourceArchive      = "archive"      // damaged or refused
	SourceUnrecognized = "unrecognized" // nothing the builder can build
)

// SourceFetcher downloads one upload from the edge (*source.Fetcher).
type SourceFetcher interface {
	Fetch(ctx context.Context, id, token string, size int64, dst string) (sha256 string, err error)
}

// SourceFetchPayload carries app.source.fetch's arguments. There is no address
// among them: the server knows its edge.
type SourceFetchPayload struct {
	ID    string // the upload's id at the edge, and the source's id here
	Token string
	Size  int64
	File  string // the name the user's file had, for display
}

// stagedSource describes a fetched archive, stored beside it as meta.json.
type stagedSource struct {
	ID       string        `json:"id"`
	File     string        `json:"file"`
	Format   source.Format `json:"format"`
	Size     int64         `json:"size"`
	SHA256   string        `json:"sha256"`
	Strategy string        `json:"strategy"`
	EnvFiles []string      `json:"envFiles,omitempty"`
}

func (s stagedSource) reply() map[string]any {
	out := map[string]any{
		"source": s.ID, "file": s.File, "format": string(s.Format),
		"size": s.Size, "sha256": s.SHA256, "strategy": s.Strategy,
	}
	if len(s.EnvFiles) > 0 {
		out["envFiles"] = s.EnvFiles
	}
	return out
}

// record is what the app record and the build summary keep of it.
func (s stagedSource) record() map[string]any {
	return map[string]any{
		"file": s.File, "format": string(s.Format), "size": float64(s.Size), "sha256": s.SHA256,
	}
}

var sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// uploadRow re-validates a stored upload member before it is sent or used, nil
// when it is not one: the record and the summaries can be edited by hand, and
// the hash and format become a file name.
func uploadRow(v any) map[string]any {
	m, _ := v.(map[string]any)
	sha, _ := m["sha256"].(string)
	format, _ := m["format"].(string)
	size, _ := jsNumber(m["size"])
	if !sha256RE.MatchString(sha) || !validFormat(source.Format(format)) || size <= 0 {
		return nil
	}
	file, _ := m["file"].(string)
	return map[string]any{"file": cleanFileName(file), "format": format, "size": size, "sha256": sha}
}

func validFormat(f source.Format) bool { return f == source.Zip || f == source.TarGz }

// cleanFileName makes the browser's file name safe to show: no directories, no
// control characters, bounded.
func cleanFileName(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, name)
	for len(name) > maxFileName {
		_, n := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-n]
	}
	return name
}

func (m *Manager) uploadsPath() string { return filepath.Join(m.appsPath(), uploadsDir) }

// holdUpload marks an entry of the uploads directory as in use, so neither the
// sweep nor a second operation takes it.
func (m *Manager) holdUpload(entry string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uploadsHeld[entry] {
		return false
	}
	m.uploadsHeld[entry] = true
	return true
}

func (m *Manager) releaseUpload(entry string) {
	m.mu.Lock()
	delete(m.uploadsHeld, entry)
	m.mu.Unlock()
}

func sourceFailure(code string, message any) *api.Result {
	return res(false, message, map[string]any{"code": code})
}

// FetchSource is app.source.fetch: download an uploaded archive, check it and
// say what it holds. Nothing is created. An archive the builder would not
// recognize is refused here, so no app ever exists for it.
func (m *Manager) FetchSource(p SourceFetchPayload) *api.Result {
	if !source.ValidID(p.ID) || !source.ValidToken(p.Token) || p.Size <= 0 {
		return sourceFailure(SourceInvalid, __("Invalid upload request."))
	}
	if m.deps.Sources == nil {
		return sourceFailure(SourceUnavailable, __("This server is not set up to receive uploads."))
	}
	if !m.holdUpload(p.ID) {
		return sourceFailure(SourceBusy, __("This upload is already being processed."))
	}
	defer m.releaseUpload(p.ID)

	// The token works once, so a command the Cloud repeats because it missed
	// the answer gets the same answer.
	if staged, err := m.readStaged(p.ID); err == nil {
		return res(true, __("Upload received."), staged.reply())
	}

	m.mu.Lock()
	busy := m.fetches >= maxFetches
	if !busy {
		m.fetches++
	}
	m.mu.Unlock()
	if busy {
		return sourceFailure(SourceBusy, __("This server is receiving other uploads. Try again in a moment."))
	}
	defer func() {
		m.mu.Lock()
		m.fetches--
		m.mu.Unlock()
	}()

	m.log.Log("Receiving upload %s (%d bytes)", p.ID, p.Size)
	staged, err := m.stageSource(context.Background(), p)
	if err != nil {
		m.log.Error("Upload %s failed: %s", p.ID, err.Error())
		if reason := uploadFailure(err); reason != "" {
			report.InstallFailed(reason)
		}
		os.RemoveAll(filepath.Join(m.uploadsPath(), p.ID))
		return fetchFailure(err)
	}
	m.log.Log("Upload %s received: %s project", p.ID, staged.Strategy)
	return res(true, __("Upload received."), staged.reply())
}

var (
	errNoSpace      = errors.New("not enough free disk space")
	errUnrecognized = errors.New("unrecognized project")
)

func fetchFailure(err error) *api.Result {
	var transfer *source.TransferError
	switch {
	case errors.As(err, &transfer):
		data := map[string]any{"code": SourceTransfer}
		if transfer.Code != "" {
			data["edge"] = transfer.Code
		}
		return res(false, __("The upload did not arrive: %s", err.Error()), data)
	case errors.Is(err, source.ErrArchive):
		return sourceFailure(SourceArchive, __("The file cannot be deployed: %s", err.Error()))
	case errors.Is(err, errUnrecognized):
		return sourceFailure(SourceUnrecognized, __("Could not detect the project type. Add a Dockerfile, package.json, index.html or another supported project file at the top level."))
	case errors.Is(err, errNoSpace):
		return sourceFailure(SourceDisk, __("There is not enough free disk space on the server for this upload."))
	}
	return sourceFailure(SourceDisk, __("The server could not store the upload: %s", err.Error()))
}

// diskRoom is what may still be written to the disk holding dir: the free space
// less diskReserve and what running downloads were promised. ok is false when
// the disk cannot be measured.
func (m *Manager) diskRoom(dir string) (room uint64, ok bool) {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	return m.diskRoomLocked(dir)
}

func (m *Manager) diskRoomLocked(dir string) (room uint64, ok bool) {
	free, _, ok := m.diskFree(dir)
	if taken := m.fetchBytes + diskReserve; ok && free > taken {
		return free - taken, true
	}
	return 0, ok
}

// reserveFetch promises a download its space, so that several at once cannot
// each take the same free bytes. release gives it back.
func (m *Manager) reserveFetch(dir string, size uint64) (release func(), err error) {
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	if room, ok := m.diskRoomLocked(dir); ok && room < size {
		return nil, errNoSpace
	}
	m.fetchBytes += size
	return func() {
		m.diskMu.Lock()
		m.fetchBytes -= size
		m.diskMu.Unlock()
	}, nil
}

// stageSource downloads, checks and describes one upload.
func (m *Manager) stageSource(ctx context.Context, p SourceFetchPayload) (stagedSource, error) {
	var out stagedSource
	dir := filepath.Join(m.uploadsPath(), p.ID)
	// What an interrupted attempt left cannot be resumed.
	if err := os.RemoveAll(dir); err != nil {
		return out, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return out, err
	}
	release, err := m.reserveFetch(dir, uint64(p.Size))
	if err != nil {
		return out, err
	}
	archive := filepath.Join(dir, stagedFile)
	sum, err := m.deps.Sources.Fetch(ctx, p.ID, p.Token, p.Size, archive)
	release() // what arrived is on the disk now
	if err != nil {
		return out, err
	}
	format, err := source.Detect(archive)
	if err != nil {
		return out, err
	}

	// Unpacked once here only to look: every build starts from its own copy.
	tree, res, err := m.unpack(ctx, archive)
	defer m.dropTree(tree)
	if err != nil {
		return out, err
	}
	strategy := docker.ProjectStrategy(tree)
	if strategy == "" {
		return out, errUnrecognized
	}
	out = stagedSource{
		ID: p.ID, File: cleanFileName(p.File), Format: format, Size: p.Size,
		SHA256: sum, Strategy: strategy, EnvFiles: res.EnvFiles,
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return out, err
	}
	// Written last: a directory without it is an unfinished download.
	return out, os.WriteFile(filepath.Join(dir, stagedMeta), raw, 0o600)
}

func (m *Manager) readStaged(id string) (stagedSource, error) {
	var out stagedSource
	raw, err := os.ReadFile(filepath.Join(m.uploadsPath(), id, stagedMeta))
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	if out.ID != id || !sha256RE.MatchString(out.SHA256) || !validFormat(out.Format) {
		return out, errors.New("malformed source description")
	}
	return out, nil
}

// unpack extracts archive into a fresh tree of its own. The caller drops the
// tree with dropTree, also when err is set.
func (m *Manager) unpack(ctx context.Context, archive string) (string, source.Result, error) {
	entry := buildTreePfx + generateRuntimeID("")
	tree := filepath.Join(m.uploadsPath(), entry)
	m.holdUpload(entry)
	if err := os.MkdirAll(tree, 0o700); err != nil {
		return tree, source.Result{}, err
	}
	limits := source.DefaultLimits
	limits.Room = func() bool {
		room, ok := m.diskRoom(tree)
		return !ok || room > 0
	}
	if !limits.Room() {
		return tree, source.Result{}, errNoSpace
	}
	res, err := source.Extract(ctx, archive, tree, limits)
	if errors.Is(err, source.ErrNoRoom) {
		err = errNoSpace
	}
	return tree, res, err
}

func (m *Manager) dropTree(tree string) {
	if tree == "" {
		return
	}
	if err := os.RemoveAll(tree); err != nil {
		m.log.Error("Could not remove the build directory %s: %s", tree, err.Error())
	}
	m.releaseUpload(filepath.Base(tree))
}

// SweepSources removes fetched archives no deploy used within sourceTTL and
// trees a crash left behind. Age decides, not "unknown to this process": during
// an update the outgoing server may still be downloading or building here.
func (m *Manager) SweepSources() {
	root := m.uploadsPath()
	entries, err := os.ReadDir(root)
	if err != nil {
		return // nothing was ever uploaded
	}
	for _, entry := range entries {
		dir := filepath.Join(root, entry.Name())
		if !m.holdUpload(entry.Name()) {
			continue
		}
		// Held first: an operation that just ended may have made it fresh.
		if time.Since(lastWrite(dir)) < sourceTTL {
			m.releaseUpload(entry.Name())
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			m.log.Error("Could not remove the unused upload %s: %s", entry.Name(), err.Error())
		} else {
			m.log.Log("Removed the unused upload %s", entry.Name())
		}
		m.releaseUpload(entry.Name())
	}
}

// lastWrite is the newest modification time of dir and its direct children.
func lastWrite(dir string) time.Time {
	var newest time.Time
	if info, err := os.Lstat(dir); err == nil {
		newest = info.ModTime()
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	return newest
}

// sweepSourcesDue starts a sweep when the last one is sourceSweepEvery ago. It
// rides the one-second pulse, so it only reads the clock.
func (m *Manager) sweepSourcesDue(now time.Time) {
	m.mu.Lock()
	due := now.Sub(m.sourcesSwept) >= sourceSweepEvery
	if due {
		m.sourcesSwept = now
	}
	m.mu.Unlock()
	if due {
		m.spawn(m.SweepSources)
	}
}

// keptArchive is where an app's archive of one version is stored.
func keptArchive(appDir string, upload map[string]any) string {
	sha, _ := upload["sha256"].(string)
	format, _ := upload["format"].(string)
	return filepath.Join(appDir, keptDir, sha+"."+format)
}

// createFromUpload deploys a new app from a fetched archive.
func (m *Manager) createFromUpload(caller api.Caller, cfg map[string]any) *api.Result {
	// The archive is the operator's, and its id is no secret an app could not
	// come by, so an app holding app.create gets no way to run it.
	if !caller.Root {
		return res(false, __("An app may not deploy an uploaded file."))
	}
	if jsTruthy(cfg["dev"]) {
		return res(false, __("Development mode needs a git repository. An uploaded app has no source directory to edit."))
	}
	spec, refusal := m.parseBuiltApp(cfg)
	if refusal != nil {
		return refusal
	}
	id, _ := cfg["source"].(string)
	src, refusal := m.stagedCodeSource(spec.name, id, nil)
	if refusal != nil {
		return refusal
	}
	return m.createBuilt(caller, spec, src)
}

// uploadRedeployRefusal validates a redeploy of an uploaded app.
func uploadRedeployRefusal(payload RedeployPayload) *api.Result {
	if payload.URL != "" || payload.Branch != "" || payload.CommitSha != "" {
		return res(false, __("This app is deployed from an uploaded file and has no repository."))
	}
	return nil
}

// redeployUploadSource is the code of an uploaded app's next build: the fetched
// archive the payload names, or the running version's own.
func (m *Manager) redeployUploadSource(name string, app map[string]any, payload RedeployPayload) (*codeSource, *api.Result) {
	running := uploadRow(app[uploadKey])
	if payload.Source != "" {
		return m.stagedCodeSource(name, payload.Source, running)
	}
	missing := func() (*codeSource, *api.Result) {
		return nil, res(false, __("The uploaded file of the running version is not kept on this server anymore. Upload it again to deploy it."), map[string]any{"code": "source_missing"})
	}
	if running == nil {
		return missing()
	}
	archive, err := m.takeArchive(name, running)
	if err != nil {
		m.log.Error("The kept archive of %s cannot be built: %s", name, err.Error())
		m.dropTree(filepath.Dir(archive))
		if storageFailure(err) == report.InstallDiskSpace {
			return nil, sourceFailure(SourceDisk, __("There is not enough free disk space on the server for this deploy."))
		}
		return missing()
	}
	src := m.archiveSource(name, archive, running)
	dropTree := src.close
	src.close = func() {
		dropTree()
		m.dropTree(filepath.Dir(archive))
	}
	return src, nil
}

// stagedCodeSource builds the fetched archive id. running is the version it
// replaces, nil for a new app.
func (m *Manager) stagedCodeSource(name, id string, running map[string]any) (*codeSource, *api.Result) {
	gone := func() (*codeSource, *api.Result) {
		return nil, res(false, __("The uploaded file is not on this server anymore. Upload it again."), map[string]any{"code": "source_missing"})
	}
	if !source.ValidID(id) {
		return gone()
	}
	if !m.holdUpload(id) {
		return nil, busyRefusal(__("This upload is already being processed."))
	}
	staged, err := m.readStaged(id)
	if err != nil {
		m.releaseUpload(id)
		return gone()
	}

	appDir := filepath.Join(m.appsPath(), name)
	stagedDir := filepath.Join(m.uploadsPath(), id)
	archive := filepath.Join(stagedDir, stagedFile)
	upload := staged.record()
	stored, keep := false, false

	src := m.archiveSource(name, archive, upload)
	dropTree := src.close
	// Stored before the container changes: a full disk must fail the deploy
	// while the old version still runs.
	src.built = func() error {
		if err := storeArchive(archive, appDir, upload); err != nil {
			return err
		}
		stored = true
		return nil
	}
	live := src.live
	src.live = func() {
		keep = true
		live()
		if err := os.RemoveAll(stagedDir); err != nil {
			m.log.Error("Could not remove the deployed upload %s: %s", id, err.Error())
		}
	}
	// A recorded app that did not start is started again by the pulse, and
	// can be built again, so it keeps its archive.
	src.failed = func(recorded bool) { keep = recorded }
	src.close = func() {
		dropTree()
		if stored && !keep && (running == nil || running["sha256"] != upload["sha256"]) {
			removeArchive(appDir, upload)
		}
		// A failed deploy can be retried with the file for sourceTTL from
		// now, however long the build took. Gone already when it is live.
		now := time.Now()
		_ = os.Chtimes(stagedDir, now, now)
		m.releaseUpload(id)
	}
	return src, nil
}

// archiveSource unpacks archive for one build and describes it by upload.
func (m *Manager) archiveSource(name, archive string, upload map[string]any) *codeSource {
	tree := ""
	return &codeSource{
		typ: typeUpload, strategy: "upload-app", step: "unpack",
		prepare: func(log *applog.BuildControl) (string, error) {
			log.StartPhase("unpack")
			var err error
			var res source.Result
			if tree, res, err = m.unpack(context.Background(), archive); err != nil {
				return "", err
			}
			io.WriteString(log, "[Source] Unpacked "+itoa(res.Entries)+" files and directories.\n")
			if len(res.EnvFiles) > 0 {
				io.WriteString(log, "[Source] Left out "+strings.Join(res.EnvFiles, ", ")+": set these values as the app's environment variables.\n")
			}
			log.EndPhase("unpack", true)
			return tree, nil
		},
		describe:  func(app map[string]any) { app[uploadKey] = upload },
		summarize: func(log *applog.BuildControl) { log.SetMetadata(uploadKey, upload) },
		live:      func() { m.pruneArchives(name, upload) },
		close:     func() { m.dropTree(tree) },
	}
}

// The app's directory can be one of its volumes, so its container may swap
// .source for a link at any moment. Everything below goes through an os.Root on
// the app's directory, which such a link cannot leave.

// storeArchive copies the archive at src into the app's directory. A link would
// share the file with the staged upload, which a retry still builds.
func storeArchive(src, appDir string, upload map[string]any) error {
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(appDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if info, err := root.Lstat(keptDir); err == nil && !info.IsDir() {
		if err := root.Remove(keptDir); err != nil {
			return err
		}
	}
	if err := root.MkdirAll(keptDir, 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	// Renamed into place: a redeploy of the running version's own file must not
	// lose the kept one to a full disk.
	dst := keptArchive("", upload)
	tmp := dst + ".tmp-" + generateRuntimeID("")
	out, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = root.Rename(tmp, dst)
	}
	if err != nil {
		root.Remove(tmp)
	}
	return err
}

// takeArchive copies the running version's archive to where only ODAC writes,
// checks that copy against the record and returns its path. Checking the kept
// file itself would leave its container time to change it before it is unpacked.
// The caller drops the directory it lies in with dropTree, also on an error.
func (m *Manager) takeArchive(name string, running map[string]any) (string, error) {
	entry := buildTreePfx + generateRuntimeID("")
	archive := filepath.Join(m.uploadsPath(), entry, stagedFile)
	m.holdUpload(entry)
	if err := os.MkdirAll(filepath.Dir(archive), 0o700); err != nil {
		return archive, err
	}
	in, err := plainfile.OpenBelow(m.appsPath(), filepath.Join(name, keptArchive("", running)))
	if err != nil {
		return archive, err
	}
	defer in.Close()
	out, err := os.OpenFile(archive, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return archive, err
	}
	size, _ := jsNumber(running["size"])
	if room, ok := m.diskRoom(filepath.Dir(archive)); ok && room < uint64(size) {
		out.Close()
		return archive, errNoSpace
	}
	hash := sha256.New()
	// One byte more than recorded is already another file.
	_, err = io.Copy(io.MultiWriter(out, hash), io.LimitReader(in, int64(size)+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && hex.EncodeToString(hash.Sum(nil)) != running["sha256"] {
		err = errors.New("the kept archive is not the one this app runs")
	}
	return archive, err
}

// removeArchive removes one archive from the app's directory, and the
// directories when nothing else is in them: they may hold volumes, or what an
// earlier app of the name left.
func removeArchive(appDir string, upload map[string]any) {
	root, err := os.OpenRoot(appDir)
	if err != nil {
		return
	}
	root.Remove(keptArchive("", upload))
	root.Remove(keptDir)
	root.Close()
	os.Remove(appDir)
}

// pruneArchives keeps only the archive of the version now running.
func (m *Manager) pruneArchives(name string, running map[string]any) {
	root, err := os.OpenRoot(filepath.Join(m.appsPath(), name))
	if err != nil {
		return
	}
	defer root.Close()
	if info, err := root.Lstat(keptDir); err != nil || !info.IsDir() {
		return
	}
	kept, err := root.OpenRoot(keptDir)
	if err != nil {
		return
	}
	defer kept.Close()
	entries, err := fs.ReadDir(kept.FS(), ".")
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.Name() == filepath.Base(keptArchive("", running)) {
			continue
		}
		if err := kept.RemoveAll(e.Name()); err != nil {
			m.log.Error("Could not remove the previous archive of %s: %s", name, err.Error())
		}
	}
}
