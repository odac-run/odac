package appmgr

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"odac/internal/applog"
	"odac/internal/docker"
)

// fullCommitRE is the only commitSha shape app.list reports. The redeploy
// payload accepts abbreviated SHAs, but an abbreviation is the caller's
// shorthand, not a record of what was built.
var fullCommitRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

// recordBuildRuntime stores the runtime a build used in that build's
// summary, which is what app.list's build.runtime reads. It is recorded on a
// failed build too: the summary describes the attempt, not the running app.
func recordBuildRuntime(logCtrl *applog.BuildControl, rt docker.Runtime) {
	if logCtrl == nil {
		return
	}
	if row := rt.Map(); row != nil {
		logCtrl.SetMetadata("runtime", row)
	}
}

// deployedCommit picks the commit a deploy built: the HEAD git resolved in
// the sandbox, else the requested SHA when it was a full one, else "" (the
// deploy happened, but nothing can name its commit).
func deployedCommit(head, requested string) string {
	if fullCommitRE.MatchString(head) {
		return head
	}
	if requested = strings.ToLower(requested); fullCommitRE.MatchString(requested) {
		return requested
	}
	return ""
}

// applyIdentity adds what app.list reports about an app's image and source
// to a row copied from its record. Every member is present only when it is
// known, since the Cloud diffs rows by serialization: imageId, imageDigest
// and imageMeta come from the container's image, runtime, commitSha and upload from
// the record (re-validated, because the record can be edited by hand).
// imageMeta is reported for catalog and registry apps only: a git build's
// image carries its language base's labels and env, which describe the
// runtime (reported as runtime), not the app.
func (m *Manager) applyIdentity(cp map[string]any, status docker.Status) {
	delete(cp, "imageMeta")
	if status.ImageID != "" {
		cp["imageId"] = status.ImageID
		ref, _ := cp["image"].(string)
		if digest := m.deps.Docker.ImageDigest(status.ImageID, ref); digest != "" {
			cp["imageDigest"] = digest
		}
		if cp["type"] == "container" {
			if meta, ok := m.deps.Docker.ImageVersionMeta(status.ImageID); ok {
				cp["imageMeta"] = meta.Row()
			}
		}
	}

	if rt := docker.RuntimeRow(cp["runtime"]); rt != nil && builtType(cp["type"]) {
		cp["runtime"] = rt
	} else {
		delete(cp, "runtime")
	}

	if up := uploadRow(cp[uploadKey]); up != nil && cp["type"] == typeUpload {
		// Said only when it is gone (after a rollback): without the archive
		// the app cannot be rebuilt until the file is uploaded again.
		name, _ := cp["name"].(string)
		if info, err := os.Lstat(keptArchive(filepath.Join(m.appsPath(), name), up)); err != nil || !info.Mode().IsRegular() {
			up["kept"] = false
		}
		cp[uploadKey] = up
	} else {
		delete(cp, uploadKey)
	}

	sha, _ := cp["commitSha"].(string)
	if sha = strings.ToLower(sha); fullCommitRE.MatchString(sha) {
		cp["commitSha"] = sha
	} else {
		delete(cp, "commitSha")
	}
}
