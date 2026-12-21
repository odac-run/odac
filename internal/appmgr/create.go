package appmgr

// Port of server/src/App/Create.js: app creation from Hub recipes, inline
// template payloads and git repositories.

import (
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"odac/internal/api"
	"odac/internal/backup/consistency"
	"odac/internal/docker"
	"odac/internal/gpu"
	"odac/internal/kernel"
	"odac/internal/ports"
	"odac/internal/resources"
)

var (
	templateVarRE = regexp.MustCompile(`\$\{([a-zA-Z0-9_]+)\.([a-zA-Z0-9_.]+)\}`)
	// createDispatchGitRE is the narrow protocol set the string-dispatch
	// uses (fromGit's own validation allows ftp/rsync too).
	createDispatchGitRE = regexp.MustCompile(`^(https?|git|ssh)://`)
	nonNameCharsRE      = regexp.MustCompile(`[^a-zA-Z0-9-]`)
	// validAppNameRE bounds app / container names to the exact character set
	// the name generator itself produces ([A-Za-z0-9-]). It excludes every
	// shell metacharacter and path separator, so a name is safe both to
	// interpolate into the `docker build -t <image>` command (builder.go) and
	// to join into a filesystem path (filepath.Join) without traversal.
	validAppNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,62}$`)
)

// parseGPURequest validates the payload's `gpu` member, falling back to the
// recipe's own declaration when the payload carries none.
func parseGPURequest(payload, recipe any) (*gpu.Spec, error) {
	spec, err := gpu.Parse(payload)
	if err != nil || spec != nil {
		return spec, err
	}
	return gpu.Parse(recipe)
}

// parseKernelRequest validates the `caps` / `sysctls` members of a create
// payload, falling back to the recipe's own declaration when the payload
// carries none. Same precedence as the GPU request and for the same reason:
// a recipe may know that its image needs NET_ADMIN, but an explicit request
// from the Cloud wins.
//
// Both fields are allowlisted (see internal/kernel), so an unknown
// capability or a host-wide sysctl fails the create here rather than at
// container create, which the app manager would retry on every check tick.
func parseKernelRequest(payload, recipe any) (*kernel.Spec, error) {
	spec, err := kernel.Parse(payload)
	if err != nil || spec != nil {
		return spec, err
	}
	return kernel.Parse(recipe)
}

// parseResourcesRequest validates the `shmSize` member of a create payload,
// falling back to the recipe's own declaration when the payload carries
// none. Same precedence as the GPU and kernel requests: a recipe knows that
// its image needs a bigger /dev/shm (Frigate does), but an explicit request
// from the Cloud wins because only the operator knows how many cameras are
// pointed at it.
func parseResourcesRequest(payload, recipe any) (*resources.Spec, error) {
	spec, err := resources.Parse(payload)
	if err != nil || spec != nil {
		return spec, err
	}
	return resources.Parse(recipe)
}

// parseBackupRequest validates the `backup` member (how the app's data is
// backed up consistently), falling back to the recipe's declaration when
// the payload carries none. A recipe knows its image runs Postgres under a
// name ODAC does not recognize, or ships its own export command.
func parseBackupRequest(payload, recipe any) (*consistency.Spec, error) {
	spec, err := consistency.Parse(payload)
	if err != nil || spec != nil {
		return spec, err
	}
	return consistency.Parse(recipe)
}

// startFailureMessage words a failed start for the Cloud. The GPU case gets
// the missing piece named: the pre-flight cannot catch a host that loses its
// toolkit between the check and the start, nor a redeploy of an app created
// while the toolkit was still there.
func startFailureMessage(spec *gpu.Spec, err error) string {
	if spec != nil && errors.Is(err, docker.ErrGPUUnavailable) {
		switch spec.Runtime {
		case gpu.RuntimeNvidia:
			return __("The container engine refused the NVIDIA GPU request. Install nvidia-container-toolkit and run `nvidia-ctk runtime configure --runtime=docker`, then restart Docker.")
		case gpu.RuntimeROCm:
			return __("The container engine refused the AMD GPU request: the ROCm device nodes (/dev/kfd, /dev/dri) are unavailable.")
		case gpu.RuntimeIntel:
			return __("The container engine refused the Intel GPU request: /dev/dri is unavailable.")
		}
	}
	return __("Failed to start app container. Check logs for details.")
}

// checkGPUHost is the create-time pre-flight: it runs before any directory,
// logger, image pull or container exists, so a host that cannot pass a GPU
// through says so instantly instead of after a multi-gigabyte CUDA pull.
// Returns "" when the app may proceed.
//
// It deliberately asks a stricter question than system.info reports: the
// Cloud keeps seeing the card (drivers are installed, the hardware is real),
// while a deploy onto an engine that cannot hand it over fails here with the
// missing piece named.
func (m *Manager) checkGPUHost(spec *gpu.Spec) string {
	if spec == nil || m.deps.GPUHost == nil {
		return ""
	}
	// An optional request has an answer for a host that cannot serve it:
	// run on the CPU. Refusing the create here would turn "accelerate when
	// you can" into "never install on this host", which is the opposite of
	// what it asks for. resolveGPU drops it at start instead.
	if spec.Optional {
		return ""
	}
	if m.deps.GPUHost.CanPassthrough(spec.Runtime) {
		return ""
	}
	switch spec.Runtime {
	case gpu.RuntimeNvidia:
		return __("This host cannot pass an NVIDIA GPU to a container: the NVIDIA container runtime is not registered with Docker. Install nvidia-container-toolkit and run `nvidia-ctk runtime configure --runtime=docker`, then restart Docker.")
	case gpu.RuntimeROCm:
		return __("This host cannot pass an AMD GPU to a container: the ROCm device nodes (/dev/kfd, /dev/dri) are missing. Install the amdgpu kernel driver and the ROCm stack.")
	case gpu.RuntimeIntel:
		return __("This host cannot pass an Intel GPU to a container: no DRM render node (/dev/dri) is available. Install the Intel GPU driver (i915 or xe).")
	}
	return __("This host cannot pass a %s GPU to a container.", spec.Runtime)
}

// validAppName reports whether name is safe to use as a container name, an
// image tag component, and an on-disk app directory. Enforced at every app
// creation entry point (recipe, template, git).
func validAppName(name string) bool {
	return validAppNameRE.MatchString(name)
}

// Create ports Create.create: dispatch on config shape. config is either a
// string (recipe name or git URL) or a decoded JSON object.
func (m *Manager) Create(caller api.Caller, config any) *api.Result {
	cfg, _ := config.(map[string]any)
	if str, ok := config.(string); ok {
		if createDispatchGitRE.MatchString(str) || scpLikeURL.MatchString(str) {
			base := strings.TrimSuffix(filepath.Base(str), ".git")
			var name string
			m.cfg.View(func() {
				name = m.generateUniqueNameLocked(nonNameCharsRE.ReplaceAllString(base, "-"))
			})
			cfg = map[string]any{"type": "git", "url": str, "name": name}
		} else {
			cfg = map[string]any{"type": "app", "app": str}
		}
	}

	if cfgJSON, err := json.Marshal(createLogSummary(cfg)); err == nil {
		m.clog.Log("Creating app: " + string(cfgJSON))
	}

	typ, _ := cfg["type"].(string)
	if typ == "" {
		return res(false, __("Missing config type"))
	}
	if refusal := appLinkRefusal(caller, cfg); refusal != "" {
		m.clog.Log("Create: %s", refusal)
		return res(false, refusal)
	}

	switch typ {
	case "app":
		return m.createFromRecipe(caller, cfg)
	case "git", "github": // github is a legacy alias
		return m.createFromGit(caller, cfg)
	case "template":
		return m.createFromTemplatePayload(caller, cfg)
	default:
		return res(false, __("Unknown config type: %s", typ))
	}
}

// createLogFields are the members of a create payload that are safe to log.
// It is an allowlist because the payload carries secrets under many names: a
// git token, env values at the top level and per template member, and config
// file contents.
var createLogFields = []string{"type", "app", "name", "url", "branch", "image", "dev"}

// createLogSummary is the loggable part of a create payload, plus the member
// names of a template so the line still says what was deployed.
func createLogSummary(cfg map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range createLogFields {
		if v, ok := cfg[k]; ok {
			out[k] = v
		}
	}
	if apps, _ := cfg["apps"].(map[string]any); len(apps) > 0 {
		keys := make([]string, 0, len(apps))
		for k := range apps {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out["apps"] = keys
	}
	return out
}

// tryLockCreating claims a creation slot for name.
func (m *Manager) tryLockCreating(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.creating[name] {
		return false
	}
	m.creating[name] = true
	return true
}

// lockNewName claims the creation slot of a name no app holds, or returns
// the refusal. The existence check is repeated under the slot: a create of
// the same name that finished between a caller's first check and its lock
// has added its record by then.
func (m *Manager) lockNewName(name string) *api.Result {
	if !m.tryLockCreating(name) {
		return res(false, __("App %s is already being created", name))
	}
	exists := false
	m.cfg.View(func() { exists = m.getLocked(name) != nil })
	if exists {
		m.unlockCreating(name)
		return res(false, __("App %s already exists", name))
	}
	return nil
}

func (m *Manager) unlockCreating(name string) {
	m.mu.Lock()
	delete(m.creating, name)
	m.mu.Unlock()
}

func (m *Manager) isCreating(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.creating[name]
}

// createFromRecipe ports #fromRecipe: single-app Hub recipes ("mysql").
func (m *Manager) createFromRecipe(caller api.Caller, cfg map[string]any) *api.Result {
	appType, _ := cfg["app"].(string)
	customName, _ := cfg["name"].(string)

	if appType == "" {
		m.clog.Log("createFromRecipe: Missing app type")
		return res(false, __("Missing app type"))
	}

	m.clog.Log("createFromRecipe: Fetching recipe for %s", appType)

	if m.deps.Hub == nil {
		return res(false, __("Could not find recipe for %s: %s", appType, "Hub is not available"))
	}
	recipe, err := m.deps.Hub.GetApp(appType)
	if err != nil {
		m.clog.Error("createFromRecipe: Failed to fetch recipe: %s", err.Error())
		return res(false, __("Could not find recipe for %s: %s", appType, err.Error()))
	}

	if imageOverride, _ := cfg["image"].(string); imageOverride != "" {
		recipe["image"] = imageOverride
	}

	// The Cloud attaches the GPU request to the create payload; a recipe may
	// also declare one for images that only ship an accelerated variant. The
	// payload wins. Validated here so a bad request fails the create instead
	// of crash-looping a CUDA image on the CPU.
	gpuSpec, err := parseGPURequest(cfg["gpu"], recipe["gpu"])
	if err != nil {
		m.clog.Log("createFromRecipe: %s", err.Error())
		return res(false, __("Invalid GPU configuration: %s", err.Error()))
	}
	if reason := m.checkGPUHost(gpuSpec); reason != "" {
		m.clog.Log("createFromRecipe: GPU pre-flight failed for %s: %s", appType, reason)
		return res(false, reason)
	}

	kernelSpec, err := parseKernelRequest(cfg, recipe)
	if err != nil {
		m.clog.Log("createFromRecipe: %s", err.Error())
		return res(false, __("Invalid kernel configuration: %s", err.Error()))
	}

	resourceSpec, err := parseResourcesRequest(cfg, recipe)
	if err != nil {
		m.clog.Log("createFromRecipe: %s", err.Error())
		return res(false, __("Invalid resource configuration: %s", err.Error()))
	}

	backupSpec, err := parseBackupRequest(cfg, recipe)
	if err != nil {
		m.clog.Log("createFromRecipe: %s", err.Error())
		return res(false, __("Invalid backup configuration: %s", err.Error()))
	}

	// Template detection: multi-app stacks are delegated to the template
	// handler.
	recipeName, _ := recipe["name"].(string)
	if apps, _ := recipe["apps"].(map[string]any); len(apps) > 0 {
		baseName := customName
		if baseName == "" {
			m.cfg.View(func() { baseName = m.generateUniqueNameLocked(recipeName) })
		}
		return m.createFromTemplate(caller, baseName, recipeName, apps, cfg)
	}

	name := customName
	exists := false
	m.cfg.View(func() {
		if name == "" {
			name = m.generateUniqueNameLocked(recipeName)
		}
		exists = m.getLocked(name) != nil
	})
	m.clog.Log("createFromRecipe: Using name: %s", name)

	if !validAppName(name) {
		m.clog.Log("createFromRecipe: Invalid app name: %s", name)
		return res(false, __("Invalid app name."))
	}

	if exists {
		m.clog.Log("createFromRecipe: App %s already exists", name)
		return res(false, __("App %s already exists", name))
	}
	if refusal := m.lockNewName(name); refusal != nil {
		m.clog.Log("createFromRecipe: App %s exists or is being created", name)
		return refusal
	}
	defer m.unlockCreating(name)
	// Under the lock: a create of the same name that ended a moment ago
	// has left its directory.
	if refusal := appBindRefusal(caller, filepath.Join(m.appsPath(), name), toMapSlice(recipe["volumes"]), recipe["configs"]); refusal != "" {
		m.clog.Log("createFromRecipe: %s", refusal)
		return res(false, refusal)
	}

	// Register the logger SYNCHRONOUSLY to prevent races with Hub requests.
	logger := m.getLoggerInstance(name)
	m.deps.Docker.RegisterBuildLogger(name, logger)
	defer m.deps.Docker.UnregisterBuildLogger(name)

	appDir := filepath.Join(m.appsPath(), name)
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		return res(false, err.Error())
	}

	if err := logger.Init(); err != nil {
		return res(false, err.Error())
	}

	image, _ := recipe["image"].(string)
	logCtrl, err := logger.NewBuildStream(generateRuntimeID("build"), map[string]any{
		"image":    image,
		"strategy": "recipe-app",
	})
	if err != nil {
		return res(false, err.Error())
	}

	recipePorts := toMapSlice(recipe["ports"])
	recipeVolumes := toMapSlice(recipe["volumes"])
	userEnv, _ := cfg["env"].(map[string]any)

	configVolumes, err := m.writeConfigFiles(recipe["configs"], appDir)
	if err != nil {
		return res(false, err.Error())
	}

	var appID any
	m.cfg.Mutate(func() {
		app := map[string]any{
			"id":      m.getNextIDLocked(),
			"name":    name,
			"type":    "container",
			"image":   image,
			"cmd":     normalizeCmd(recipe["cmd"]),
			"ports":   toAnySlice(m.preparePorts(recipePorts)),
			"volumes": append(m.prepareVolumes(recipeVolumes, appDir), configVolumes...),
			"env":     m.mergeRecipeEnv(recipe, userEnv, name),
			"active":  true,
			"created": nowMs(),
			"status":  "installing",
		}
		if gpuSpec != nil {
			app["gpu"] = gpuSpec.Map()
		}
		kernelSpec.Apply(app)
		resourceSpec.Apply(app)
		backupSpec.Apply(app)
		appID = app["id"]
		m.apps = append(m.apps, app)
		m.saveAppsLocked()
	})

	// Publish the record before the pull: EnsureImage can run for minutes on a
	// large image, and until the Cloud sees the row there is nothing to show
	// the "installing" state on.
	m.hubTrigger("app.list")

	m.clog.Log("createFromRecipe: Starting app...")
	runErr := m.run(appID, logCtrl)
	if runErr == nil {
		m.clog.Log("createFromRecipe: App started successfully")
		m.hubTrigger("app.list")
		logCtrl.Finalize(true)
		return res(true, __("App %s created successfully.", name))
	}

	failMsg := startFailureMessage(gpuSpec, runErr)
	m.clog.Error("createFromRecipe: Failed to start app: %s", failMsg)
	m.cfg.Mutate(func() {
		filtered := m.apps[:0]
		for _, a := range m.apps {
			if a["id"] == appID {
				continue
			}
			filtered = append(filtered, a)
		}
		m.apps = filtered
		m.saveAppsLocked()
	})
	logCtrl.Finalize(false)
	return res(false, failMsg)
}

// createFromTemplatePayload ports #fromTemplatePayload: full template data
// inline from the Hub (type: 'template').
func (m *Manager) createFromTemplatePayload(caller api.Caller, cfg map[string]any) *api.Result {
	apps, _ := cfg["apps"].(map[string]any)
	name, _ := cfg["name"].(string)

	if len(apps) == 0 {
		return res(false, __("Invalid template: no apps defined."))
	}
	if name == "" {
		return res(false, __("Missing template name."))
	}

	hasCloudContainers := true
	for _, a := range apps {
		app, _ := a.(map[string]any)
		if app == nil || !jsTruthy(app["container"]) {
			hasCloudContainers = false
			break
		}
	}
	baseName := name
	if !hasCloudContainers {
		m.cfg.View(func() { baseName = m.generateUniqueNameLocked(name) })
	}
	return m.createFromTemplate(caller, baseName, name, apps, cfg)
}

// createFromTemplate ports #fromTemplate: deploy a multi-app stack as one
// atomic operation — topological start order, generated secrets, ${...}
// interpolation, env.linked wiring, automatic rollback on partial failure.
func (m *Manager) createFromTemplate(caller api.Caller, baseName, recipeName string, templateApps map[string]any, cfg map[string]any) *api.Result {
	m.clog.Log("createFromTemplate: Starting template deployment for %s (%s)", baseName, recipeName)

	if len(templateApps) == 0 {
		return res(false, __("Template %s has no apps defined.", recipeName))
	}

	// Phase 1: dependency order (Kahn's topological sort).
	orderedKeys, err := resolveTemplateDependencies(templateApps)
	if err != nil {
		return res(false, err.Error())
	}
	if keysJSON, jerr := json.Marshal(orderedKeys); jerr == nil {
		m.clog.Log("createFromTemplate: Dependency order: " + string(keysJSON))
	}

	// Phase 1b: GPU requests, validated for the whole stack before anything
	// is created — a template that asks for an impossible accelerator must
	// fail before it half-deploys and rolls back.
	gpuSpecs := map[string]*gpu.Spec{}
	for _, key := range orderedKeys {
		appDef, _ := templateApps[key].(map[string]any)
		spec, gerr := parseGPURequest(appDef["gpu"], nil)
		if gerr != nil {
			m.clog.Log("createFromTemplate: %s (%s)", gerr.Error(), key)
			return res(false, __("Invalid GPU configuration for %s: %s", key, gerr.Error()))
		}
		if reason := m.checkGPUHost(spec); reason != "" {
			m.clog.Log("createFromTemplate: GPU pre-flight failed for %s: %s", key, reason)
			return res(false, reason)
		}
		gpuSpecs[key] = spec
	}

	// Phase 1c: capability / sysctl requests, validated for the whole stack
	// for the same reason as the GPU ones — a template asking for a
	// capability ODAC will not grant must fail before it half-deploys.
	kernelSpecs := map[string]*kernel.Spec{}
	for _, key := range orderedKeys {
		appDef, _ := templateApps[key].(map[string]any)
		spec, kerr := parseKernelRequest(appDef, nil)
		if kerr != nil {
			m.clog.Log("createFromTemplate: %s (%s)", kerr.Error(), key)
			return res(false, __("Invalid kernel configuration for %s: %s", key, kerr.Error()))
		}
		kernelSpecs[key] = spec
	}

	// Phase 1d: resource sizing, same shape and same reason: a stack whose
	// detector asks for an unreadable /dev/shm must fail before any of its
	// containers exist.
	resourceSpecs := map[string]*resources.Spec{}
	for _, key := range orderedKeys {
		appDef, _ := templateApps[key].(map[string]any)
		spec, rerr := parseResourcesRequest(appDef, nil)
		if rerr != nil {
			m.clog.Log("createFromTemplate: %s (%s)", rerr.Error(), key)
			return res(false, __("Invalid resource configuration for %s: %s", key, rerr.Error()))
		}
		resourceSpecs[key] = spec
	}

	// Phase 1e: backup declarations, for the same reason.
	backupSpecs := map[string]*consistency.Spec{}
	for _, key := range orderedKeys {
		appDef, _ := templateApps[key].(map[string]any)
		spec, berr := parseBackupRequest(appDef, nil)
		if berr != nil {
			m.clog.Log("createFromTemplate: %s (%s)", berr.Error(), key)
			return res(false, __("Invalid backup configuration for %s: %s", key, berr.Error()))
		}
		backupSpecs[key] = spec
	}

	// Phase 2: container names — Cloud-provided or locally generated.
	nameMap := map[string]string{}
	var conflict *api.Result
	m.cfg.View(func() {
		for _, key := range orderedKeys {
			appDef, _ := templateApps[key].(map[string]any)
			containerName, _ := appDef["container"].(string)
			if containerName == "" {
				containerName = m.generateUniqueNameLocked(baseName + "-" + key)
			}
			if !validAppName(containerName) {
				conflict = res(false, __("Invalid app name."))
				return
			}
			if m.getLocked(containerName) != nil {
				conflict = res(false, __("App %s already exists", containerName))
				return
			}
			if m.isCreating(containerName) {
				conflict = res(false, __("App %s is already being created", containerName))
				return
			}
			for _, taken := range nameMap {
				if taken == containerName {
					conflict = res(false, __("App %s is already being created", containerName))
					return
				}
			}
			nameMap[key] = containerName
		}
	})
	if conflict != nil {
		return conflict
	}

	// Acquire creation locks for all template members, giving back the
	// ones taken when another create holds a name.
	var locked []string
	defer func() {
		for _, name := range locked {
			m.unlockCreating(name)
			m.deps.Docker.UnregisterBuildLogger(name)
		}
	}()
	for _, key := range orderedKeys {
		if refusal := m.lockNewName(nameMap[key]); refusal != nil {
			return refusal
		}
		locked = append(locked, nameMap[key])
	}

	// Phase 2b: bind sources, once every member has its directory name and
	// its lock.
	for _, key := range orderedKeys {
		appDef, _ := templateApps[key].(map[string]any)
		appDir := filepath.Join(m.appsPath(), nameMap[key])
		if refusal := appBindRefusal(caller, appDir, toMapSlice(appDef["volumes"]), appDef["configs"]); refusal != "" {
			m.clog.Log("createFromTemplate: %s (%s)", refusal, key)
			return res(false, refusal)
		}
	}

	// The records this call added: a rollback undoes only these. Another
	// app with the same template group and name (a stack the Cloud named
	// before, or another caller's) is not this call's to remove.
	var created [][2]any
	ours := func(app map[string]any) bool {
		return slices.Contains(created, [2]any{app["id"], app["name"]})
	}
	deploy := func() error {
		// Phase 3: pre-generate all environment variables.
		envMap := map[string]map[string]any{}
		for _, key := range orderedKeys {
			appDef, _ := templateApps[key].(map[string]any)
			appEnv, _ := appDef["env"].(map[string]any)
			envMap[key] = prepareEnv(appEnv, nameMap[key])
		}

		// Phase 4: interpolation context + ${...} resolution.
		context := map[string]any{}
		for _, key := range orderedKeys {
			context[key] = map[string]any{"env": envMap[key], "name": nameMap[key]}
		}
		for _, key := range orderedKeys {
			envMap[key] = interpolateTemplateVars(envMap[key], context)
		}

		// User-provided env overrides (resolve directives on them too, so an
		// unresolved {generate: true} cannot overwrite a generated value).
		userEnv, _ := cfg["env"].(map[string]any)
		for _, key := range orderedKeys {
			if override, _ := userEnv[key].(map[string]any); override != nil {
				for k, v := range prepareEnv(override, nameMap[key]) {
					envMap[key][k] = v
				}
			}
		}

		// Phase 5: create and start each app in dependency order.
		for _, key := range orderedKeys {
			appDef, _ := templateApps[key].(map[string]any)
			containerName := nameMap[key]
			appDir := filepath.Join(m.appsPath(), containerName)

			if err := os.MkdirAll(appDir, 0o755); err != nil {
				return err
			}

			logger := m.getLoggerInstance(containerName)
			m.deps.Docker.RegisterBuildLogger(containerName, logger)
			if err := logger.Init(); err != nil {
				return err
			}

			image, _ := appDef["image"].(string)
			logCtrl, err := logger.NewBuildStream(generateRuntimeID("build"), map[string]any{
				"image":    image,
				"strategy": "template-app",
				"template": map[string]any{"group": baseName, "role": key},
			})
			if err != nil {
				return err
			}

			linkedNames := []any{}
			if linked, _ := appDef["linked"].([]any); linked != nil {
				for _, dep := range linked {
					depKey, _ := dep.(string)
					if mapped := nameMap[depKey]; mapped != "" {
						linkedNames = append(linkedNames, mapped)
					}
				}
			}

			configVolumes, err := m.writeConfigFiles(appDef["configs"], appDir)
			if err != nil {
				return err
			}

			var appID any
			m.cfg.Mutate(func() {
				app := map[string]any{
					"id":      m.getNextIDLocked(),
					"name":    containerName,
					"type":    "container",
					"image":   image,
					"cmd":     normalizeCmd(appDef["cmd"]),
					"ports":   toAnySlice(m.preparePorts(toMapSlice(appDef["ports"]))),
					"volumes": append(m.prepareVolumes(toMapSlice(appDef["volumes"]), appDir), configVolumes...),
					"env":     map[string]any{"manual": envMap[key], "linked": linkedNames},
					"template": map[string]any{
						"group": baseName,
						"name":  recipeName,
						"role":  key,
					},
					"active":  true,
					"created": nowMs(),
					"status":  "installing",
				}
				if spec := gpuSpecs[key]; spec != nil {
					app["gpu"] = spec.Map()
				}
				kernelSpecs[key].Apply(app)
				resourceSpecs[key].Apply(app)
				backupSpecs[key].Apply(app)
				appID = app["id"]
				m.apps = append(m.apps, app)
				m.saveAppsLocked()
			})
			created = append(created, [2]any{appID, containerName})

			m.hubTrigger("app.list")

			m.clog.Log("createFromTemplate: Starting %s [%s] (%s)...", containerName, key, image)

			if runErr := m.run(appID, logCtrl); runErr != nil {
				logCtrl.Finalize(false)
				return errors.New(__("Failed to start %s (%s): %s", containerName, key,
					startFailureMessage(gpuSpecs[key], runErr)))
			}
			logCtrl.Finalize(true)

			m.clog.Log("createFromTemplate: %s started successfully", containerName)
		}

		m.hubTrigger("app.list")
		return nil
	}

	if err := deploy(); err != nil {
		m.clog.Error("createFromTemplate: Deployment failed, initiating rollback: %s", err.Error())

		// Rollback: stop and remove the members this call created.
		var rollback []map[string]any
		m.cfg.View(func() {
			for _, app := range m.apps {
				if ours(app) {
					rollback = append(rollback, map[string]any{"id": app["id"], "name": app["name"]})
				}
			}
		})
		for _, app := range rollback {
			m.Stop(app["id"])
			name, _ := app["name"].(string)
			m.deps.Docker.Remove(name)
		}
		m.cfg.Mutate(func() {
			filtered := m.apps[:0]
			for _, app := range m.apps {
				if ours(app) {
					continue
				}
				filtered = append(filtered, app)
			}
			m.apps = filtered
			m.saveAppsLocked()
		})

		return res(false, err.Error())
	}

	// Recompute the member list for the success message (deploy() started
	// every ordered key or errored out above).
	names := make([]string, len(orderedKeys))
	for i, key := range orderedKeys {
		names[i] = nameMap[key]
	}
	return res(true, __("Template %s deployed successfully: %s", recipeName, strings.Join(names, ", ")))
}

// createFromGit ports #fromGit.
func (m *Manager) createFromGit(caller api.Caller, cfg map[string]any) *api.Result {
	url, _ := cfg["url"].(string)
	token, _ := cfg["token"].(string)
	branch, _ := cfg["branch"].(string)
	name, _ := cfg["name"].(string)
	dev := cfg["dev"] == true

	m.clog.Log("createFromGit: Starting git deployment")
	m.clog.Log("createFromGit: URL: %s, Branch: %s, Name: %s", url, branch, name)

	if url == "" {
		return res(false, __("Missing git URL"))
	}
	// Security: validate the URL to prevent command injection.
	if hasIllegalURLChars(url) {
		return res(false, __("Invalid Git URL: Contains illegal characters."))
	}
	if !validGitURL(url, true) {
		return res(false, __("Invalid Git URL: Unsupported protocol."))
	}
	if !validBranch(branch) {
		return res(false, __("Invalid branch name format."))
	}
	if name == "" {
		return res(false, __("Missing app name"))
	}
	// Validate the app name: blocks path traversal and shell metacharacters
	// that would otherwise be interpolated into "odac-app-"+name and passed to
	// the `docker build -t` command run with host docker.sock access.
	if !validAppName(name) {
		return res(false, __("Invalid app name."))
	}

	// Validated before the clone: an unknown capability is a payload bug,
	// and finding it out after a multi-minute clone and build wastes both.
	kernelSpec, kerr := parseKernelRequest(cfg, nil)
	if kerr != nil {
		m.clog.Log("createFromGit: %s", kerr.Error())
		return res(false, __("Invalid kernel configuration: %s", kerr.Error()))
	}

	resourceSpec, rerr := parseResourcesRequest(cfg, nil)
	if rerr != nil {
		m.clog.Log("createFromGit: %s", rerr.Error())
		return res(false, __("Invalid resource configuration: %s", rerr.Error()))
	}

	backupSpec, berr := parseBackupRequest(cfg, nil)
	if berr != nil {
		m.clog.Log("createFromGit: %s", berr.Error())
		return res(false, __("Invalid backup configuration: %s", berr.Error()))
	}

	rawRuntime, hasRuntime := cfg["runtime"]
	override, _, oerr := parseRuntimeOverride(rawRuntime, hasRuntime)
	if oerr != nil {
		m.clog.Log("createFromGit: %s", oerr.Error())
		return res(false, oerr.Error())
	}

	exists := false
	m.cfg.View(func() { exists = m.getLocked(name) != nil })
	if exists {
		return res(false, __("App %s already exists", name))
	}
	if refusal := m.lockNewName(name); refusal != nil {
		return refusal
	}
	defer m.unlockCreating(name)

	logger := m.getLoggerInstance(name)
	m.deps.Docker.RegisterBuildLogger(name, logger)
	defer m.deps.Docker.UnregisterBuildLogger(name)

	appDir := filepath.Join(m.appsPath(), name)
	m.clog.Log("createFromGit: App directory: %s", appDir)

	// Only the operator may replace what an earlier app of the name left.
	if !caller.Root && leftBehind(appDir) {
		return res(false, __("The directory of an earlier app named %s is still on disk. An app may only create an app under a name that left nothing behind.", name))
	}
	if _, err := os.Stat(appDir); err == nil {
		m.clog.Log("createFromGit: Removing existing directory")
		if err := os.RemoveAll(appDir); err != nil {
			return res(false, err.Error())
		}
	}
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		return res(false, err.Error())
	}

	if err := logger.Init(); err != nil {
		return res(false, err.Error())
	}

	imageName := buildRepo(name)
	logCtrl, err := logger.NewBuildStream(generateRuntimeID("build"), map[string]any{
		"image":    imageName,
		"strategy": "git-app",
	})
	if err != nil {
		return res(false, err.Error())
	}

	fail := func(err error) *api.Result {
		m.clog.Error("createFromGit: Failed: %s", err.Error())
		logCtrl.Finalize(false)
		if _, statErr := os.Stat(appDir); statErr == nil {
			os.RemoveAll(appDir)
		}
		return res(false, err.Error())
	}

	m.clog.Log("createFromGit: Cloning repository...")
	logCtrl.StartPhase("git_clone")
	head, err := m.deps.Docker.CloneRepo(url, branch, appDir, token, logCtrl)
	if err != nil {
		return fail(err)
	}
	logCtrl.EndPhase("git_clone", true)
	m.clog.Log("createFromGit: Clone successful")

	m.clog.Log("createFromGit: Building image...")
	built, err := m.deps.Docker.Build(appDir, imageName, name, override, logCtrl)
	m.trimBuildCache()
	recordBuildRuntime(logCtrl, built)
	if err != nil {
		return fail(err)
	}
	m.clog.Log("createFromGit: Build successful")

	// Auto-detect the port from image EXPOSE unless manually specified.
	detectedPort := 3000
	if p, present := cfg["port"]; present {
		if n, ok := jsNumber(p); ok {
			detectedPort = int(n)
		}
	} else if exposed := m.deps.Docker.GetImageExposedPorts(imageName); len(exposed) > 0 {
		detectedPort = exposed[0]
		m.clog.Log("createFromGit: Auto-detected port from image: %s", itoa(detectedPort))
	}

	repo, provider := gitMetadata(url)
	gitBranch := branch
	if gitBranch == "" {
		gitBranch = "main"
	}

	// env may be the structured {manual, linked} shape or a legacy flat map;
	// a top-level `linked` list applies only to the legacy shape.
	env, _ := cfg["env"].(map[string]any)
	linked, _ := cfg["linked"].([]any)
	var envManual any = map[string]any{}
	var envLinked any = []any{}
	if isNewEnvStructure(env) {
		if manual, _ := env["manual"].(map[string]any); manual != nil {
			envManual = manual
		}
		if l, _ := env["linked"].([]any); l != nil {
			envLinked = l
		}
	} else {
		if env != nil {
			envManual = env
		}
		if linked != nil {
			envLinked = linked
		}
	}

	var appID any
	var idNum float64
	held := false
	m.cfg.Mutate(func() {
		idNum = m.getNextIDLocked()
		// Held before the record is visible, so no operation that finds
		// the new id (restart, stop, delete) can take the app before its
		// first start.
		if held = m.reserveProcessing(idNum); !held {
			return
		}
		app := map[string]any{
			"id":   idNum,
			"name": name,
			"type": "git",
			"git": map[string]any{
				"repo":     repo,
				"branch":   gitBranch,
				"provider": provider,
			},
			"url":     url,
			"image":   imageName,
			"env":     map[string]any{"manual": envManual, "linked": envLinked},
			"ports":   []any{map[string]any{"host": ports.Proxy, "container": float64(detectedPort)}},
			"dev":     dev,
			"active":  true,
			"created": nowMs(),
			"status":  "starting",
		}
		if branch != "" {
			app["branch"] = branch
		}
		// The image is built, so these describe what the record now runs.
		if rt := built.Map(); rt != nil {
			app["runtime"] = rt
		}
		if commit := deployedCommit(head, ""); commit != "" {
			app["commitSha"] = commit
		}
		applyRuntimeOverrideLocked(app, override)
		kernelSpec.Apply(app)
		resourceSpec.Apply(app)
		backupSpec.Apply(app)
		appID = app["id"]
		m.apps = append(m.apps, app)
		m.saveAppsLocked()
	})
	if !held {
		logCtrl.Finalize(false)
		return res(false, __("App %s is already being processed.", name))
	}
	m.reportHeld(idNum)

	m.hubTrigger("app.list")

	m.clog.Log("createFromGit: Starting container...")
	logCtrl.StartPhase("start_new_container")
	if err := m.startCreatedGitApp(idNum); err != nil {
		return fail(err)
	}
	logCtrl.EndPhase("start_new_container", true)

	runningState := map[string]any{"status": "running", "started": nowMs()}
	// The first build is live: keep it, and drop any tag a deleted app of
	// the same name left behind, so it never becomes this app's target.
	recordBuildCommit(logCtrl, deployedCommit(head, ""))
	tagged := m.tagBuild(name, imageName, logCtrl.ID())
	if tagged {
		runningState[buildIDKey] = logCtrl.ID()
	}
	m.set(appID, runningState)
	if tagged {
		m.retainBuilds(name, logCtrl.ID(), true)
	}
	m.spawn(func() {
		if scanErr := m.scanAndSaveHTTPStatus(appID); scanErr != nil {
			m.clog.Error("HTTP scan failed for %s: %s", name, scanErr.Error())
		}
	})
	m.clog.Log("createFromGit: App started successfully")

	m.hubTrigger("app.list")

	logCtrl.Finalize(true)
	return res(true, __("App %s deployed successfully.", name))
}

// ---- helpers (template & env preparation) ----

// resolveTemplateDependencies ports #resolveTemplateDependencies: Kahn's
// topological sort over `linked` edges, detecting undefined and circular
// dependencies. Keys with equal in-degree keep... Node's Object.keys
// insertion order, which a Go map cannot reproduce — sorted key order is
// used instead (deterministic; only the start order of independent apps
// differs, never dependency correctness).
func resolveTemplateDependencies(templateApps map[string]any) ([]string, error) {
	keys := make([]string, 0, len(templateApps))
	for k := range templateApps {
		keys = append(keys, k)
	}
	sortStrings(keys)

	adjacency := map[string][]string{}
	inDegree := map[string]int{}
	for _, key := range keys {
		adjacency[key] = nil
		inDegree[key] = 0
	}

	for _, key := range keys {
		appDef, _ := templateApps[key].(map[string]any)
		deps, _ := appDef["linked"].([]any)
		for _, d := range deps {
			dep, _ := d.(string)
			if _, ok := inDegree[dep]; !ok {
				return nil, errors.New(__("Template dependency \"%s\" (required by \"%s\") is not defined.", dep, key))
			}
			adjacency[dep] = append(adjacency[dep], key)
			inDegree[key]++
		}
	}

	queue := make([]string, 0, len(keys))
	for _, k := range keys {
		if inDegree[k] == 0 {
			queue = append(queue, k)
		}
	}

	var sorted []string
	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		sorted = append(sorted, node)
		for _, neighbor := range adjacency[node] {
			inDegree[neighbor]--
			if inDegree[neighbor] == 0 {
				queue = append(queue, neighbor)
			}
		}
	}

	if len(sorted) != len(keys) {
		return nil, errors.New(__("Circular dependency detected in template."))
	}
	return sorted, nil
}

// interpolateTemplateVars ports #interpolateTemplateVars: resolve
// ${appKey.name} and ${appKey.env.VAR} references in env values.
func interpolateTemplateVars(env map[string]any, context map[string]any) map[string]any {
	resolved := make(map[string]any, len(env))
	for key, value := range env {
		str, isStr := value.(string)
		if !isStr {
			resolved[key] = value
			continue
		}
		resolved[key] = templateVarRE.ReplaceAllStringFunc(str, func(match string) string {
			sub := templateVarRE.FindStringSubmatch(match)
			appCtx, ok := context[sub[1]].(map[string]any)
			if !ok {
				return match
			}
			var current any = appCtx
			for _, part := range strings.Split(sub[2], ".") {
				cm, isMap := current.(map[string]any)
				if !isMap {
					return match
				}
				next, present := cm[part]
				if !present {
					return match
				}
				current = next
			}
			return jsString(current)
		})
	}
	return resolved
}

// mergeRecipeEnv ports #mergeRecipeEnv: recipe defaults + user overrides
// (directives resolved on both sides), linked lists unioned.
func (m *Manager) mergeRecipeEnv(recipe map[string]any, userEnv map[string]any, containerName string) map[string]any {
	recipeEnv, _ := recipe["env"].(map[string]any)
	defaultEnv := prepareEnv(recipeEnv, containerName)
	defaultLinked, _ := recipe["linked"].([]any)

	userIsStructured := isNewEnvStructure(userEnv)
	userManual := getManualEnv(userEnv)
	var userLinked []any
	if userIsStructured {
		userLinked, _ = userEnv["linked"].([]any)
	}

	manual := map[string]any{}
	for k, v := range defaultEnv {
		manual[k] = v
	}
	for k, v := range prepareEnv(userManual, containerName) {
		manual[k] = v
	}

	linked := []any{}
	seen := map[any]bool{}
	for _, l := range append(append([]any{}, defaultLinked...), userLinked...) {
		if !seen[l] {
			seen[l] = true
			linked = append(linked, l)
		}
	}

	return map[string]any{"manual": manual, "linked": linked}
}

// prepareEnv ports #prepareEnv: resolve directive objects, pass scalars
// through.
func prepareEnv(recipeEnv map[string]any, containerName string) map[string]any {
	env := map[string]any{}
	for key, value := range recipeEnv {
		if directive, _ := value.(map[string]any); directive != nil {
			env[key] = resolveEnvDirective(directive, containerName)
		} else {
			env[key] = value
		}
	}
	return env
}

// resolveEnvDirective ports #resolveEnvDirective: {type: 'container'} ->
// container name, {type/legacy 'generate'} -> random secret; anything else
// passes through unresolved.
func resolveEnvDirective(directive map[string]any, containerName string) any {
	typ, _ := directive["type"].(string)
	if typ == "" {
		if _, ok := directive["generate"]; ok { // legacy spelling
			typ = "generate"
		}
	}

	switch typ {
	case "container":
		return containerName
	case "generate":
		length := 16
		if n, ok := jsNumber(directive["length"]); ok && n > 0 {
			length = int(n)
		}
		return generatePassword(length)
	default:
		return directive
	}
}

// normalizeCmd ports #normalizeCmd: string -> whitespace split, empty ->
// null. Null IS persisted (config-schema.md).
func normalizeCmd(cmd any) any {
	switch x := cmd.(type) {
	case nil:
		return nil
	case []any:
		if len(x) == 0 {
			return nil
		}
		return x
	case string:
		if x == "" {
			return nil
		}
		fields := strings.Fields(x)
		if len(fields) == 0 {
			return nil
		}
		out := make([]any, len(fields))
		for i, f := range fields {
			out[i] = f
		}
		return out
	}
	return nil
}

// writeConfigFiles ports #writeConfigFiles: write recipe-defined config
// files under <appDir>/configs and return their volume mappings.
func (m *Manager) writeConfigFiles(configs any, appDir string) ([]any, error) {
	list, _ := configs.([]any)
	if len(list) == 0 {
		return []any{}, nil
	}

	volumes := []any{}
	configBase := filepath.Join(appDir, "configs")

	for _, raw := range list {
		cfg, _ := raw.(map[string]any)
		if cfg == nil {
			continue
		}
		cfgPath, _ := cfg["path"].(string)
		content, hasContent := cfg["content"]
		if cfgPath == "" || !hasContent || content == nil {
			continue
		}

		// The target is a path inside the container, so it is a slash path
		// regardless of the host OS. Docker rejects a non-absolute mount
		// destination, and path.Clean resolves every ".." on an absolute
		// path, so a cleaned absolute target cannot escape.
		target := path.Clean(cfgPath)
		if !path.IsAbs(target) {
			m.clog.Error("writeConfigFiles: Skipping config path that is not absolute: %s", cfgPath)
			continue
		}

		hostFile := filepath.Join(configBase, filepath.FromSlash(target))
		if !strings.HasPrefix(filepath.Clean(hostFile), configBase+string(filepath.Separator)) {
			m.clog.Error("writeConfigFiles: Resolved path escapes sandbox: %s", cfgPath)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(hostFile), 0o755); err != nil {
			return volumes, err
		}

		data, err := configContent(content)
		if err != nil {
			return volumes, err
		}
		if err := os.WriteFile(hostFile, []byte(data), 0o644); err != nil {
			return volumes, err
		}

		volumes = append(volumes, map[string]any{"host": hostFile, "container": target})
		m.clog.Log("writeConfigFiles: Wrote %s ("+itoa(len(data))+" bytes)", cfgPath)
	}

	return volumes, nil
}

// configContent renders a config file body. A string is written verbatim, so
// any text format (YAML, INI, nginx.conf) passes through untouched. A list of
// strings is joined into lines, the natural way to write a multi-line file in
// a JSON recipe. Anything else falls back to JSON.
func configContent(content any) (string, error) {
	switch v := content.(type) {
	case string:
		return v, nil
	case []any:
		lines := make([]string, 0, len(v))
		for _, item := range v {
			line, ok := item.(string)
			if !ok {
				lines = nil
				break
			}
			lines = append(lines, line)
		}
		if lines != nil {
			if len(lines) == 0 {
				return "", nil
			}
			return strings.Join(lines, "\n") + "\n", nil
		}
	}
	marshaled, err := json.MarshalIndent(content, "", "  ")
	if err != nil {
		return "", err
	}
	return string(marshaled), nil
}

// toMapSlice converts a decoded-JSON array to []map[string]any, dropping
// non-map entries.
func toMapSlice(v any) []map[string]any {
	list, _ := v.([]any)
	if list == nil {
		return nil
	}
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		if entry, _ := item.(map[string]any); entry != nil {
			out = append(out, entry)
		}
	}
	return out
}

func toAnySlice(list []map[string]any) []any {
	out := make([]any, len(list))
	for i, e := range list {
		out[i] = e
	}
	return out
}

// startCreatedGitApp starts a new git app under the processing lock its
// create took before announcing it, like run does for a recipe: its release
// is what tells the pulse that a container list taken before it ended is too
// old to restart the app on.
func (m *Manager) startCreatedGitApp(id float64) error {
	defer m.unlockProcessing(id)
	return m.runGitApp(id, "")
}
