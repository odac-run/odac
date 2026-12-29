# ODAC Agent Protocol (AGENTS.md)

Rules for working on ODAC. This repository is public.

## 1. The ODAC Architecture
ODAC is a single Go module (`odac`) producing seven binaries, shipped as one Docker image.
- **Layout**: entry points live under `cmd/` (`odac` CLI, `odac-server` orchestrator, `odac-watchdog` supervisor, `odac-proxy`, `odac-dns`, `odac-mail` data plane, `odac-backup` per-job backup runner); all shared code lives under `internal/`.
- **Boundaries**: the CLI talks to the server over the TCP API socket (`internal/apiproto`, 127.0.0.1:1453); the server drives the data-plane daemons over their unix-socket control APIs (`internal/dataplane`). Cross-binary contracts are pinned: never change a wire format casually.
- **Collaborators as interfaces**: packages depend on narrow interfaces (see `internal/appmgr`, `internal/hub`), wired together in `cmd/odac-server/main.go`. Follow that pattern; avoid global state.
- **Failure domains**: each data-plane binary is a separate OS process and therefore its own crash domain: a panic in `odac-mail` cannot take down the proxy, DNS, or the server. Reason about reliability at that granularity, never as "one panic kills the platform". The flip side: `internal/dataplane` respawns a dead daemon on the 1-second check tick with no backoff or retry ceiling, so a remotely triggerable panic degrades into a respawn loop, a full outage for that service that still reports healthy to the watchdog, because every probe hits a freshly started process.
- **Native Builder**: use the internal builder (`internal/docker`). Do not introduce Nixpacks or other external builders.

## 2. Scoped Rules (read before you touch the area)
Most architectural invariants live next to the code they govern, in a package-level `AGENTS.md` (Claude Code loads the sibling `CLAUDE.md` shim automatically when it reads a file there). Each rule records a bug that happened or a decision that was made deliberately, so **read the matching file before changing code in that area, even when you only grep or edit without opening files there**:

| Area | File | Covers |
|---|---|---|
| Backups | `internal/backup/AGENTS.md` | odac-backup boundary and wire protocol, helper containment, thinning, shared targets, verification, consistency and dumps, scheduling and handover, restores, snapshots, server identity, owner claims, settings secrets |
| Analytics (server) | `internal/analytics/AGENTS.md` | proxy drain and final drain, collection gating, spool immutability and drop accounting, update-overlap locking, GeoIP install by rename, no personal data, end-to-end test |
| Error reports | `internal/report/AGENTS.md` | what a report may hold, crash trace parsing, crash file locks, unasked deaths, recovered panics, failed installs and updates, consent, the queue and batches. **Read it before adding a `recover` or a report field.** |
| Proxy | `internal/proxy/AGENTS.md` | analytics capture (no blocking, bounded buffers, salt and raw data never leave, panics recovered), linear host resolution, HTTP/3 handover, cache and `ModifyResponse`, `Rewrite` vs `Director`, page cache, verdict cache, early hints, unix socket dial, signed connection headers |
| Domains / SSL / mTLS | `internal/domains/AGENTS.md` | certificate issuance (preflight, holds, Let's Encrypt limits), client certificate policy, scope, per-host issuers, imports, CA keys, certificate store, app narrowing of mTLS actions |
| DNS nameservers | `internal/dataplane/AGENTS.md` | per-zone nameserver hosts, sticky automatic address, retired names, operator records |
| Mail | `internal/mail/AGENTS.md` | raw-first storage, attachments index, write paths, spam screening, TNEF, flags JSON, blob sweeper, outbound queue, `mail.send` narrowing |
| App manager | `internal/appmgr/AGENTS.md` | Blue-Green/ZDD and host networking, network mode vs isolation, kernel caps, resources, GPU, `app.list` reporting, runtime backfill and overrides, image set and rollback, build tags, built and uploaded apps, networks, config lock and Docker probes, proxy socket dirs, runtime log resume |
| Docker / builder | `internal/docker/AGENTS.md` | builder image refresh, build sandbox and git hardening |
| Uploaded sources | `internal/source/AGENTS.md` | archive unpacking limits and links, what is left out, download checks, edge address |
| Run directories | `internal/rundir/AGENTS.md` | what `/odac` may hold, control socket placement |
| Hub link | `internal/hub/AGENTS.md` | unsigned disconnect frames and the 1008 close, plan_suspended backoff, token_invalid credential wipe, relink, command table order |
| API | `internal/api/AGENTS.md` | app API grants, actions closed to app tokens, `app.api` validation. **Read it before adding any API action.** |

A new invariant goes into the file of the area it governs (create one, with its `CLAUDE.md` shim, for a new area and add a row here). Only facts that span the whole system belong in section 1.

## 3. Core Directives (Non-Negotiable)

### A. Concurrency
- Goroutines must be tracked and stoppable; guard shared state; new tests must stay `-race` clean.

### B. Engineering Standards
- **Toolchain Gates**: after ANY code modification run `gofmt -l .` (must print nothing), `go vet ./...` and `go test ./...`, all clean before you are done.
- **Structured Logging**: use the project's log helpers (module-prefixed lines; the watchdog adds timestamps). No stray `fmt.Println` in services. `logx` is not `fmt`: it substitutes `%s`, `%d` and `%v` alike, in order, on already rendered values, and any other verb is printed as is.
- **Configuration**: no hardcoded paths, environment-specific directories or secrets. Values come from environment variables or the config store (`internal/config`); infer a default where possible (e.g. the port from the Docker image) before asking the user for one.
- **Shared fixes**: logging, auth and validation are fixed in their shared `internal/` package, not at one call site. A helper needed in two places moves there too (e.g. `internal/netutil`).
- **Imports**: grouped stdlib / external / `odac/...` (goimports order).

### C. Security
- **Shell commands**: never build one from unvalidated input. Log sanitation is in `.agent/rules/memory.md`.

## 4. Before You Start
Read the scoped rules of every area you touch and look for an existing helper. Write tests for the edge cases, then run the toolchain gates above.

## 5. Knowledge Management (The Memory Loop)
- **Corrections**: a correction from the user applies to the task at hand. Write a rule only when the same correction comes a second time or the user says it is permanent, and include the reason. It goes into the scoped `AGENTS.md` of its area, or into `.agent/rules/memory.md` if it has none.
- **Consistency**: `CLAUDE.md` imports this file and `.agent/rules/memory.md` so they load automatically; keep it a thin import shim and never duplicate their content into it. Keep this file short: it is loaded in every session.
- **Architectural corrections**: when a correction reveals a structural fact you had wrong (process boundaries, wire contracts, failure domains, lifecycle ordering), record it in the scoped `AGENTS.md` of that area (section 1 here only if it spans the system), not only in `memory.md`. A fact that misled you once will mislead the next agent.

## 6. Documentation & Releases
- **Language**: All documentation and code comments must be in **English**.
- **Comments**: Every exported identifier gets a Go doc comment explaining *why* it exists. Inside a function body, comment only what the code cannot say.
- **Docs Index**: New documentation files must be registered in `docs/index.json`.
- **Conventional Commits**: required. The release pipeline (semantic-release) derives versions from commit messages and bumps `sysinfo.Version` (`internal/sysinfo/sysinfo.go`), the single source of truth for the release version.
