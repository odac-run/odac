package appmgr

import (
	"os"
	"path/filepath"

	"odac/internal/api"
	"odac/internal/applog"
)

// newGitSource clones a repository into a new app's directory, which stays as
// the checkout later deploys fetch into.
func (m *Manager) newGitSource(name, url, branch, token string, dev bool) *codeSource {
	appDir := filepath.Join(m.appsPath(), name)
	head := ""
	return &codeSource{
		typ: typeGit, strategy: "git-app", step: "git fetch",
		prepare: func(log *applog.BuildControl) (string, error) {
			m.clog.Log("Create %s: Cloning into %s", name, appDir)
			if err := os.RemoveAll(appDir); err != nil {
				return "", err
			}
			if err := os.MkdirAll(appDir, 0o755); err != nil {
				return "", err
			}
			log.StartPhase("git_clone")
			var err error
			if head, err = m.deps.Docker.CloneRepo(url, branch, appDir, token, log); err != nil {
				return "", err
			}
			log.EndPhase("git_clone", true)
			return appDir, nil
		},
		describe: func(app map[string]any) {
			repo, provider := gitMetadata(url)
			gitBranch := branch
			if gitBranch == "" {
				gitBranch = "main"
			}
			app["git"] = map[string]any{"repo": repo, "branch": gitBranch, "provider": provider}
			app["url"] = url
			app["dev"] = dev
			if branch != "" {
				app["branch"] = branch
			}
			if commit := deployedCommit(head, ""); commit != "" {
				app["commitSha"] = commit
			}
		},
		summarize: func(log *applog.BuildControl) { recordBuildCommit(log, deployedCommit(head, "")) },
		// A recorded app that did not start is started again by the pulse. Its
		// directory holds its volumes, and in dev mode the code it runs.
		failed: func(recorded bool) {
			if !recorded {
				os.RemoveAll(appDir)
			}
		},
	}
}

// gitRedeployRefusal validates a redeploy's overrides of a git app, by the
// rules createFromGit applies.
func gitRedeployRefusal(payload RedeployPayload) *api.Result {
	if payload.Source != "" {
		return res(false, __("This app is deployed from its repository, not from an uploaded file."))
	}
	if payload.URL != "" {
		if hasIllegalURLChars(payload.URL) {
			return res(false, __("Invalid Git URL: Contains illegal characters."))
		}
		if !validGitURL(payload.URL, true) {
			return res(false, __("Invalid Git URL: Unsupported protocol."))
		}
	}
	if payload.CommitSha != "" && !commitShaRE.MatchString(payload.CommitSha) {
		return res(false, __("Invalid commit SHA format."))
	}
	if !validBranch(payload.Branch) {
		return res(false, __("Invalid branch name format."))
	}
	return nil
}

// redeployGitSource brings an app's checkout to the requested commit. app is a
// copy of its record.
func (m *Manager) redeployGitSource(name string, app map[string]any, payload RedeployPayload) *codeSource {
	appDir := filepath.Join(m.appsPath(), name)
	targetURL := payload.URL
	if targetURL == "" {
		targetURL, _ = app["url"].(string)
	}
	targetBranch := payload.Branch
	if targetBranch == "" {
		targetBranch, _ = app["branch"].(string)
	}
	if targetBranch == "" {
		targetBranch = "main"
	}
	head := ""

	return &codeSource{
		typ: typeGit, strategy: "git-app", step: "git fetch",
		prepare: func(log *applog.BuildControl) (string, error) {
			commitLabel := payload.CommitSha
			if commitLabel == "" {
				commitLabel = "HEAD"
			}
			m.log.Log("Fetching %s (branch: %s, commit: %s)", name, targetBranch, commitLabel)

			var err error
			if _, statErr := os.Stat(filepath.Join(appDir, ".git")); statErr == nil {
				// Fast path: incremental fetch (delta download only).
				log.StartPhase("git_pull")
				if head, err = m.deps.Docker.FetchRepo(targetURL, targetBranch, appDir, payload.Token, payload.CommitSha, log); err != nil {
					return "", err
				}
				log.EndPhase("git_pull", true)
				return appDir, nil
			}

			// Fallback: fresh clone for legacy apps where .git was removed.
			log.StartPhase("git_clone")
			m.log.Log("No .git found in %s, performing fresh clone", name)
			if err := os.RemoveAll(appDir); err != nil {
				return "", err
			}
			if err := os.MkdirAll(appDir, 0o755); err != nil {
				return "", err
			}
			if head, err = m.deps.Docker.CloneRepo(targetURL, targetBranch, appDir, payload.Token, log); err != nil {
				return "", err
			}
			// A clone checks out the branch head, so a pinned commit is fetched
			// onto it, or the deploy would build a commit nobody asked for.
			if payload.CommitSha != "" {
				if head, err = m.deps.Docker.FetchRepo(targetURL, targetBranch, appDir, payload.Token, payload.CommitSha, log); err != nil {
					return "", err
				}
			}
			log.EndPhase("git_clone", true)
			return appDir, nil
		},
		describe: func(app map[string]any) {
			if commit := deployedCommit(head, payload.CommitSha); commit != "" {
				app["commitSha"] = commit
			} else {
				// Unknown is better than the previous deploy's commit.
				delete(app, "commitSha")
			}
			if payload.Branch == "" && payload.URL == "" {
				return
			}
			if payload.Branch != "" {
				app["branch"] = targetBranch
			}
			if payload.URL != "" {
				app["url"] = payload.URL
			}
			if meta, _ := app["git"].(map[string]any); meta != nil {
				// A copy: the config store's saver may be reading the old one.
				meta = copyMap(meta)
				meta["repo"], meta["provider"] = gitMetadata(targetURL)
				meta["branch"] = targetBranch
				app["git"] = meta
			}
		},
		summarize: func(log *applog.BuildControl) {
			recordBuildCommit(log, deployedCommit(head, payload.CommitSha))
		},
	}
}
