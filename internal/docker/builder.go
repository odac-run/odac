package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"

	"odac/internal/applog"
)

// This file ports server/src/Container/Builder.js: the ODAC native builder.
// Two-stage build (compile, then package) without DinD or privileged mode:
// compile runs in a sandbox (sandboxHostConfig) with the source
// bind-mounted, packaging talks to the host daemon through a socket-mounted
// docker:cli container.

// safeImageRef guards the `docker build -t <imageName>` shell interpolation
// in packageImage/packageCustom. It permits the full image-reference set
// (registry/repo:tag) but rejects every shell metacharacter and whitespace,
// so imageName can never break out of the build command.
var safeImageRef = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]*$`)

// versionSource is one file a project may name its language version in, and
// how to read the version ("1.22", "20", "3.12") out of it. The strategy
// decides which image the version selects (versionTag,
// packageSpec.versionedBase).
type versionSource struct {
	file  string
	parse func(content string) string
}

// parseMajorMinor returns the "1.22" of "1.22.5" / "^3.11" / ">=20.0".
var majorMinorRe = regexp.MustCompile(`(\d+\.\d+)`)

func parseMajorMinor(raw string) string {
	return majorMinorRe.FindString(raw)
}

// versionFileLine returns the first line of a version file that is neither
// blank nor a comment, with any trailing comment and whitespace (CRLF
// included) removed.
func versionFileLine(content string) string {
	for _, line := range strings.Split(content, "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

var (
	// nodeVersionFileRe accepts the numeric forms of .nvmrc and
	// .node-version (v20.11.0, 20.11, 20). Aliases such as lts/* or node
	// match nothing, so detection falls through to the next source.
	nodeVersionFileRe = regexp.MustCompile(`^v?(\d{1,2})(?:\.\d+){0,2}$`)
	// pythonVersionFileRe accepts .python-version's CPython forms (3.12.1,
	// 3.12). pyenv's other names (system, pypy3.10, a virtualenv) fall
	// through.
	pythonVersionFileRe = regexp.MustCompile(`^(3\.\d{1,2})(?:\.\d+)?$`)
	goDirectiveRe       = regexp.MustCompile(`(?m)^go\s+(\d+\.\d+)`)
	nodeMajorRe         = regexp.MustCompile(`(\d+)`)
	pythonRuntimeRe     = regexp.MustCompile(`python-(\d+\.\d+)`)
	requiresPythonRe    = regexp.MustCompile(`requires-python\s*=\s*["']([^"']+)["']`)
	rustChannelRe       = regexp.MustCompile(`channel\s*=\s*["']([^"']+)["']`)
)

func parseNodeVersionFile(content string) string {
	if m := nodeVersionFileRe.FindStringSubmatch(versionFileLine(content)); m != nil {
		return m[1]
	}
	return ""
}

func parsePythonVersionFile(content string) string {
	if m := pythonVersionFileRe.FindStringSubmatch(versionFileLine(content)); m != nil {
		return m[1]
	}
	return ""
}

// versionResolvers lists, per resolver key, the files that may decide a
// project's language version, in precedence order. The first file that
// names a version wins, and its name is the Runtime's Source.
var versionResolvers = map[string][]versionSource{
	"GO": {{file: "go.mod", parse: func(content string) string {
		if m := goDirectiveRe.FindStringSubmatch(content); m != nil {
			return m[1]
		}
		return ""
	}}},
	"NODE": {
		{file: ".nvmrc", parse: parseNodeVersionFile},
		{file: ".node-version", parse: parseNodeVersionFile},
		{file: "package.json", parse: func(content string) string {
			var pkg struct {
				Engines struct {
					Node string `json:"node"`
				} `json:"engines"`
			}
			if json.Unmarshal([]byte(content), &pkg) != nil || pkg.Engines.Node == "" {
				return ""
			}
			return nodeMajorRe.FindString(pkg.Engines.Node)
		}},
	},
	"PHP": {{file: "composer.json", parse: func(content string) string {
		var composer struct {
			Require map[string]string `json:"require"`
		}
		if json.Unmarshal([]byte(content), &composer) != nil {
			return ""
		}
		return parseMajorMinor(composer.Require["php"])
	}}},
	"PYTHON": {
		{file: ".python-version", parse: parsePythonVersionFile},
		{file: "pyproject.toml", parse: func(content string) string {
			if m := requiresPythonRe.FindStringSubmatch(content); m != nil {
				return parseMajorMinor(m[1])
			}
			return ""
		}},
		{file: "runtime.txt", parse: func(content string) string {
			if m := pythonRuntimeRe.FindStringSubmatch(content); m != nil {
				return m[1]
			}
			return ""
		}},
	},
	"RUST": {
		{file: "rust-toolchain.toml", parse: func(content string) string {
			if m := rustChannelRe.FindStringSubmatch(content); m != nil {
				return parseMajorMinor(m[1])
			}
			return ""
		}},
		{file: "rust-toolchain", parse: func(content string) string {
			return parseMajorMinor(strings.TrimSpace(content))
		}},
	},
}

// runtimeOverrideFormats is the version an operator may pin per resolver
// key, which is also the tag shape the strategy's image is published under.
// A strategy whose resolver has no entry (Bun, static, a Dockerfile)
// ignores an override.
var runtimeOverrideFormats = map[string]*regexp.Regexp{
	"NODE":   regexp.MustCompile(`^\d{1,2}$`),
	"PYTHON": regexp.MustCompile(`^3\.\d{1,2}$`),
	"GO":     regexp.MustCompile(`^1\.\d{1,2}$`),
	"RUST":   regexp.MustCompile(`^1\.\d{1,3}$`),
	"PHP":    regexp.MustCompile(`^\d\.\d{1,2}$`),
}

// ErrUnsupportedRuntimeVersion is a runtime override that no image of the
// detected language is published under. Its text is part of the hub
// contract, so it is neither translated nor wrapped.
var ErrUnsupportedRuntimeVersion = errors.New("unsupported runtime version")

// ErrUnknownProject reports code no build strategy recognizes.
var ErrUnknownProject = errors.New("Could not detect project type (no package.json, requirements.txt, etc. found)")

// BuildExitError is a build that ran and failed, as opposed to one the engine could not run.
type BuildExitError struct {
	Step string
	Code int64
}

func (e *BuildExitError) Error() string {
	return fmt.Sprintf("%s failed with exit code %d", e.Step, e.Code)
}

// ValidRuntimeOverride reports whether v has the shape some language's
// override takes. It is the check an override passes before it is stored;
// the builder still checks it against the detected language, because the
// repository decides that and the record can be edited by hand.
func ValidRuntimeOverride(v string) bool {
	for _, re := range runtimeOverrideFormats {
		if re.MatchString(v) {
			return true
		}
	}
	return false
}

// packageSpec describes the final-image Dockerfile of a strategy.
type packageSpec struct {
	// baseImage is the runtime image. Empty means the compiler image itself,
	// for interpreters whose installed dependencies (native addons, compiled
	// wheels) only load on the version that installed them.
	baseImage string
	// versionedBase formats the runtime image from the resolved version
	// when the compiler image does not follow it (PHP: composer builds,
	// php:<version>-apache runs).
	versionedBase string
	user          string
	group         string // when the base image names user's group differently
	cmd           []string
	setup         []string
	env           [][2]string // ordered KEY,VALUE pairs
}

// buildStrategy is one entry of Node's BUILD_STRATEGIES.
type buildStrategy struct {
	key             string
	name            string
	triggers        []string
	imageBase       string
	imageDefault    string
	versionResolver string
	versionTag      string // compiler tag for a resolved version, e.g. "%s-alpine"
	installCmd      string
	buildCmd        string
	cleanupCmd      string
	pkg             *packageSpec
	custom          bool
	image           string // resolved compiler image
	runtime         string // resolved runtime image
	source          string // what decided the version, one of RuntimeSources
}

var buildStrategies = map[string]buildStrategy{
	"BUN": {
		key: "BUN", name: "Bun", triggers: []string{"bun.lock", "bun.lockb"},
		imageBase: "oven/bun", imageDefault: "alpine",
		installCmd: "bun install --frozen-lockfile",
		buildCmd:   "bun run build --if-present",
		cleanupCmd: "bun install --production && rm -rf test tests",
		pkg:        &packageSpec{user: "bun", cmd: []string{"bun", "run", "start"}},
	},
	"GO": {
		key: "GO", name: "Go", triggers: []string{"go.mod"},
		imageBase: "golang", imageDefault: "alpine", versionResolver: "GO", versionTag: "%s-alpine",
		installCmd: "go mod download",
		buildCmd:   `PKG=$(go list -f "{{.Name}} {{.ImportPath}}" ./... | grep "^main " | head -n 1 | cut -d" " -f2); if [ -z "$PKG" ]; then PKG="."; fi; go build -o app $PKG`,
		pkg:        &packageSpec{baseImage: "alpine:latest", user: "nobody", cmd: []string{"/app/app"}},
	},
	"NODE_NPM": {
		key: "NODE_NPM", name: "Node.js (npm)", triggers: []string{"package-lock.json"},
		imageBase: "node", imageDefault: "lts-alpine", versionResolver: "NODE", versionTag: "%s-alpine",
		installCmd: "if [ -f package-lock.json ]; then npm ci --no-audit --no-fund; else npm install --no-audit --no-fund; fi",
		buildCmd:   "npm run build --if-present",
		cleanupCmd: "npm prune --production && rm -rf test tests",
		pkg:        &packageSpec{user: "node", cmd: []string{"npm", "start"}},
	},
	"NODE_PNPM": {
		key: "NODE_PNPM", name: "Node.js (pnpm)", triggers: []string{"pnpm-lock.yaml"},
		imageBase: "node", imageDefault: "lts-alpine", versionResolver: "NODE", versionTag: "%s-alpine",
		installCmd: "corepack enable && corepack prepare pnpm@latest --activate && pnpm install --frozen-lockfile",
		buildCmd:   "pnpm run build --if-present",
		cleanupCmd: "pnpm prune --prod && rm -rf test tests",
		pkg:        &packageSpec{user: "node", cmd: []string{"npm", "start"}},
	},
	"NODE_YARN": {
		key: "NODE_YARN", name: "Node.js (yarn)", triggers: []string{"yarn.lock"},
		imageBase: "node", imageDefault: "lts-alpine", versionResolver: "NODE", versionTag: "%s-alpine",
		installCmd: "corepack enable && yarn install --frozen-lockfile",
		buildCmd:   "yarn run build --if-present",
		cleanupCmd: "yarn install --production --frozen-lockfile && rm -rf test tests",
		pkg:        &packageSpec{user: "node", cmd: []string{"npm", "start"}},
	},
	"PHP": {
		key: "PHP", name: "PHP", triggers: []string{"composer.json", "index.php"},
		imageBase: "composer", imageDefault: "lts", versionResolver: "PHP",
		installCmd: "if [ -f composer.json ]; then composer install --no-dev --ignore-platform-reqs; fi",
		buildCmd:   "true",
		pkg: &packageSpec{
			baseImage: "php:8.2-apache", versionedBase: "php:%s-apache", user: "www-data", cmd: []string{"apache2-foreground"},
			setup: []string{
				`sed -ri -e "s!/var/www/html!/app!g" /etc/apache2/sites-available/*.conf`,
				`sed -ri -e "s!/var/www/!/app!g" /etc/apache2/apache2.conf /etc/apache2/conf-available/*.conf`,
				`chown -R www-data:www-data /var/run/apache2 /var/log/apache2 /var/lock/apache2 /var/lib/apache2`,
			},
		},
	},
	"PYTHON": {
		key: "PYTHON", name: "Python", triggers: []string{"requirements.txt", "pyproject.toml"},
		imageBase: "python", imageDefault: "3-slim", versionResolver: "PYTHON", versionTag: "%s-slim",
		installCmd: "[ ! -f requirements.txt ] || pip install --no-cache-dir -r requirements.txt --target /app/deps",
		buildCmd:   "rm -rf __pycache__",
		pkg: &packageSpec{
			user: "nobody", group: "nogroup", // Debian has no "nobody" group
			cmd: []string{"sh", "-c", "if [ -f main.py ]; then python main.py; elif [ -f run.py ]; then python run.py; else python app.py; fi"},
			env: [][2]string{{"PYTHONPATH", "/app/deps"}},
		},
	},
	"RUST": {
		key: "RUST", name: "Rust", triggers: []string{"Cargo.toml", "Cargo.lock"},
		imageBase: "rust", imageDefault: "alpine", versionResolver: "RUST", versionTag: "%s-alpine",
		installCmd: "apk add --no-cache musl-dev",
		buildCmd:   `cargo build --release && find target/release -maxdepth 1 -type f -executable -not -name "*.*" | head -n 1 | xargs -I {} cp {} /app/app`,
		cleanupCmd: "rm -rf target src",
		pkg:        &packageSpec{baseImage: "alpine:latest", user: "nobody", cmd: []string{"/app/app"}},
	},
	"STATIC": {
		key: "STATIC", name: "Static Web", triggers: []string{"index.html"},
		imageBase: "alpine", imageDefault: "latest",
		installCmd: "true",
		buildCmd:   "true",
		pkg: &packageSpec{
			baseImage: "nginx:alpine", user: "nginx", cmd: []string{"nginx", "-g", "daemon off;"},
			setup: []string{
				`chown -R nginx:nginx /var/cache/nginx /var/log/nginx /etc/nginx/conf.d`,
				`touch /var/run/nginx.pid && chown nginx:nginx /var/run/nginx.pid`,
				`sed -i "/user  nginx;/d" /etc/nginx/nginx.conf`,
				`sed -i "s|root   /usr/share/nginx/html;|root   /app;|g" /etc/nginx/conf.d/default.conf`,
			},
		},
	},
}

// packagerImage is the socket-mounted docker client used for image builds.
// It holds the Docker socket, so it is pinned by digest (docker:29.9.3-cli)
// rather than trusted by tag.
const packagerImage = "docker@sha256:2357639ad1ea7d0194134bf3292622fd4e562483966ed674e5d7c945b5f3b28d"

// buildPidsLimit bounds the processes and threads of one build container,
// which is what stops a fork bomb in an install script from taking the host.
// It sits well above what a parallel cargo or webpack build uses.
const buildPidsLimit int64 = 8192

// buildCaps is what package managers running as root still need once every
// capability is dropped: file ownership and permission bits (apk, npm),
// and switching uid (npm runs scripts as the directory owner, apt as _apt).
// Everything that reaches past the container's own files stays dropped,
// NET_RAW and NET_BIND_SERVICE included.
var buildCaps = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "SETGID", "SETUID"}

// maxProjectFile bounds a version file read. The file comes from the
// repository, which also decides its size.
const maxProjectFile = 1 << 20

// compileEnv silences interactive/progress output in runner containers.
var compileEnv = []string{
	"CI=true",
	"NPM_CONFIG_SPIN=false",
	"NPM_CONFIG_PROGRESS=false",
	"HUSKY=0",
	"TERM=dumb",
	"PIP_PROGRESS_BAR=off",
	"COMPOSER_NO_INTERACTION=1",
}

// BuildContext carries the two views of the source directory (Builder.js's
// context object): InternalPath for this process's own FS reads/writes,
// HostPath for bind mounts handed to the host's Docker daemon (DooD).
type BuildContext struct {
	InternalPath string
	HostPath     string
	AppName      string
}

// Build ports Container.build + Builder.build: detects the project type,
// then either forwards a custom Dockerfile build or runs the two-stage
// compile/package pipeline, producing imageName. Parallel builds of the
// same image are rejected. When buildLog is nil and AppName is set, the
// builder creates (and finalizes) its own applog build stream; a
// caller-provided buildLog is never finalized here (App finalizes after
// deployment completes).
//
// runtimeVersion is the operator's language version override, "" for none.
// It applies only to a strategy with a version resolver and must have that
// language's shape, or the build fails with ErrUnsupportedRuntimeVersion
// before any image is pulled.
//
// The Runtime is returned on failure too whenever the strategy was detected,
// so a failed build's summary can say what it tried to build on; the caller
// decides whether it describes the running image.
func (c *Client) Build(sourceDir, imageName, appName, runtimeVersion string, buildLog BuildLog) (Runtime, error) {
	if !c.available {
		return Runtime{}, fmt.Errorf("Docker is not available")
	}
	// Defense-in-depth: imageName is interpolated into the `docker build -t`
	// shell command in packageImage/packageCustom, so reject any value
	// carrying shell metacharacters or whitespace before it reaches the
	// builder. Callers (appmgr) also validate app names at their source.
	if !safeImageRef.MatchString(imageName) {
		return Runtime{}, fmt.Errorf("Invalid image name: %q", imageName)
	}

	c.mu.Lock()
	if c.activeBuilds[imageName] {
		c.mu.Unlock()
		return Runtime{}, fmt.Errorf("Build already in progress for %s", imageName)
	}
	c.activeBuilds[imageName] = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.activeBuilds, imageName)
		c.mu.Unlock()
	}()

	name := appName
	if name == "" {
		name = filepath.Base(sourceDir)
	}
	bctx := BuildContext{InternalPath: sourceDir, HostPath: c.ResolveHostPath(sourceDir), AppName: name}
	return c.builderRun(bctx, imageName, runtimeVersion, buildLog)
}

// builderRun is Builder.build.
func (c *Client) builderRun(bctx BuildContext, imageName, runtimeVersion string, buildLog BuildLog) (Runtime, error) {
	// Self-created logger when the caller did not pass one (standalone
	// builder path). Only this path finalizes the log.
	var ownCtrl *applog.BuildControl
	if buildLog == nil && bctx.AppName != "" && c.logsRoot != "" {
		logger := applog.New(c.logsRoot, bctx.AppName)
		if err := logger.Init(); err == nil {
			ctrl, err := logger.NewBuildStream(fmt.Sprintf("build_%d", nowMs()), map[string]any{
				"image": imageName, "strategy": "detecting...",
			})
			if err == nil {
				ownCtrl = ctrl
				buildLog = ctrl
			}
		} else {
			c.log.Error("Failed to initialize build logger: %s", err.Error())
		}
	}

	if buildLog != nil {
		buildLog.StartPhase("analysis")
	}
	strategy, verr := detectStrategy(bctx.InternalPath, runtimeVersion)
	if buildLog != nil {
		buildLog.EndPhase("analysis", verr == nil)
		if strategy != nil {
			fmt.Fprintf(buildLog, "[Builder] Detected project type: %s\n", strategy.name)
			if verr == nil && strategy.image != "" {
				fmt.Fprintf(buildLog, "[Builder] Runtime image: %s (version from %s)\n", strategy.runtimeImage(), strategy.source)
			}
		}
	}
	if verr != nil {
		c.log.Error("Build failed: %s %q for %s", verr.Error(), runtimeVersion, strategy.name)
		if ownCtrl != nil {
			ownCtrl.Finalize(false)
		}
		return c.buildRuntime(strategy, bctx, imageName, false), verr
	}
	if strategy == nil {
		err := ErrUnknownProject
		if ownCtrl != nil {
			ownCtrl.Finalize(false)
		}
		return Runtime{}, err
	}

	run := func() error {
		if strategy.custom {
			// FAST TRACK: custom Dockerfile.
			if buildLog != nil {
				buildLog.StartPhase("custom")
			}
			if err := c.packageCustom(bctx, imageName, buildLog); err != nil {
				return err
			}
			if buildLog != nil {
				buildLog.EndPhase("custom", true)
			}
			return nil
		}
		if buildLog != nil {
			buildLog.StartPhase("compile")
		}
		if err := c.compile(strategy, bctx, buildLog); err != nil {
			return err
		}
		if buildLog != nil {
			buildLog.EndPhase("compile", true)
			buildLog.StartPhase("package")
		}
		if err := c.packageImage(strategy, bctx, imageName, buildLog); err != nil {
			return err
		}
		if buildLog != nil {
			buildLog.EndPhase("package", true)
		}
		return nil
	}

	if err := run(); err != nil {
		c.log.Error("Build failed: %s", err.Error())
		if ownCtrl != nil {
			ownCtrl.Finalize(false)
		}
		return c.buildRuntime(strategy, bctx, imageName, false), err
	}
	c.log.Log("Build completed successfully: %s", imageName)
	if ownCtrl != nil {
		ownCtrl.Finalize(true)
	}
	return c.buildRuntime(strategy, bctx, imageName, true), nil
}

// detectStrategy ports Builder.#detect: custom Dockerfile first, then the
// fixed priority order, resolving the compiler image tag from the override
// or the project's version files. Nil when nothing matches. An override the
// detected language cannot take returns the strategy with no images and
// ErrUnsupportedRuntimeVersion.
func detectStrategy(internalPath, override string) (*buildStrategy, error) {
	if fileExists(filepath.Join(internalPath, "Dockerfile")) {
		return &buildStrategy{name: "Custom Dockerfile", custom: true, source: "dockerfile"}, nil
	}

	order := []string{"PYTHON", "GO", "RUST", "BUN", "NODE_PNPM", "NODE_YARN", "NODE_NPM"}
	var chosen *buildStrategy
	for _, key := range order {
		s := buildStrategies[key]
		if strategyTriggered(internalPath, s) {
			chosen = &s
			break
		}
	}
	if chosen == nil && fileExists(filepath.Join(internalPath, "package.json")) {
		s := buildStrategies["NODE_NPM"]
		chosen = &s
	}
	if chosen == nil {
		for _, key := range []string{"PHP", "STATIC"} {
			s := buildStrategies[key]
			if strategyTriggered(internalPath, s) {
				chosen = &s
				break
			}
		}
	}
	if chosen == nil {
		return nil, nil
	}
	if err := resolveImages(internalPath, chosen, override); err != nil {
		return chosen, err
	}
	return chosen, nil
}

func strategyTriggered(internalPath string, s buildStrategy) bool {
	for _, trigger := range s.triggers {
		if fileExists(filepath.Join(internalPath, trigger)) {
			return true
		}
	}
	return false
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// resolveImages picks the compiler and runtime images from the override,
// else the version the project asks for, else the strategy defaults, and
// records which of them decided. The override is checked here, where it
// turns into an image tag, whatever validated it before.
func resolveImages(internalPath string, s *buildStrategy, override string) error {
	version, source := "", "default"
	if format, ok := runtimeOverrideFormats[s.versionResolver]; ok && override != "" {
		if !format.MatchString(override) {
			return ErrUnsupportedRuntimeVersion
		}
		version, source = override, "override"
	} else if v, file := resolveVersion(internalPath, s.versionResolver); v != "" {
		version, source = v, file
	}
	s.source = source
	s.image = s.imageBase + ":" + s.imageDefault
	if version != "" && s.versionTag != "" {
		s.image = s.imageBase + ":" + fmt.Sprintf(s.versionTag, version)
	}
	switch {
	case s.pkg == nil:
	case version != "" && s.pkg.versionedBase != "":
		s.runtime = fmt.Sprintf(s.pkg.versionedBase, version)
	case s.pkg.baseImage != "":
		s.runtime = s.pkg.baseImage
	default:
		s.runtime = s.image
	}
	return nil
}

// runtimeImage is the image that carries the language: the compiler for a
// compiled language, whose runtime is a bare alpine, else the runtime.
func (s *buildStrategy) runtimeImage() string {
	if id, ok := runtimeIdentities[s.key]; ok && id.compiler {
		return s.image
	}
	return s.runtime
}

// resolveVersion reads the version the first of a project's version files
// asks for, and that file's name. Both are "" when none names one.
func resolveVersion(internalPath, resolverKey string) (string, string) {
	for _, src := range versionResolvers[resolverKey] {
		content, err := readProjectFile(filepath.Join(internalPath, src.file))
		if err != nil {
			continue
		}
		if v := src.parse(string(content)); v != "" {
			return v, src.file
		}
	}
	return "", ""
}

// readProjectFile reads a file the repository committed, refusing anything
// but a regular file. A committed symlink would otherwise point the server
// at any path it can read, and /dev/zero or a FIFO would never return.
func readProjectFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) {
		return nil, fmt.Errorf("%s changed while it was opened", path)
	}
	return io.ReadAll(io.LimitReader(f, maxProjectFile))
}

// writeBuildFile creates a generated file in the source tree afresh. The
// tree is written by repository code (a committed symlink, or the compile
// step), and a plain write follows a symlink and truncates its target, so the
// entry is removed and the file created with O_EXCL, which never follows one.
func writeBuildFile(path string, data []byte) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// sandboxHostConfig is the host config of every container that runs
// repository code or receives its credentials: BuildNetwork instead of the
// host's stack, the capabilities in buildCaps, no setuid escalation and a
// process limit. It stays root because the toolchains install into
// root-owned images and source trees.
func sandboxHostConfig(binds []string) *container.HostConfig {
	pids := buildPidsLimit
	return &container.HostConfig{
		Binds:       binds,
		NetworkMode: container.NetworkMode(BuildNetwork),
		CapDrop:     []string{"ALL"},
		CapAdd:      buildCaps,
		SecurityOpt: []string{"no-new-privileges"},
		Resources:   container.Resources{PidsLimit: &pids},
	}
}

// compile ports Builder.#compile: run install/build/cleanup in the build
// sandbox with the source bind-mounted.
func (c *Client) compile(strategy *buildStrategy, bctx BuildContext, buildLog BuildLog) error {
	c.log.Log("[Phase 1] Compiling artifacts using %s...", strategy.image)

	var cmds []string
	for _, cmd := range []string{strategy.installCmd, strategy.buildCmd, strategy.cleanupCmd} {
		if cmd != "" {
			cmds = append(cmds, cmd)
		}
	}
	commands := strings.Join(cmds, " && ")

	if buildLog != nil {
		buildLog.StartPhase("pull_compiler")
	}
	if err := c.RefreshImage(strategy.image, writerOrNil(buildLog)); err != nil {
		return err
	}
	if err := c.ensureNetwork(context.Background(), BuildNetwork); err != nil {
		return err
	}
	if buildLog != nil {
		buildLog.EndPhase("pull_compiler", true)
		buildLog.StartPhase("run_compile")
	}

	hostCfg := sandboxHostConfig([]string{bctx.HostPath + ":/app"})
	hostCfg.AutoRemove = true
	status, err := c.runBuilderContainer(strategy.image, []string{"sh", "-c", commands}, hostCfg, "/app", compileEnv, buildLog)
	if err != nil {
		return err
	}
	if buildLog != nil {
		buildLog.EndPhase("run_compile", true)
	}
	if status != 0 {
		return &BuildExitError{Step: "Compilation", Code: status}
	}
	c.log.Log("[Phase 1] Compilation successful.")
	return nil
}

// packageImage ports Builder.#package: write an ephemeral Dockerfile.odac
// + .dockerignore into the source, then build the final image through a
// socket-mounted docker:cli container (DooD — no DinD, no privilege).
func (c *Client) packageImage(strategy *buildStrategy, bctx BuildContext, imageName string, buildLog BuildLog) error {
	c.log.Log("[Phase 2] Packaging final image %s...", imageName)

	dockerfile := generateDockerfile(strategy.runtime, strategy.pkg)
	dockerfilePath := filepath.Join(bctx.InternalPath, "Dockerfile.odac")
	dockerignorePath := filepath.Join(bctx.InternalPath, ".dockerignore")

	if buildLog != nil {
		buildLog.StartPhase("prepare_context")
	}
	if err := writeBuildFile(dockerfilePath, []byte(dockerfile)); err != nil {
		return err
	}
	if err := writeBuildFile(dockerignorePath, []byte(".git\n.github\nDockerfile.odac\n")); err != nil {
		os.Remove(dockerfilePath)
		return err
	}
	if buildLog != nil {
		buildLog.EndPhase("prepare_context", true)
	}
	defer func() {
		os.Remove(dockerfilePath)
		os.Remove(dockerignorePath)
	}()

	buildCmd := fmt.Sprintf("docker build --progress=plain -f /app/Dockerfile.odac -t %s /app", imageName)

	if buildLog != nil {
		buildLog.StartPhase("pull_packager")
	}
	if err := c.EnsureImage(packagerImage, nil); err != nil {
		return err
	}
	// docker build reuses a local base image as is, so the runtime tag is
	// refreshed here the same way the compiler's is.
	if err := c.RefreshImage(strategy.runtime, writerOrNil(buildLog)); err != nil {
		return err
	}
	if buildLog != nil {
		buildLog.EndPhase("pull_packager", true)
		buildLog.StartPhase("run_package")
	}

	status, err := c.runBuilderContainer(packagerImage, []string{"sh", "-c", buildCmd}, &container.HostConfig{
		Binds: []string{
			"/var/run/docker.sock:/var/run/docker.sock", // access host Docker
			bctx.HostPath + ":/app",                     // access source context
		},
		AutoRemove: true,
		Privileged: false, // not needed, just socket access
	}, "", nil, buildLog)
	if err != nil {
		return err
	}
	if buildLog != nil {
		buildLog.EndPhase("run_package", true)
	}
	if status != 0 {
		return &BuildExitError{Step: "Packaging", Code: status}
	}
	c.log.Log("[Phase 2] Packaging successful.")
	return nil
}

// packageCustom ports Builder.#packageCustom: forward the user's own
// Dockerfile to the host daemon through docker:cli.
func (c *Client) packageCustom(bctx BuildContext, imageName string, buildLog BuildLog) error {
	c.log.Log("[Builder] Building from Custom Dockerfile for %s...", imageName)

	buildCmd := fmt.Sprintf("docker build --progress=plain -t %s /app", imageName)

	if buildLog != nil {
		buildLog.StartPhase("pull_builder")
	}
	if err := c.EnsureImage(packagerImage, nil); err != nil {
		return err
	}
	if content, err := readProjectFile(filepath.Join(bctx.InternalPath, "Dockerfile")); err == nil {
		for _, ref := range dockerfileBaseImages(string(content)) {
			// docker build reports a base image that exists nowhere in its
			// own words, so only the refresh is wanted here.
			_ = c.RefreshImage(ref, writerOrNil(buildLog))
		}
	}
	if buildLog != nil {
		buildLog.EndPhase("pull_builder", true)
		buildLog.StartPhase("run_custom_build")
	}

	status, err := c.runBuilderContainer(packagerImage, []string{"sh", "-c", buildCmd}, &container.HostConfig{
		Binds:      []string{"/var/run/docker.sock:/var/run/docker.sock", bctx.HostPath + ":/app"},
		AutoRemove: true,
		Privileged: false,
	}, "", nil, buildLog)
	if err != nil {
		return err
	}
	if buildLog != nil {
		buildLog.EndPhase("run_custom_build", true)
	}
	if status != 0 {
		return &BuildExitError{Step: "Custom build", Code: status}
	}
	c.log.Log("[Builder] Custom build successful.")
	return nil
}

// runBuilderContainer creates + runs one ephemeral build container and
// returns its exit code, streaming output into buildLog.
func (c *Client) runBuilderContainer(image string, cmd []string, hostCfg *container.HostConfig, workDir string, env []string, buildLog BuildLog) (int64, error) {
	ctx := context.Background()
	created, err := c.api.ContainerCreate(ctx, &container.Config{
		Image:      image,
		Cmd:        cmd,
		WorkingDir: workDir,
		Env:        env,
	}, hostCfg, nil, nil, "")
	if err != nil {
		return 0, err
	}
	return c.runToCompletion(ctx, created.ID, writerOrNil(buildLog), "")
}

// maxDockerfileBases bounds the base images refreshed for one custom
// Dockerfile, which the repository writes: each refresh is a registry round
// trip before the build starts.
const maxDockerfileBases = 8

// dockerfileBaseImages lists the registry images a Dockerfile's FROM lines
// name, skipping earlier stages, scratch, ARG-substituted references and
// --platform stages (an API pull fetches the host's platform, not theirs).
func dockerfileBaseImages(content string) []string {
	stages := map[string]bool{}
	seen := map[string]bool{}
	var refs []string
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.EqualFold(fields[0], "FROM") {
			continue
		}
		args := fields[1:]
		platform := false
		for len(args) > 0 && strings.HasPrefix(args[0], "--") {
			platform = platform || strings.HasPrefix(args[0], "--platform")
			args = args[1:]
		}
		if len(args) == 0 {
			continue
		}
		ref := args[0]
		skip := platform || seen[ref] || stages[strings.ToLower(ref)] ||
			strings.Contains(ref, "$") || strings.EqualFold(ref, "scratch")
		if len(args) >= 3 && strings.EqualFold(args[1], "AS") {
			stages[strings.ToLower(args[2])] = true
		}
		if skip {
			continue
		}
		seen[ref] = true
		refs = append(refs, ref)
		if len(refs) == maxDockerfileBases {
			break
		}
	}
	return refs
}

// generateDockerfile renders the ephemeral packaging Dockerfile on base, the
// strategy's resolved runtime image.
func generateDockerfile(base string, pkg *packageSpec) string {
	var b strings.Builder
	group := pkg.group
	if group == "" {
		group = pkg.user
	}
	fmt.Fprintf(&b, "\nFROM %s\nWORKDIR /app\nCOPY . .\nUSER root\nRUN chown -R %s:%s /app\n", base, pkg.user, group)
	for _, cmd := range pkg.setup {
		fmt.Fprintf(&b, "RUN %s\n", cmd)
	}
	fmt.Fprintf(&b, "USER %s\n", pkg.user)
	for _, kv := range pkg.env {
		fmt.Fprintf(&b, "ENV %s=%q\n", kv[0], kv[1])
	}
	cmdJSON, _ := json.Marshal(pkg.cmd)
	fmt.Fprintf(&b, "CMD %s\n", cmdJSON)
	return b.String()
}

// timeNow is a test hook for build ids.
var timeNow = time.Now

func nowMs() int64 {
	return timeNow().UnixMilli()
}
