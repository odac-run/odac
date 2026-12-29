package appmgr

import (
	"errors"
	"syscall"

	"odac/internal/docker"
	"odac/internal/report"
	"odac/internal/source"
)

// What a failed install is reported as (internal/report). Each function picks a reason from
// the closed list or returns "" for a failure that is the request's own: a wrong name, code
// ODAC cannot build, a damaged file.

// imageFailures maps the engine's pull reasons to the reported ones.
var imageFailures = map[string]string{
	docker.ImageRegistry:    report.InstallRegistry,
	docker.ImageNotFound:    report.InstallNotFound,
	docker.ImageRateLimited: report.InstallRateLimited,
	docker.ImagePlatform:    report.InstallPlatform,
	docker.ImageDisk:        report.InstallDiskSpace,
	docker.ImageTimeout:     report.InstallTimeout,
}

// stepFailure is why step failed: the disk, the engine or a pull when one of them is to
// blame, else the step itself.
func (m *Manager) stepFailure(step string, err error) string {
	var pull *docker.PullError
	switch {
	case errors.Is(err, errNoSpace), errors.Is(err, syscall.ENOSPC):
		return report.InstallDiskSpace
	case !m.deps.Docker.Available():
		return report.InstallEngine
	case errors.As(err, &pull) && imageFailures[pull.Reason] != "":
		return imageFailures[pull.Reason]
	}
	return step
}

func (m *Manager) startFailure(err error) string {
	if errors.Is(err, docker.ErrGPUUnavailable) {
		return report.InstallGPU
	}
	return m.stepFailure(report.InstallStart, err)
}

func (m *Manager) buildFailure(err error) string {
	var exit *docker.BuildExitError
	switch {
	case errors.Is(err, docker.ErrUnknownProject), errors.Is(err, docker.ErrUnsupportedRuntimeVersion):
		return ""
	case errors.As(err, &exit):
		return report.InstallBuildExit
	}
	return m.stepFailure(report.InstallBuild, err)
}

func (m *Manager) prepareFailure(typ string, err error) string {
	if typ == typeUpload {
		return m.stepFailure(report.InstallUnpack, err)
	}
	return m.stepFailure(report.InstallClone, err)
}

// namedImageFailure is for an image the user named: that it does not exist, or does not fit
// this server, is the answer to the request.
func (m *Manager) namedImageFailure(err error) string {
	var refusal *docker.ImageError
	if !errors.As(err, &refusal) {
		return m.startFailure(err)
	}
	switch refusal.Reason {
	case docker.ImageInvalid, docker.ImageNotFound, docker.ImagePlatform, docker.ImageTooLarge:
		return ""
	}
	return imageFailures[refusal.Reason]
}

// uploadFailure is for a file that did not reach this server. A refusal the edge gave a code
// for is a limit or a browser that left.
func uploadFailure(err error) string {
	var transfer *source.TransferError
	switch {
	case errors.As(err, &transfer) && transfer.Code != "",
		errors.Is(err, source.ErrArchive), errors.Is(err, errUnrecognized):
		return ""
	case transfer != nil:
		return report.InstallTransfer
	}
	return storageFailure(err)
}

func storageFailure(err error) string {
	if errors.Is(err, errNoSpace) || errors.Is(err, syscall.ENOSPC) {
		return report.InstallDiskSpace
	}
	return report.InstallStorage
}
