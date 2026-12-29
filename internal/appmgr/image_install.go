package appmgr

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"odac/internal/api"
	"odac/internal/diskspace"
	"odac/internal/docker"
	"odac/internal/imageref"
	"odac/internal/report"
)

// Installing an app from a public image nobody vetted for ODAC. Its record is
// an ordinary `container` app whose origin says where it came from; what the
// image declares about itself is untrusted (see docker.InstallImage).

const (
	typeImage   = "image"
	originKey   = "origin"
	originImage = "image"

	// reasonStart is the one failure reason that is not about the image.
	reasonStart = "start"
)

// refuseImage is a refused install: a sentence for people and the closed
// reason the dashboard keys on.
func refuseImage(reason, message string) *api.Result {
	return res(false, message, map[string]any{"reason": reason})
}

// installFailure words a failed install. The engine's own text stays in the
// app's build log.
func installFailure(err error) *api.Result {
	reason := reasonStart
	var refusal *docker.ImageError
	if errors.As(err, &refusal) {
		reason = refusal.Reason
	}
	message := __("Failed to start app container. Check logs for details.")
	switch reason {
	case docker.ImageInvalid:
		message = __("A local image with this name is already used by another app.")
	case docker.ImageRegistry:
		message = __("The registry could not be reached or refused the request. Try again later.")
	case docker.ImageNotFound:
		message = __("The image was not found, or it is private. Check its name and tag.")
	case docker.ImageRateLimited:
		message = __("The registry's pull limit is reached. Try again later.")
	case docker.ImagePlatform:
		message = __("The image has no version for this server's CPU architecture.")
	case docker.ImageTooLarge:
		message = __("The image's metadata is too large to be installed safely.")
	case docker.ImageDisk:
		message = __("There is not enough free disk space for this image.")
	case docker.ImageTimeout:
		message = __("Downloading the image took too long.")
	}
	return refuseImage(reason, message)
}

// createFromImage installs {type: "image", image, name, env}. Nothing else of
// the payload is read: ports and volumes come from the image, and what they
// miss the operator adds on the installed app.
func (m *Manager) createFromImage(caller api.Caller, cfg map[string]any) *api.Result {
	input, _ := cfg["image"].(string)
	ref, err := imageref.Parse(input)
	switch {
	case errors.Is(err, imageref.ErrRegistry):
		return refuseImage(docker.ImageInvalid, __("Images can only be installed from %s.", strings.Join(imageref.Registries, ", ")))
	case errors.Is(err, imageref.ErrDigest):
		return refuseImage(docker.ImageInvalid, __("Images pinned by digest are not supported yet. Use a tag."))
	case errors.Is(err, imageref.ErrLocal):
		return refuseImage(docker.ImageInvalid, __("This name is reserved for images built on this server."))
	case err != nil:
		return refuseImage(docker.ImageInvalid, __("This is not a valid image name."))
	}
	image := ref.String()
	if !m.deps.Docker.Available() {
		report.InstallFailed(report.InstallEngine)
		return refuseImage(reasonStart, __("Docker is not available."))
	}

	name, _ := cfg["name"].(string)
	if name == "" {
		base := strings.Trim(nonNameCharsRE.ReplaceAllString(ref.Name(), "-"), "-")
		m.cfg.View(func() { name = m.generateUniqueNameLocked(base[:min(len(base), 50)]) })
	}
	if !validAppName(name) {
		return res(false, __("Invalid app name."))
	}
	if refusal := m.lockNewName(name); refusal != nil {
		return refusal
	}
	defer m.unlockCreating(name)
	appDir := filepath.Join(m.appsPath(), name)
	if refusal := appBindRefusal(caller, appDir, nil, nil); refusal != "" {
		return res(false, refusal)
	}
	newDir := !leftBehind(appDir)

	logger := m.getLoggerInstance(name)
	m.deps.Docker.RegisterBuildLogger(name, logger)
	defer m.deps.Docker.UnregisterBuildLogger(name)
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		report.InstallFailed(storageFailure(err))
		return res(false, err.Error())
	}
	if err := logger.Init(); err != nil {
		report.InstallFailed(storageFailure(err))
		return res(false, err.Error())
	}
	logCtrl, err := logger.NewBuildStream(generateRuntimeID("build"), map[string]any{
		"image":    image,
		"strategy": "image-app",
	})
	if err != nil {
		report.InstallFailed(storageFailure(err))
		return res(false, err.Error())
	}

	userEnv, _ := cfg["env"].(map[string]any)
	var idNum float64
	held := false
	m.cfg.Mutate(func() {
		idNum = m.getNextIDLocked()
		// Held before the record is visible, like a built app's.
		if held = m.reserveProcessing(idNum); !held {
			return
		}
		// No `volumes` yet: a record without them is an install that has
		// not finished, so a crash in the middle resumes as one.
		m.apps = append(m.apps, map[string]any{
			"id":      idNum,
			"name":    name,
			"type":    "container",
			originKey: originImage,
			"image":   image,
			"ports":   []any{},
			"env":     m.mergeRecipeEnv(map[string]any{}, userEnv, name),
			"active":  true,
			"created": nowMs(),
			"status":  "installing",
		})
		m.saveAppsLocked()
	})
	if !held {
		logCtrl.Finalize(false)
		return res(false, __("App %s is already being processed.", name))
	}
	// Held until a failed install's record is gone: in between, a listing
	// would report the app as stopped.
	defer m.unlockProcessing(idNum)
	m.reportHeld(idNum)
	m.hubTrigger("app.list")

	m.clog.Log("createFromImage: Installing %s from %s", name, image)
	err = m.runHeld(idNum, logCtrl)
	if m.appDeleted(idNum) {
		// The delete owns the clean-up, and the name may be taken again.
		logCtrl.Finalize(false)
		return refuseImage(reasonStart, __("App %s was deleted while it was being installed.", name))
	}
	if err == nil {
		logCtrl.Finalize(true)
		m.hubTrigger("app.list")
		return res(true, __("App %s created successfully.", name))
	}

	m.clog.Error("createFromImage: Failed to install %s: %s", name, err.Error())
	if reason := m.namedImageFailure(err); reason != "" {
		report.InstallFailed(reason)
	}
	m.cfg.Mutate(func() {
		kept := make([]map[string]any, 0, len(m.apps))
		for _, app := range m.apps {
			if app["id"] != idNum {
				kept = append(kept, app)
			}
		}
		m.apps = kept
		m.saveAppsLocked()
	})
	m.deps.Docker.Remove(name)
	if newDir {
		// All of it is this attempt's, and a leftover would refuse an app
		// caller's retry.
		if rmErr := os.RemoveAll(appDir); rmErr != nil {
			m.clog.Error("createFromImage: Could not remove %s: %s", appDir, rmErr.Error())
		}
	}
	logCtrl.Finalize(false)
	m.hubTrigger("app.list")
	return installFailure(err)
}

// prepareUnvettedImage makes the image of an app installed by name ready to
// start. Every start checks it, since the tag may resolve to another image by
// then; the first one also adds the volumes the image declares.
func (m *Manager) prepareUnvettedImage(id any, name, image string, install bool, log io.Writer) ([]docker.Mount, error) {
	info, err := m.deps.Docker.InstallImage(image, docker.InstallOptions{
		Fresh:     install,
		Shared:    m.imageInUse(id, image),
		Log:       log,
		Cancelled: func() bool { return m.appDeleted(id) },
	})
	if err != nil || !install || m.appDeleted(id) {
		return nil, err
	}

	note := func(message string) {
		m.log.Log("App %s: %s", name, message)
		if log != nil {
			fmt.Fprintln(log, message)
		}
	}
	if info.RefusedVolumes > 0 {
		note(fmt.Sprintf("%d volume path(s) the image declares cannot be mounted and were left out. Data written there is lost when the container is recreated.", info.RefusedVolumes))
	}
	mounts, err := m.installVolumes(name, info)
	if err != nil {
		return nil, err
	}
	if len(mounts) > 0 {
		if err := m.deps.Docker.SeedVolumes(name, image, mounts); err != nil {
			// Mounting an unseeded directory would hide the image's files.
			m.log.Error("App %s: could not prepare its volumes: %s", name, shortError(err))
			note("The image's volumes could not be prepared, so none is mounted. Add volumes by hand to keep data when the container is recreated.")
			mounts = nil
		} else {
			note(fmt.Sprintf("Added %d volume(s) the image declares.", len(mounts)))
		}
	}

	m.cfg.Mutate(func() {
		app := m.getLocked(id)
		if app == nil {
			return
		}
		// The operator may have set volumes while the image came down: theirs
		// stay, and win where both name one path.
		volumes, _ := app["volumes"].([]any)
		volumes = append([]any{}, volumes...)
		set := toMounts(volumes)
		for _, mount := range mounts {
			if !slices.ContainsFunc(set, func(own docker.Mount) bool {
				return strings.TrimSuffix(own.Container, ":ro") == mount.Container
			}) {
				volumes = append(volumes, map[string]any{"host": mount.Host, "container": mount.Container})
			}
		}
		mounts = toMounts(volumes)
		m.setLocked(id, map[string]any{"volumes": volumes})
	})
	return mounts, nil
}

// installVolumes creates the host directory of each declared volume.
func (m *Manager) installVolumes(name string, info docker.InstalledImage) ([]docker.Mount, error) {
	if len(info.Volumes) == 0 {
		return nil, nil
	}
	appDir := filepath.Join(m.appsPath(), name)
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		return nil, err
	}
	// The engine copies the image's files into them, at most all of it.
	if free, _, ok := diskspace.Of(appDir); ok && info.Size > 0 && free < uint64(info.Size)+diskReserve {
		return nil, &docker.ImageError{Reason: docker.ImageDisk, Err: errors.New("not enough space for the image's volumes")}
	}
	mounts := make([]docker.Mount, 0, len(info.Volumes))
	for _, target := range info.Volumes {
		dir := filepath.Join(appDir, volumeDirName(target))
		if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("volume directory %s is not a directory", filepath.Base(dir))
		}
		mounts = append(mounts, docker.Mount{Host: dir, Container: target})
	}
	return mounts, nil
}

// volumeDirName is the host directory of a declared volume. It is derived
// from the path, so a reinstall finds its data whatever else the image
// declares by then, but carries none of the image's text.
func volumeDirName(target string) string {
	sum := sha256.Sum256([]byte(target))
	return "data-" + hex.EncodeToString(sum[:6])
}

// imageInUse reports whether an app other than id runs the same reference.
func (m *Manager) imageInUse(id any, image string) bool {
	used := false
	m.cfg.View(func() {
		self := m.getLocked(id)
		for _, app := range m.apps {
			other, _ := app["image"].(string)
			if other != "" && (self == nil || app["id"] != self["id"]) && sameReference(other, image) {
				used = true
				return
			}
		}
	})
	return used
}

// imageBackoff is the wait before the pulse tries an installed app's image
// again, the last step repeating.
var imageBackoff = []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute}

// imageRetry is how often in a row an app's image failed, and when the pulse
// may start the app again.
type imageRetry struct {
	failures int
	at       time.Time
}

// stopRetrying keeps the check pulse, which starts an active app again every
// second, from turning each try into a download. An app whose image was refused
// for good, or whose install did not finish, is turned off. An installed one may
// only have met a rate limit or a registry that is down, so it stays active and
// is tried less and less often. The operator's start always tries at once.
func (m *Manager) stopRetrying(id any, install bool, err error) {
	var refusal *docker.ImageError
	if !errors.As(err, &refusal) {
		return
	}
	if install || refusal.Reason == docker.ImagePlatform || refusal.Reason == docker.ImageTooLarge {
		m.log.Error("App %s is stopped: its image was refused (%s)", jsString(id), refusal.Reason)
		m.set(id, map[string]any{"active": false})
		m.proxySync()
		return
	}
	key, ok := id.(float64)
	if !ok {
		return
	}
	m.mu.Lock()
	retry := m.imageRetries[key]
	wait := imageBackoff[min(retry.failures, len(imageBackoff)-1)]
	m.imageRetries[key] = imageRetry{failures: retry.failures + 1, at: time.Now().Add(wait)}
	m.mu.Unlock()
	m.log.Error("App %s has no image to start (%s), trying again in %s", jsString(id), refusal.Reason, wait.String())
}

// imageReady ends the backoff of an app whose image is here.
func (m *Manager) imageReady(id any) {
	if key, ok := id.(float64); ok {
		m.mu.Lock()
		delete(m.imageRetries, key)
		m.mu.Unlock()
	}
}
