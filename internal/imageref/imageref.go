// Package imageref reads what an operator types or pastes to name a public
// container image: a reference, a `docker pull` line or a registry page's
// link. The text is untrusted, so the grammar and the registry list are
// closed: a name can only ever make the engine contact one of Registries.
package imageref

import (
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// The registries an image may be installed from. The list is closed because
// the name decides which host the engine connects to: an open one would let
// a name reach an address on the server's own network.
const (
	DockerHub = "docker.io"
	GHCR      = "ghcr.io"
	Quay      = "quay.io"
)

// Registries is the closed list, in display order.
var Registries = []string{DockerHub, GHCR, Quay}

const (
	maxInput      = 512
	maxRepository = 200
	defaultTag    = "latest"
)

var (
	// ErrInvalid is text that names no image.
	ErrInvalid = errors.New("not an image name")
	// ErrRegistry is a host outside Registries.
	ErrRegistry = errors.New("registry is not supported")
	// ErrDigest is a reference pinned by digest.
	ErrDigest = errors.New("digest references are not supported")
	// ErrLocal is a name ODAC gives to images it builds or holds itself:
	// running one would hand another app's code and files to the new app.
	ErrLocal = errors.New("name is reserved for images built by ODAC")
)

var (
	repositoryRE = regexp.MustCompile(`^[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*)*$`)
	tagRE        = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	hexIDRE      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	pullRE       = regexp.MustCompile(`^docker\s+(?:image\s+)?pull\s+`)
)

// Ref is one parsed image reference. The zero value is not valid.
type Ref struct {
	// Registry is one of Registries.
	Registry string
	// Repository is the path in it, without Docker Hub's `library/`.
	Repository string
	Tag        string
}

// String is the familiar form ODAC records and the engine pulls:
// `nginx:latest`, `ghcr.io/org/app:1.2`.
func (r Ref) String() string {
	name := r.Repository
	if r.Registry != DockerHub {
		name = r.Registry + "/" + name
	}
	return name + ":" + r.Tag
}

// Name is the repository's last component, the natural name of an app.
func (r Ref) Name() string {
	return r.Repository[strings.LastIndexByte(r.Repository, '/')+1:]
}

// Parse reads input. A missing tag is `latest`.
func Parse(input string) (Ref, error) {
	if len(input) > maxInput {
		return Ref{}, ErrInvalid
	}
	s := strings.TrimSpace(input)
	s = strings.TrimSpace(pullRE.ReplaceAllString(s, ""))

	lower := strings.ToLower(s)
	for _, scheme := range []string{"https://", "http://"} {
		if strings.HasPrefix(lower, scheme) {
			return parseLink(s[len(scheme):], true)
		}
	}
	for _, host := range []string{"hub.docker.com/", "github.com/", "quay.io/repository/"} {
		if strings.HasPrefix(lower, host) {
			return parseLink(s, false)
		}
	}
	return parseReference(s)
}

// parseLink reads a link without its scheme.
func parseLink(s string, hadScheme bool) (Ref, error) {
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimRight(s, "/")
	host, rest, _ := strings.Cut(s, "/")
	host = strings.TrimPrefix(strings.ToLower(host), "www.")
	parts := strings.Split(rest, "/")

	switch host {
	case "hub.docker.com":
		// /_/nginx, /r/org/app, either with a trailing /tags and the like.
		if len(parts) >= 2 && parts[0] == "_" {
			return build(DockerHub, parts[1], "")
		}
		if len(parts) >= 3 && parts[0] == "r" {
			return build(DockerHub, parts[1]+"/"+parts[2], "")
		}
		return Ref{}, ErrInvalid
	case "github.com":
		return parseGitHub(parts)
	case Quay:
		if parts[0] == "repository" {
			if len(parts) < 3 {
				return Ref{}, ErrInvalid // an organization's page names no image
			}
			repo, tag, tagged := strings.Cut(parts[2], ":")
			if tagged && tag == "" {
				return Ref{}, ErrInvalid
			}
			return build(Quay, parts[1]+"/"+repo, tag)
		}
	}
	if hadScheme && !slices.Contains(Registries, host) {
		return Ref{}, ErrRegistry
	}
	return parseReference(s)
}

// parseGitHub reads GitHub's container package pages, whose images live on
// GHCR under the page's owner:
//
//	{owner}/{repo}/pkgs/container/{name}
//	orgs|users/{owner}/packages/container/[package/]{name}
func parseGitHub(parts []string) (Ref, error) {
	owner, name := "", ""
	switch {
	case len(parts) >= 5 && parts[2] == "pkgs" && parts[3] == "container":
		owner, name = parts[0], parts[4]
	case len(parts) >= 5 && (parts[0] == "orgs" || parts[0] == "users") && parts[2] == "packages" && parts[3] == "container":
		owner, name = parts[1], parts[4]
		if name == "package" && len(parts) >= 6 {
			name = parts[5]
		}
	default:
		return Ref{}, ErrInvalid
	}
	// A nested package name is one escaped path segment (app%2Fweb).
	name, err := url.PathUnescape(name)
	if err != nil {
		return Ref{}, ErrInvalid
	}
	return build(GHCR, owner+"/"+name, "")
}

func parseReference(s string) (Ref, error) {
	if strings.Contains(s, "@") {
		if strings.Contains(s, "@sha256:") {
			return Ref{}, ErrDigest
		}
		return Ref{}, ErrInvalid
	}
	registry := DockerHub
	// The engine's own rule for telling a host from a namespace.
	if first, rest, ok := strings.Cut(s, "/"); ok && (strings.ContainsAny(first, ".:") || strings.EqualFold(first, "localhost")) {
		registry = strings.ToLower(first)
		if registry == "index.docker.io" || registry == "registry-1.docker.io" {
			registry = DockerHub
		}
		if !slices.Contains(Registries, registry) {
			return Ref{}, ErrRegistry
		}
		s = rest
	}
	repo, tag, tagged := strings.Cut(s, ":")
	if tagged && tag == "" {
		return Ref{}, ErrInvalid
	}
	return build(registry, repo, tag)
}

// build checks and normalizes the parts. Repository names are lowercase on
// every registry, while pages and people write the owner as it is spelled.
func build(registry, repo, tag string) (Ref, error) {
	repo = strings.ToLower(repo)
	if registry == DockerHub {
		// Counted before the prefix goes: the engine drops a second "library/"
		// itself, which would turn library/library/odac-x into a local image.
		if strings.Count(repo, "/") > 1 {
			return Ref{}, ErrInvalid
		}
		repo = strings.TrimPrefix(repo, "library/")
	}
	if tag == "" {
		tag = defaultTag
	}
	if len(repo) > maxRepository || !repositoryRE.MatchString(repo) || !tagRE.MatchString(tag) {
		return Ref{}, ErrInvalid
	}
	depth := strings.Count(repo, "/") + 1
	if registry == DockerHub {
		if hexIDRE.MatchString(repo) {
			return Ref{}, ErrInvalid
		}
		if depth == 1 && (repo == "odac" || strings.HasPrefix(repo, "odac-")) {
			return Ref{}, ErrLocal
		}
	} else if depth < 2 {
		return Ref{}, ErrInvalid
	}
	return Ref{Registry: registry, Repository: repo, Tag: tag}, nil
}
