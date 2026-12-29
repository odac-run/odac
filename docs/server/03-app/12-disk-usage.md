## 💽 Disk Usage

ODAC keeps what an app writes through Docker within limits, so a host does not fill up just from running and redeploying its apps. Two Docker defaults would otherwise grow forever.

### Container Logs

Docker's default `json-file` log driver keeps everything a container prints, with no size limit. ODAC already stores each app's output in its own runtime log, which rotates daily and is capped at 100 MB a day. The copy Docker keeps only has to cover the time ODAC is not reading it, for example during a restart.

Each app container therefore gets a capped `json-file` log: **20 MiB**, in **2** files. The cap applies when the container is created, so an existing app picks it up on its next deploy or restart.

- Set `ODAC_APP_LOG_MAX_SIZE` in the ODAC server's environment to change the size (`"50m"`, or a byte count). `off` gives containers Docker's default again.
- A host whose Docker daemon uses another log driver (`local`, `journald` and so on) is left as configured.
- If ODAC is down while an app prints more than the cap, the lines Docker rotated away never reach ODAC's runtime log.

### Build Cache

Every build of a git or uploaded app runs on Docker's BuildKit, which caches build layers and never removes them by itself. After each build attempt (successful or not), ODAC trims that cache in the background down to **2 GiB**, which is enough for the next build to reuse its dependency layers. When less than 10% of Docker's disk is free, the trim empties the cache.

- Set `ODAC_BUILD_CACHE_MAX` to change the size that is kept (`"5g"`, `0` to keep nothing). `off` turns the trim off.
- Layers that a running build is using are never removed.

A built app's last three builds are kept as images separately from this cache, because a rollback returns to them; only the running one is kept when Docker's disk is low. Untagged images that a redeploy leaves behind are removed after every deploy.
