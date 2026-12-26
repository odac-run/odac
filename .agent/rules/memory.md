---
trigger: always_on
---

# Project Rules

## Communication
- **Proactive Warning:** If the user requests a change that could compromise system stability, security, or critical recovery mechanisms (like watchdogs), EXPLICITLY warn them about the potential side effects before proceeding or alongside the implementation.

## Code
- **No Em Dashes:** Never use the em dash character in anything you write: documentation, code comments, user-facing strings, commit messages, or chat replies. Use a comma, colon, parentheses, or a second sentence instead.
- **Lifecycle Naming:** Services start and stop with `Start()` and `Stop()`, not `Open/Close` or `Destroy`. `Init()` is for preparation that must happen before the start.
- **Non-Blocking Hot Paths:** Never block the server's periodic check ticks or request-serving paths with slow I/O; dispatch long-running work (builds, pulls, probes) onto tracked goroutines with cancellation, keeping shared state mutex-guarded and `-race` clean.
- **Hierarchical Logging:** Sub-modules must log with their module prefix (`[Parent] ...` / `[Parent Child] ...`) via the project's log helpers, to ensure clear log tracing.
- **Deliberate Ordering:** Keep member ordering tidy, but NEVER re-sort wire/protocol-relevant tables: the hub command table preserves its original insertion order (protocol parity), and several payloads pin exact key order.

## Environment
- **Containers:** ODAC runs in a container: handle PID 1 signals, respect read-only filesystems.
- **Storage Architecture:** ODAC relies on **Host Bind Mounts** (not Named Volumes) for application data. This is mandatory for the Native Builder to function, as it needs to resolve and mount the exact Host Path of the source code.
    - **Production Standard:** Data must be stored in `/var/lib/odac` (compose default, override via `ODAC_DATA_DIR`).
    - **Development:** Can use local directory (`.`), but must be aware of Host Path resolution (`ODAC_HOST_ROOT`).

## Security
- **Log Sanitation:** Never log raw configuration objects or environment variables. Always sanitize sensitive fields (password, token, key, secret, auth, env) before logging.
