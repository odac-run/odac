### ⚡️ Performance Upgrades

- **proxy:** parse error page templates in linear time

### ✨ What's New

- **app:** deploy apps from archives uploaded through the edge
- **app:** install an app from a public Docker image
- **app:** keep the live build when an uploaded version fails
- **cli:** create an app from a Docker image
- **dns:** check zone delegation against parent nameservers
- **dns:** let each zone name its nameservers and choose their addresses
- **domain:** let a domain use its own error page
- **hub:** report the SMART health of physical disks
- **proxy:** answer ODAC's own errors with a page and the right status
- **proxy:** give the default error pages the ODAC design
- **proxy:** recognize the domain of a stopped app
- **report:** capture crashes of ODAC's own processes without user data
- **report:** report failed app installs and ODAC updates by a closed reason
- **report:** send error reports to ODAC Cloud once the owner agrees
- **ssl:** add a reachability probe for ACME challenges
- **ssl:** issue without www or mail when only they cannot be validated
- **ssl:** keep failing orders under Let's Encrypt's rate limits
- **ssl:** skip Let's Encrypt when a domain cannot be validated

### 📚 Documentation

- explain what hardware health reads and when it reports nothing
- **proxy:** document error pages and the error-page commands
- **readme:** describe the deployment flow in the dashboard demo
- **readme:** describe the new dashboard demo in its alt text
- **readme:** show the install and a deployment in short recordings
- **report:** describe the installer's question, the dashboard setting and how long reports are kept
- **ssl:** explain when certificates are requested and why they wait
- **ssl:** name the case where required client certificates block HTTP-01
- update the README for the open ODAC Cloud and supported platforms

### 🛠️ Fixes & Improvements

- **app:** bound the image inspect of port discovery and read the network mode once
- **app:** find the port of images without a shell
- **app:** log the low disk warning without a doubled percent sign
- **appmgr:** back off when an installed app's image cannot be pulled
- **appmgr:** clean up after a deploy whose app was deleted meanwhile
- **appmgr:** close gaps in how failed deploys keep and drop their files
- **appmgr:** close the state push under the StateWatch lock in Stop
- **appmgr:** hold a new git app's processing lock inside the config write
- **appmgr:** keep stored archives safe from the app's own container
- **appmgr:** share the free disk space between uploads that run at once
- **appmgr:** tell the proxy when a refused image stops an app
- **backup:** copy mounted files without following links or waiting on a FIFO
- **backup:** diagnose an empty ClickHouse freeze counter
- **backup:** never remove an app's directory for a file job without names
- **backup:** only restore a mounted file this server and the engine share
- **backup:** reopen the directory after each batch in RemoveAllBelow
- **backup:** show per-app outcomes in backup history
- **backup:** start a new settle wait per deploy and bound smartctl's output
- **backup:** store a mounted file whose volume only a dump covers
- **backup:** store mounted files and wait for started apps to settle
- **diskspace:** count in fragment-size blocks and refuse impossible sizes
- **dns:** ask only public addresses of a parent zone's nameservers
- **dns:** compare canonical addresses and bound the delegation check's lookups
- **dns:** discard a delegation check that was overtaken or never ran
- **dns:** do not judge a delegation by an address family the server cannot see
- **dns:** do not report a zone's former nameserver names as foreign
- **dns:** expect the server's address for dynamic nameserver records
- **dns:** reach a parent zone over IPv6 on a server without IPv4
- **docker:** end the container event stream when its message channel closes
- **docker:** remove the anonymous volumes of backup containers
- **docker:** report an app's current CPU load instead of its average since boot
- **hub:** do not report a hot SAS disk as failing
- **imageref:** refuse a doubled library/ prefix that named local images
- **imageref:** refuse Quay links that name no image and an empty image prompt
- **netutil:** refuse the remaining reserved and IPv4 embedding ranges
- **proxy:** answer 403 when a client certificate ends before the app replies
- **proxy:** answer ACME challenge tokens over HTTPS too
- **proxy:** never read a stored error page through a symlink
- **source:** bound the memory archive names may take while unpacking
- **source:** refuse links that climb out past a missing directory
- **ssl:** count cancelled orders toward the hourly order limit
- **ssl:** refuse an early renew without probing or losing state
- **ssl:** renew by the certificate's real lifetime
- **ssl:** stop needless probes and name the address that failed
- **watchdog:** keep child shutdown and reaping off slow config fsyncs



---

Powered by [⚡ ODAC](https://odac.run)

### ✨ What's New

- add disk I/O and app health metrics

### 🛠️ Fixes & Improvements

- **appmgr:** hold a new git app before announcing it
- **backup:** refuse the root itself and bound the descent in RemoveAllBelow
- **deps:** build with Go 1.26.12 and golang.org/x/net v0.64.0
- **docker:** bound the build cache and app container logs
- **docker:** keep a low-disk build cache prune asked for during a trim
- **proxy:** measure analytics health TTFB



---

Powered by [⚡ ODAC](https://odac.run)

### ✨ What's New

- **sysinfo:** report host temperatures and whether the host is a VM

### 📚 Documentation

- update README to include new cookieless HTTP analytics feature

### 🛠️ Fixes & Improvements

- **analytics:** fetch no GeoIP with analytics off and count failed spool writes
- **analytics:** hash the GeoIP download as served
- **appmgr:** recheck an app name under its create lock and start git apps locked
- **appmgr:** scope template rollback and app-created links to the caller
- **backup:** do not wait for a deleted app during restore recovery
- **backup:** keep restores isolated and the live server state safe
- **backup:** pin ClickHouse restore paths and keep in_use from init
- **docker:** feed long dump stdin beside the reader
- **docker:** keep a dump's first stderr lines and the error a tail cuts into
- **hub:** forget an unsigned disconnect reason once another frame follows
- **server:** stop analytics on shutdown so a started drain is saved



---

Powered by [⚡ ODAC](https://odac.run)

---

Powered by [⚡ ODAC](https://odac.run)

### ✨ What's New

- **analytics:** add odac-server's analytics service
- **analytics:** count bots by path, status and country
- **analytics:** count soft navigations and skip fragment and prefetch requests
- **analytics:** mask secret-looking path segments before buffering
- **analytics:** sample live requests for the live map
- **dataplane:** carry analytics in the proxy payload and drain it
- **hub:** add the analytics.config, analytics.batch and analytics.ack commands
- **proxy:** add a hot-swappable GeoIP reader for analytics
- **proxy:** add analytics capture, pageview classification and sanitization
- **proxy:** add the daily salt, visitor hash and visit tracker
- **proxy:** aggregate analytics and serve /analytics/drain
- **proxy:** apply the analytics contract amendments to the collector
- **proxy:** capture public and tunnel requests for analytics
- **proxy:** carry the analytics block on tunnel entries
- **proxy:** parse user agents and detect bots for analytics

### 📚 Documentation

- **analytics:** describe counted library prefetches
- **analytics:** describe live request samples
- **analytics:** describe path secret masking
- **analytics:** describe the bot path, status and country
- **analytics:** describe what counts as a page view
- **analytics:** state the analytics invariants in the scoped rules
- **proxy:** document HTTP analytics
- **readme:** add backups and snapshots to key features

### 🛠️ Fixes & Improvements

- **analytics:** count library prefetches that a click reuses
- **analytics:** recover GeoIP reader panics and bound the spool's send times
- **appmgr:** close the remaining ways around app.create's scope
- **appmgr:** keep a user named like its app when renaming hosts
- **appmgr:** keep privilege and other apps' files out of a restored copy
- **appmgr:** keep the pulse off an app its create still owns
- **appmgr:** refuse a switch over an unrecovered marker and hold a re-pull first
- **appmgr:** remove a green container that never ran and end its log stream
- **appmgr:** reset a fetch to FETCH_HEAD and keep remotes out of git's options
- **backup:** bound and pin the reads of another server's files
- **backup:** bound the path lists a backup result carries
- **backup:** claim each restored path once and keep root errors
- **backup:** claim the backup slot before writing the run's state
- **backup:** end a hanging probe at its time limit
- **backup:** fix a restored config before it is swapped in, never through a symlink
- **backup:** give up the holds of a failed rollback and compare the image once held
- **backup:** judge a Postgres load on every error it printed, in English
- **backup:** keep an app's database name out of mysqldump's options
- **backup:** keep ClickHouse queries within one argument and warn about other disks
- **backup:** keep repository source names out of restore paths
- **backup:** keep squeezed snapshots out of the index and read the interval as milliseconds
- **backup:** keep target init out of a run that holds the target
- **backup:** mask secrets in every error a helper run returns
- **backup:** mount the target read-only for a run that writes nothing there
- **backup:** move ClickHouse parts through pinned directories
- **backup:** never copy a SQLite database through a symlink or FIFO
- **backup:** postpone a deploy follow-up within the same limit as a run
- **backup:** read ClickHouse subdirectories through their volume
- **backup:** record each phase a restore rollback leaves
- **backup:** refuse a disk target that contains ODAC's own data
- **backup:** report a load's own failure and close dump and follow streams cleanly
- **backup:** resolve only the apps directory when planning a restore
- **hub:** honor plan_suspended and token_invalid disconnects
- **imap:** correct spacing in FETCH response and update tests
- **proxy:** ensure early hints are only sent to HTTP/2 and HTTP/3 clients
- **proxy:** resolve request hosts in linear time
- **proxy:** strip Unicode format characters from analytics text
- **ssl:** switch self-signed certificate generation to ECDSA and update tests



---

Powered by [⚡ ODAC](https://odac.run)

---

Powered by [⚡ ODAC](https://odac.run)

---

Powered by [⚡ ODAC](https://odac.run)

### ⚙️ Engine Tuning

- **appmgr:** detect runtime backfill conflicts through opSeq
- **backup:** let an operation name its snapshot's event and learn its run

### ✨ What's New

- **appmgr:** take a snapshot before a version switch
- **apps:** backfill the runtime of git apps built before it was recorded
- **apps:** keep the last git builds and roll back to one without a rebuild
- **apps:** pin a git app's runtime version and report what decided it
- **apps:** report what an image declares about its version
- **apps:** report what each app actually runs
- **apps:** switch a catalog app to another image tag with rollback
- **backup:** add a permanent server id and the odac-backup binary
- **backup:** add backup API actions, CLI commands and Hub commands
- **backup:** add calendar-anchored thinning
- **backup:** add fair share on shared targets and periodic verification
- **backup:** add system-managed snapshots
- **backup:** add targets, keys and jobs as backup settings
- **backup:** add the odac-backup protocol
- **backup:** add the server-side backup manager
- **backup:** choose a consistent method per piece of an app's data
- **backup:** enhance job usage tracking and status reporting
- **backup:** refuse an in-place restore across an image major
- **backup:** restore apps in place, as new apps and from other servers
- **backup:** run odac-backup in contained helper containers
- **backup:** wrap Kopia in a narrow backup engine
- **mail:** add a TNEF decoder for winmail.dat
- **mail:** expand winmail.dat into MIME attachments on delivery
- **mail:** screen inbound mail with SPF, DKIM and DMARC

### 📚 Documentation

- **backup:** document backups, snapshots, restores and their limits
- note HoldApp busy precedence and Phase G Docker tests in AGENTS.md
- say why kept builds stay out of the disk budget

### 🛠️ Fixes & Improvements

- **appmgr:** keep image change markers out of definitions and holds
- **appmgr:** refuse an app's create over a directory an earlier app left
- **appmgr:** return busy instead of invalid while HoldApp holds an app
- **appmgr:** stop the check pulse recreating new apps and discovery rewriting held ones
- **appmgr:** use %v instead of %t in SetImage logx call
- **backup:** drop the old server's image state from a server restore
- **backup:** end crash-looping loads early and tidy restore and coverage output
- **backup:** fix ClickHouse parts, in-place database restores and dump reuse
- **backup:** prevent operations when manager is released
- **dns:** answer for the zone's own delegation
- **docker:** make StreamLogs' stop wait for its copy to end
- **docker:** normalize registry host case in image reference parsing
- **docker:** run the checkout HEAD probe with the git hardening
- **git:** rebuild the clone's config and turn hooks off before a fetch
- **logs:** resume app logs on start and format %d and %v markers
- **mail:** check every From address and keep empty winmail removal valid
- **mail:** end a delivery attempt inside its queue lease
- **mail:** hold mail.send's author headers and signing key to the caller
- **proxy:** count new clients by their block when the firewall table is full



---

Powered by [⚡ ODAC](https://odac.run)

### ✨ What's New

- **appmgr:** give bridge app containers a backend socket directory
- **proxy:** dial app backends over a pinned unix socket with TCP fallback
- **proxy:** sign connection headers and document app integration

### 📚 Documentation

- **api:** warn that an API grant is trust in the app's code

### 🛠️ Fixes & Improvements

- **builder:** refresh floating base images and run interpreters on their build version
- **dataplane:** respawn odac-dns on the check tick
- **security:** keep apps from dropping a client certificate policy through domain and app deletes
- **security:** move control sockets out of the app-mounted run dir
- **tunnel:** send token in Authorization header and back off on reconnect



---

Powered by [⚡ ODAC](https://odac.run)

### ✨ What's New

- **app:** persist app networks, and share none when the list is empty
- **cli:** odac domain mtls set --issuer, and the whole chain in a p12
- **domains:** client certificate management for apps and edge nodes
- **domains:** per-host issuer setting for client certificate records
- **domains:** protect domains with client certificates (mTLS)
- **domains:** remove client CAs nothing trusts, with their keys
- **proxy:** per-host client certificate issuers and silent hosts

### 📚 Documentation

- **agents:** record the proxy's Rewrite hook and certificate cache key
- **api:** show the address shape mail.send actually accepts
- drop stale migration references from comments
- **mtls:** per-host issuers and hosts that only ask when they can

### 🛠️ Fixes & Improvements

- **api:** bound what a connection costs before its handler runs
- **api:** close the app grants that reach host root
- **api:** keep the request_too_large reply from being lost to a reset
- **api:** remove domain tokens
- **app:** keep a network list saved while a restart holds the app
- **builder:** chown Python apps to nogroup
- **builder:** never write or read build files through symlinks
- **builder:** run build steps in a sandbox off the host network
- **config:** keep secrets private to the server and make saves durable
- **dataplane:** skip a container app's domain when its address is unknown
- **dataplane:** stop leaking a connection on every control-socket call
- **dns:** refuse foreign zones and size answers for their transport
- **domains:** name the certificates a CA removal destroys
- **domains:** validate domains as hostnames and register each name once
- **git:** keep the repository token out of .git/config
- **hub:** refuse empty-key signatures and deep nesting before dispatch
- **log:** keep create payloads and URL credentials out of the logs
- **mail:** answer 451 when an inbound transaction cannot be stored
- **mail:** bound IMAP protocol lines before reading them
- **mail:** deliver outbound mail through a durable queue
- **mail:** limit mail.send to the caller's own domains
- **mail:** refuse header injection in mail.send
- **mtls:** enforce the CA's path length on per-host chains
- **proxy:** close a tunnel removed while it was dialing
- **proxy:** detect WebSocket upgrades from the Connection token list
- **proxy:** forward through Rewrite so a client cannot strip forwarding headers
- **proxy:** keep asset cache accounting exact and eviction cheap
- **proxy:** keep private Link headers out of early hints
- **proxy:** key the TLS certificate cache by key pair, load it off the lock
- **proxy:** refuse cookied responses and mismatched types in the asset cache
- **proxy:** stop the firewall table reset and count IPv6 clients per /64
- **server:** keep Docker off the config lock and the tick's per-app path
- **watchdog:** stop the server with SIGTERM so the Hub closes cleanly



---

Powered by [⚡ ODAC](https://odac.run)

### 🛠️ Fixes & Improvements

- **app:** enhance Blue-Green deployment logic for published host ports
- **proxy:** advertise HTTP/3 only while it accepts connections
- **proxy:** keep fetches from before a purge out of the cache
- **proxy:** keep HSTS and Alt-Svc after a backend 1xx
- **proxy:** make the page cache work on real traffic
- **proxy:** purge subdomains along with their parent domain
- **proxy:** recover HTTP/3 clients quickly after a proxy restart
- **proxy:** serve complete and correctly labeled responses from cache
- **proxy:** stop caching truncated responses served over HTTP/3
- **proxy:** stop sharing the HTTP/3 port during updates



---

Powered by [⚡ ODAC](https://odac.run)

### 🛠️ Fixes & Improvements

- **deps:** build with Go 1.26 to pick up standard library security fixes
- **imap:** stream large literals so big attachments finish downloading
- **system:** wait for an in-flight tick before stopping services
- **updater:** check the cloned source for a Dockerfile, not package.json



---

Powered by [⚡ ODAC](https://odac.run)

### ✨ What's New

- **app:** add kernel capabilities, sysctls and UDP port support
- **app:** let an app size its own /dev/shm
- **gpu:** add GPU reservation functionality and CLI commands
- **gpu:** make a GPU reservation optional and report what a container holds
- **mail:** implement RFC 5321 address handling and validation functions



---

Powered by [⚡ ODAC](https://odac.run)

### 🛠️ Fixes & Improvements

- **mail:** drop the dead body split from the message parser
- **mail:** keep the raw message in a content-addressed blob store
- **mail:** parse MIME into a tree with byte-offset sections
- **mail:** serve attachments from the raw message instead of dropping them
- **mail:** stop APPEND from writing malformed JSON into the flags column
- **mail:** store appended messages raw instead of dumping them into html



---

Powered by [⚡ ODAC](https://odac.run)

### 🛠️ Fixes & Improvements

- **app:** make recipe config files produce a valid mount



---

Powered by [⚡ ODAC](https://odac.run)

### ✨ What's New

- **api:** add app api command to grant apps API access
- **app:** add egress isolation for apps
- **app:** add host network mode for apps
- **app:** add start and stop commands for managing applications
- **gpu:** AI/GPU application support end to end
- **gpu:** enhance GPU capability diagnostics and preserve runtime settings across updates

### 🛠️ Fixes & Improvements

- **app:** enhance discovery for host-networked and isolated apps
- **app:** improve mountIsFile logic for dotted basenames and extensions
- **app:** keep apps visible while images pull
- **appmgr:** sweep dangling env links on app delete
- **gpu:** add GPU change hook to notify on state changes and improve responsiveness
- **gpu:** run nvidia-smi from the host root so VRAM/usage populate
- **logx:** apply %s substitution to Warn and Error, not just Log
- **mail:** batch MessageStoreFlags UIDs and honour STORE FLAGS ()
- **security:** escape IMAP mailbox names and stop re-parsing credentials



---

Powered by [⚡ ODAC](https://odac.run)

### doc

- update security policy for clarity and consistency

### ⚙️ Engine Tuning

- remove outdated steering documents and enhance AGENTS.md with failure domain details

### ✨ What's New

- add elastic host-swap manager (internal/system/swap)
- add image override support in fromRecipe method
- add StatPathIsDir method to Docker interface and implement volume permission handling
- add system stats functionality to report CPU, memory, disk, and network usage
- enhance network usage metrics to include rx/tx counters
- **mail:** expose account CRUD to the Hub and push list changes to cloud
- Merge pull request #249 from odac-run/dev
- migrate ODAC server and CLI from Node.js to Go

### 🛠️ Fixes & Improvements

- enhance argument parsing and unquoting to handle escaped characters correctly
- remove app images on delete and prune dangling layers after redeploy
- report memory used from MemAvailable instead of MemFree
- **security:** reject malformed IMAP partial ranges and sanitize debug logs
- **swap:** adopt swapfiles left on disk instead of orphaning them
- **swap:** combined-pool grow metric + container /proc/swaps recognition
- update flag parsing to use locale-independent casing for JSON flags


### 💥 BREAKING CHANGES

- Merge pull request #249 from odac-run/dev


---

Powered by [⚡ ODAC](https://odac.run)

### ⚙️ Engine Tuning

- improve app deletion handling during container lifecycle and deployment phases

### 🛠️ Fixes & Improvements

- enable dynamic container identification and tracking to support non-static container names during updates
- ensure updater latch is released on failed update checks and adjust service startup timing in update mode
- prevent app operations and container creation if the app is marked as deleted



---

Powered by [⚡ ODAC](https://odac.run)

### ⚙️ Engine Tuning

- enhance port management and public flag handling

### ✨ What's New

- enhance port management with explicit proxy handling and validation
- Implement terminal management in Hub

### 🛠️ Fixes & Improvements

- gate port auto-discovery on an HTTP probe, not a guess
- update sensitive key masking in App and tests
- **updater:** keep the odac container recoverable across updates and crashes



---

Powered by [⚡ ODAC](https://odac.run)

### 🛠️ Fixes & Improvements

- improve log rotation handling to prevent stream write errors during rotation
- resolve unresolved env directives on user overrides in app create



---

Powered by [⚡ ODAC](https://odac.run)

### doc

- add proxy caching documentation for page and asset caches

### ✨ What's New

- add CLI-only privileged access for apps

### 🛠️ Fixes & Improvements

- allow QUERY method in 0-RTT for improved safety and idempotency
- enhance TLS verification in SMTP client to handle empty server certificates
- implement opportunistic TLS with verification for SMTP client



---

Powered by [⚡ ODAC](https://odac.run)

### 🛠️ Fixes & Improvements

- enhance log saving mechanism in Watchdog for better reliability and error handling
- refactor log handling in Watchdog for improved performance and clarity



---

Powered by [⚡ ODAC](https://odac.run)

### ⚙️ Engine Tuning

- Add Create and Deploy modules for application management

### 🛠️ Fixes & Improvements

- enhance app deletion process with force cleanup and green container management
- enhance security by using real TCP peer address for access-control decisions
- improve HTTP/3 server startup by binding UDP socket with SO_REUSEPORT
- validate branch name format and tighten path sandbox boundary checks



---

Powered by [⚡ ODAC](https://odac.run)

### ✨ What's New

- enhance app deletion with optional purge and add logger cleanup
- implement size-based log rotation in Go modules and Node.js runtime logger
- improve OS detection in containers by prioritizing host-visible paths

### 🛠️ Fixes & Improvements

- enhance IMAP command handling with UID support and refactor seqSetToUIDs
- resolve imap sequence parsing, database N+1 queries, and event-loop blocking I/O



---

Powered by [⚡ ODAC](https://odac.run)

### ✨ What's New

- add support for managing hardware device mappings in app containers via CLI
- **limits:** implement hierarchical connection limiting for IMAP/SMTP
- **proxy:** add adaptive cache engine with memory-aware purge and stats APIs
- **proxy:** add page cache with app-controlled TTL and vary support
- **proxy:** add smart early hints cache for proxy

### 📚 Documentation

- add instructions for beta channel installation to quick-install guide

### 🛠️ Fixes & Improvements

- add /ready endpoint to DNS and Proxy servers to ensure authoritative listener readiness during zero-downtime handovers
- add connection reuse state to SMTP client and enforce TLS handshake success
- **docker:** update Go version to 1.25-alpine for building
- enhance BODY[section] handling for multipart messages per RFC 3501 §6.4.5
- **imap:** add multipart/alternative support for TEXT body sections
- **imap:** enforce TLS before plaintext auth on port 143
- **imap:** support for NAMESPACE, ID, and ENABLE commands
- implement multi-section body parsing and fix spacing in IMAP body responses
- implement real-time mailbox delta updates via NOOP/IDLE and correct BODYSTRUCTURE line counts
- **proxy:** add compression support for cached responses
- **proxy:** add HTTP port fallback with internal routing
- **smtp:** dot-stuff outbound DATA per RFC 5321 §4.5.2
- **smtp:** enforce authenticated user matches MAIL FROM sender
- **smtp:** enhance logging for connection, authentication, and message handling
- **test:** remove unused path imports in device test files
- **updater:** add readiness checks for zero-downtime service handshake
- **workflows:** update actions versions and enhance environment variables



---

Powered by [⚡ ODAC](https://odac.run)

### ✨ What's New

- migrate mail server to Go (SMTP/IMAP/DKIM)

### 📚 Documentation

- add private cloud tunnels feature to README

### 🛠️ Fixes & Improvements

- **mail:** add Content-Transfer-Encoding support for SMTP message bodies
- **mail:** add recursion depth limit to MIME parser to prevent stack overflow
- **mail:** improve SMTP TLS validation and RFC 2822 MIME compliance
- resolve incorrect package.json path resolution in system info module
- update DNS record uniqueness logic to support multi-value types by default



---

Powered by [⚡ ODAC](https://odac.run)

### ⚙️ Engine Tuning

- implement asynchronous ACME key management and optimize DNS resolution with O(1) name and wildcard indexing
- **server:** restructure Server into System module with Updater sub-module
- **system:** move system info utilities from Hub to System module

### ✨ What's New

- **app:** add command normalization and config file support
- **app:** add HTTP status scanning for containers and handle errors
- **builder:** add dynamic version resolution for container images
- **dns:** implement wildcard domain handling and improve DNS record creation
- **proxy:** add tunnel support for remote domain proxying
- **tunnel:** restructure tunnel config and optimize stream handling

### 🛠️ Fixes & Improvements

- **app:** add concurrency guard and error handling to restart operation
- **app:** increase port detection timeouts and add HOST environment variable
- **build:** enhance build commands for Go, Python, and Rust strategies
- **build:** update Go image tag to use latest alpine version
- **dns:** resolve dynamic IPs in delete operation to match list behavior
- **domain:** preserve www subdomain in validation and add explicit stripping in add operation
- **proxy:** add X-Forwarded-For and X-Forwarded-Host headers
- Refetch listening ports during HTTP probe
- **ssl:** skip single-level subdomains when wildcard present
- **tunnel:** close yamux session and websocket on config removal to prevent goroutine leaks



---

Powered by [⚡ ODAC](https://odac.run)

### ⚙️ Engine Tuning

- implement native ACME client with ECDSA-P256 support to replace acme-client dependency
- replace bcrypt dependency with native crypto scrypt implementation
- replace website and service terminology with applications throughout documentation and CLI references

### ✨ What's New

- add 'Cargo.lock' trigger for Rust build strategy
- **container:** add support for Bun, pnpm, yarn, and Rust build strategies
- **dns:** dns.list endpoints with dynamic IP resolution and CLI support
- **hub:** allow managing DNS records from cloud
- replace axios with a custom zero-dependency Http core module

### 📚 Documentation

- update installation script URL and replace npm manual install guide with comprehensive manual setup documentation

### 🛠️ Fixes & Improvements

- **config:** increase rate limit threshold for production environments
- Implement host-to-container path normalization for Docker-out-of-Docker volume mounts.
- Initialize app volumes and normalize host paths to container paths when fixing volume permissions before app startup.
- **security:** timing-safe auth, ACME badNonce retry, IPv6 passthrough



---

Powered by [⚡ ODAC](https://odac.run)

### ⚙️ Engine Tuning

- Improve test cleanup and robustness, enhance proxy timer management, and add error handling for system network statistics.

### ⚡️ Performance Upgrades

- **dns:** migrate dns server to high-performance go binary with zero-downtime update

### 🛠️ Fixes & Improvements

- **api:** remove token expiration validation from app authentication
- **app:** expose real host paths in app.list payload instead of internal container paths
- **dns:** chase CNAME targets to include A/AAAA records in response
- **dns:** prevent file descriptor leak by closing log file copy in parent process
- **dns:** prevent unmarshal panic by normalizing null ptr strings for Go config
- **dns:** probe both TCP and UDP bindings for port availability to prevent startup crashes
- **domain:** enhance domain validation to handle localhost and IP addresses



---

Powered by [⚡ ODAC](https://odac.run)

### ⚙️ Engine Tuning

- **container:** remove dead runInit method superseded by host driven by host permissions
- **smtp:** enhance local IP resolution and EHLO hostname handling

### ✨ What's New

- **acme:** implement HTTP-01 challenge management in proxy and SSL modules
- **app:** add cloud-driven template stack deployment with env linking and rollback
- **app:** add commands for setting ports and volumes with validation
- **app:** add setNetworks method for updating Docker networks of running app containers
- **app:** enhance environment variable resolution with container directives support
- **mail:** upgrade DKIM to 2048-bit RSA and automate DNS provisioning
- **proxy:** enhance logging for domain routing with detailed target information
- **ssl:** implement HTTP-01 challenge with fallback to DNS-01 for certificate generation

### 🛠️ Fixes & Improvements

- **api:** remove unused import of strings package
- **app:** correct command names for setting ports in Hub tests
- **app:** enhance volume permission handling to ensure security by restricting chmod operations to app directory
- **app:** improve app check logic and container handling for better stability
- **app:** prevent basename overwrite on templates deployed with cloud containers
- **domain:** read dkim selector dynamically from config instead of hardcoding default
- **mail:** restore PTR match for sender subdomains in smtp domains nested under root PTR
- **proxy/security:** enforce strict base64url validation for acme tokens with precompiled regex token



---

Powered by [⚡ ODAC](https://odac.run)

### 🛠️ Fixes & Improvements

- add warn method to Log class and update Api to use it
- API token authorization issue after Blue-Green deploy



---

Powered by [⚡ ODAC](https://odac.run)

### 🛠️ Fixes & Improvements

- **updater:** resolve update timeout by making storage paths dynamic



---

Powered by [⚡ ODAC](https://odac.run)

### ⚙️ Engine Tuning

- **app:** remove redundant comment for runtime logging attachment
- **app:** remove redundant readiness guard in restart loops
- **app:** streamline blue-green deployment logic and extract common functionality

### ✨ What's New

- enterprise-grade zero downtime deployment for domain-bound apps
- implement zero-downtime deployment with HTTP health checks for app restarts

### 🛠️ Fixes & Improvements

- adjust loop condition in port readiness check
- enhance error handling during container readiness checks
- enhance logging during app creation and image pulling in Container
- ensure green IP is retrieved correctly during port readiness checks
- ensure proper formatting in Zero Downtime Deployments guideline
- remove redundant http import and streamline port readiness check
- replace timestamp with runtime ID generation for build and container names



---

Powered by [⚡ ODAC](https://odac.run)

### ⚙️ Engine Tuning

- **logger:** simplify buffer size lookup and remove redundant type check

### 🛠️ Fixes & Improvements

- **builder:** resolve docker build 127 errors and standardize paas build strategies
- prevent memory exhaustion via max line length limit
- resolve build log streaming issues, implement real-time git logs, and noise filtering



---

Powered by [⚡ ODAC](https://odac.run)

### agent

- Add code style rule for `require` statement placement.

### doc

- add header image to README
- Update README with refined project features and architecture details.

### security

- augment shell metacharacter blacklist with newline chars in App.js
- **core:** implement scoped container identity & RBAC to prevent key leakage
- harden app token validation with expiration and existence checks in Api.js
- harden git provider detection in App.js
- hide git credentials from process list during clone in Container.js
- supplement branch and URL shell metacharacter guards with newline blocking in App.js

### ⚙️ Engine Tuning

- Centralize Hub command handling with a declarative map and expand CLI payload content detection to include data.
- centralize Node.js Docker image name using `NODE_IMAGE` constant
- Consolidate task definitions into the Hub's command object for simplified management and execution.
- Remove dedicated Subdomain module and integrate its functionality into the Domain module.
- Replace custom container initialization and direct `node` execution with `npm start` command.
- Standardize API responses in Hub.js to use `Odac.server('Api').result` for consistent formatting.

### ⚡️ Performance Upgrades

- **proxy:** implement warm-cache ip/port discovery and parallel config sync

### ✨ What's New

- Add Docker container status monitoring and display in the CLI monitor.
- Add SSL Subject Alternative Name (SAN) mismatch detection with automated renewal and implement concurrency control for certificate generation with improved error backoff.
- allow specifying a container user and default to root for dev mode to resolve volume permission issues.
- Automatically detect Git URLs for app creation, allow optional branches for Git cloning and enhance Docker build error reporting with full logs.
- enhance domain listing with robust appId sanitization, improved table output including subdomains, and refined "no domains found" messages.
- Harden proxy security by implementing max header size limits, TLS cipher suite preference, and comprehensive response header management including HSTS.
- Implement app-specific API token generation, verification, and permission-based access control for containerized applications.
- implement app.redeploy with incremental git fetch and builder optimization
- Implement application restart functionality via CLI and Cloud, including a new `App.restart` method and updated CLI communication.
- Implement beta channel support for building updates directly from source and add real-time log streaming for new update containers.
- Implement cached logger instances and dedicated helper methods for enhanced log stream lifecycle management and resource cleanup.
- Implement cascading domain deletion upon app removal, optimizing proxy configuration synchronization for batch operations.
- Implement domain management service and CLI command for adding domains to applications.
- Implement Full Lifecycle Environment Management with Secure Masking & Dynamic Linking
- Implement Git-based application creation with developer mode and enhanced lifecycle management for containerized apps.
- Implement log sanitation in `Log.js` to redact sensitive information and update `memory.md` with new architectural and security logging principles.
- implement non-privileged multi-language native builder with non-blocking I/O
- Implement RFC 2308 compliant NXDOMAIN responses with SOA records and prioritize CNAME resolution as per RFC 1034.
- implement smart dns resolution, ptr-based smtp binding & ipv6 dual-stack support
- Implement SSL renewal cancellation for concurrent domain requests and enhance certificate validation tests with robust SAN checks.
- Intelligent App Orchestration with Auto-Port Detection & Internal Proxy Routing
- Introduce mail subdomain support and enhance WebSocket message signing with request IDs for command processing.
- Introduce structured git metadata object for applications, including provider, repo, and branch parsing during creation and redeployment.
- **logger:** Implement high-performance buffered realtime logging & live build streams for Cloud
- **proxy:** Enable HTTP/3 (QUIC) Support with Secure 0-RTT & Kernel Auto-Tuning
- **proxy:** Post-quantum TLS, OCSP stapling, BBR congestion control & zero-allocation buffers
- standardize API result structure, refactor Hub task management, and return raw data from list commands for external formatting

### 🛠️ Fixes & Improvements

- Add concurrency control to prevent simultaneous app creation and runtime operations.
- **cli:** ensure continuous log rendering in monitor app view
- Delay server port configuration update to prevent premature assignment of ephemeral ports.
- Enhance domain validation to prevent path traversal vulnerabilities.
- Enhance Git URL validation to prevent command injection and enforce supported protocols.
- Enhance Updater with Zero-Downtime
- **hub:** add defensive check for apps iteration and update tests
- Implement a log filter to suppress noisy TLS handshake errors from HTTP server logs, enhancing operational observability.
- Prevent redundant SSL certificate checks by adding `processing` and `queued` state checks to the re-entry guard.
- Proxy now defaults to loopback IP on container IP resolution failure to ensure proper SSL negotiation and 502 responses.
- Revert Docker-in-Docker setup from rootless to privileged `docker:26-dind` to resolve compatibility issues with 'pack'.
- Synchronize proxy configuration after app start/restart to prevent 502 errors caused by stale container IPs.
- Transition to rootless Docker-in-Docker for improved security by disabling privileged mode.



---

Powered by [⚡ ODAC](https://odac.run)

### 🛠️ Fixes & Improvements

- **server:** implement zero downtime handover for TCP server and config sync retry logic



---

Powered by [⚡ ODAC](https://odac.run)

### 🛠️ Fixes & Improvements

- Update GitHub Actions to their latest versions and add QEMU for multi-platform Docker image builds.



---

Powered by [⚡ ODAC](https://odac.run)

### 🛠️ Fixes & Improvements

- Updater fix



---

Powered by [⚡ ODAC](https://odac.run)

### 🛠️ Fixes & Improvements

- Cli Apps count



---

Powered by [⚡ ODAC](https://odac.run)

### ⚙️ Engine Tuning

- improve email validation regex to better handle domain name structures.

### 🛠️ Fixes & Improvements

- automatic restart for containers with stale API credentials.
- **mail:** improve email validation and switch IMAP encoding to Base64
- **server:** prevent startup crash by enforcing strict apps config validation



---

Powered by [⚡ ODAC](https://odac.run)

### ⚙️ Engine Tuning

- replace Service module with App module

### ✨ What's New

- add support for installing 3rd party services
- prioritize npm start script for website execution
- **proxy:** Add Zst, Brotli and Gzip compression with sync.Pool optimization
- **proxy:** enforce automatic https redirection with ip exceptions
- **proxy:** harden security headers and improve ip masking
- Remote app creation and build system overhaul
- replace Node.js proxy with high-performance Go implement…
- Robust Zero-Downtime Update System, Detached Proxy Management & Stability Improvements
- **server:** enhance Docker container integration and stability
- Transition to WebSocket architecture, Proxy optimizations, and Container stats
- **web:** add automatic build step during website startup

### 🛠️ Fixes & Improvements

- Cli Texts
- handle ECONNRESET on API sockets to prevent crash
- Prevent server crashes from uncaught network errors and optimize HTTPS connection reuse with a persistent agent.
- prevent zombie proxy processes and improve lifecycle management
- **proxy:** resolve build issues and cleanup unused imports
- **proxy:** skip compression for WebSocket and SSE streams



---

Powered by [⚡ ODAC](https://odac.run)

### 🛠️ Fixes & Improvements

- remove conditional checks for Docker build steps



---

Powered by [⚡ Odac](https://odac.run)

### ⚙️ Engine Tuning

- 'for' and 'list' directive argument handling
- Hub polling
- Proxy logic
- rebrand from CandyPack to Odac
- remove deprecated 'client' module from monitor list
- remove framework and move to separate repository
- View rendering to support async operations

### ⚡️ Performance Upgrades

- optimize Docker image with multi-stage build
- **server:** optimize TLS handshake with certificate caching and faster ciphers
- **server:** optimize TLS handshake with certificate caching and faster ciphers

### ✨ What's New

- Add <candy:form> system with automatic validation and DB insert
- Add cloud integration
- Add DDoS Protection Firewall
- add Docker Hub release automation
- add Docker support for containerized deployment
- add environment variable support for Docker volumes
- Add skeleton-aware navigation and auto-navigation support
- Add support for controller classes and update docs
- **framework:** add Early Hints (HTTP 103) support with zero-config
- **Framework:** Add middleware support
- WebSocket Support

### 📚 Documentation

- Add Candy.Var utility documentation
- clarify difference between candy get and var tags
- split template syntax into separate detailed pages

### 🛠️ Fixes & Improvements

- add GitHub Actions permissions for semantic-release
- Add input validation to Auth.check method
- Add memory-safe timers and auto-cleanup for streaming
- add missing dependencies for server components
- Add WebSocket cleanup
- Adjust route reload timing and cache invalidation
- Enable object stringification in MySQL connection
- escape backslash characters in View.js regex replacements
- Escape backticks earlier in view content processing
- Escape backticks in cached view templates
- File type check in Route controller path logic
- Handle null and undefined in Var.html()
- Improve Docker compatibility
- Preserve template literals in <script:candy> blocks
- Prevent replace error when candy get value is undefined
- Refactor route controller lookup and page handling
- Support view config object in authPage third parameter


### 💥 BREAKING CHANGES

- rebrand from CandyPack to Odac (#88)


---

Powered by [⚡ Odac](https://odac.run)

### ⚙️ Engine Tuning

- Modular Config
- New default web template

### ✨ What's New

- add <odac:login> component for zero-config registration
- add <odac:register> component for zero-config registration
- Environment variable support
- **Framework:** Support multiple validation checks per field
- HTTP2 & Server-Sent Events (SSE) Support
- Modernize view template syntax with <odac> tags
- No-Code AJAX Navigation

### 📚 Documentation

- Add examples for complex MySQL where conditions
- Expand and update view system documentation
- Revamp database docs: connection and queries

### 🛠️ Fixes & Improvements

- Added config module to odac debug
- Improve config force save and migration verification



---

Powered by [🍭 Odac](https://odac.run)

### ⚙️ Engine Tuning

- Refactor SSL certificate generation and error handling

### ✨ What's New

- Development Server Mode
- **Framework:** Custom Cron Jobs

### 📚 Documentation

- Simplify and standardize documentation titles

### 🛠️ Fixes & Improvements

- Add CAA record support and default Let's Encrypt CAA
- Enhance system DNS config to use public resolvers
- Handle systemd-resolved conflict on DNS port 53
- Improve external IP detection with multiple fallbacks
- Log stderr output to log buffer with timestamp
- Make husky prepare script non-failing
- Skip rate limiting for localhost in DNS requests



---

Powered by [🍭 Odac](https://odac.run)

### 🛠️ Fixes & Improvements

- Server Startup



---

Powered by [🍭 Odac](https://odac.run)

### Refactor

- Improve IMAP and SMTP authentication and TLS handling

### ⚙️ Engine Tuning

- Improve error handling for HTTP/HTTPS server startup
- Refactor documentation files

### ✨ What's New

- Added 'odac service delete' command.
- Added 'odac subdomain delete' command.
- Added CLI prefix arguments support
- CLI Mouse Support
- **cli:** Add Progress-Based Output

### 🛠️ Fixes & Improvements

- Fix module instantiation and nullish services handling
- Limit log and error buffer sizes in Web and Watchdog

---

Powered by [🍭 Odac](https://odac.run)

**v**

### ✨ What's New

- Added 'odac web delete' command.
- Added German, Spanish, French, Portuguese, Russian, and Chinese language support for CLI

### 🛠️ Fixes & Improvements

- DNS Server Improvements
- Fixed website creation problem
- **Framework:** Add error handling for config file parsing
- IMAP Server Improvements
- Refactor website creation and config handling
- **Server:** Logs fixed
- SMTP Server Improvements
- Web Server Improvements

---

Powered by [🍭 Odac](https://odac.run)

**v**

## [0.5.0](https://github.com/Odac/Odac/compare/v0.4.1...v0.5.0) (2025-09-02)

- add view helper to page and authPage methods [#20](https://https://github.com/Odac/Odac/pull/20) ([](https://github.com/Odac/Odac/commit/863eaf35950831dd1166b6b2d0a50f48c19af508)), closes [#20](https://github.com/Odac/Odac/issues/20)
- merge branch 'main' into dev-1 ([](https://github.com/Odac/Odac/commit/5c96b1e0e5e0a3a86172ef6ad047cdf6f0c5c029))
- merge pull request #14 from Odac/doc/update-contribution-guidelines ([](https://github.com/Odac/Odac/commit/eb92bdf66537c5a973629b99762424e31d8fa3a1)), closes [#14](https://github.com/Odac/Odac/issues/14)
- merge pull request #16 from Odac/feat/custom-semantic-release-notes ([](https://github.com/Odac/Odac/commit/3ea998e24c27e03878258ac0de8563223dced2f8)), closes [#16](https://github.com/Odac/Odac/issues/16)
- merge pull request #21 from Odac/dev-1 ([](https://github.com/Odac/Odac/commit/ae87fd8d50a226d854a8b85345558d7d5b7e81f9)), closes [#21](https://github.com/Odac/Odac/issues/21)
- merge pull request #23 from Odac/dev ([](https://github.com/Odac/Odac/commit/b28a237ea070bc66f9ea3dbc2efa967e4d73ab27)), closes [#23](https://github.com/Odac/Odac/issues/23)
- merge pull request #25 from Odac/dev ([](https://github.com/Odac/Odac/commit/b9cb9127d64c80d03c407052124b40da86b7caec)), closes [#25](https://github.com/Odac/Odac/issues/25)
- refactor server restart and initialization logic ([](https://github.com/Odac/Odac/commit/2e7a23fce515b6a6e6fdfb58e91810d558001c66))

### ⚡️ Performance Upgrades

- core Process Module ([](https://github.com/Odac/Odac/commit/59ece15756bfb80a3ce8a430d60106ec8b9cea7e))

### ✨ What's New

- **release:** customize semantic-release notes generation ([](https://github.com/Odac/Odac/commit/70ba94ef010c10609cce69d2dd7fc32eb8ddd157))
- **server:** new Logging Module ([](https://github.com/Odac/Odac/commit/70699006a36dbcce1f8de3ad549ee6000cd6e3a1))
- synchronize main with dev branch ([](https://github.com/Odac/Odac/commit/654ecd33e9296f3753b95f11568f9d289f0d5a23))

### 🎨 Style

- add PR and author attribution to release notes [#17](https://https://github.com/Odac/Odac/pull/17) ([](https://github.com/Odac/Odac/commit/8ef3e77edb3fc3f6de4582bacf8c3088f5941b76)), closes [#17](https://github.com/Odac/Odac/issues/17) [#1234](https://github.com/Odac/Odac/issues/1234) [#1234](https://github.com/Odac/Odac/issues/1234)

### 📚 Documentation

- add AGENTS.md and update contribution guidelines ([](https://github.com/Odac/Odac/commit/2ef7dcb125eb9b341ecf209cd6f87dc6e0873389))
- framework Docs ([](https://github.com/Odac/Odac/commit/cd7a1cec6ebecc5748bae3ccd0dd934ddf77c3fa))
- server documentation ([](https://github.com/Odac/Odac/commit/27eb89a0f9c5d17c0364112743f3a032d2999195))
- update AGENTS.md with detailed developer guide [#18](https://https://github.com/Odac/Odac/pull/18) ([](https://github.com/Odac/Odac/commit/65a05649ea61ac1d29ae73e3f27dabe0d82425cd)), closes [#18](https://github.com/Odac/Odac/issues/18)

### 🛠️ Fixes & Improvements

- add missing conventional-changelog-conventionalcommits dependency [#22](https://https://github.com/Odac/Odac/pull/22) ([](https://github.com/Odac/Odac/commit/8f8a64fe3a81a5c9015e62755013d141571e5f0d)), closes [#22](https://github.com/Odac/Odac/issues/22)
- **CLI:** fixed CLI Commands ([](https://github.com/Odac/Odac/commit/44c8ef7a2aca9ebdf82317b20dc3c39728cf2676))
- **Framework:** no Controller View ([](https://github.com/Odac/Odac/commit/ae73ae793be0e3b6b6d95eaeb75ba981f0eb49f5))
- rebooting ([](https://github.com/Odac/Odac/commit/9ab17df2a39621be0429cc3ffd52f0326dc8c64a))
- resolve semantic-release configuration and dependency errors [#24](https://https://github.com/Odac/Odac/pull/24) ([](https://github.com/Odac/Odac/commit/b6359b4687f1f15cbb1847e82d49a998e74f5dde)), closes [#24](https://github.com/Odac/Odac/issues/24)

## [0.4.1](https://github.com/Odac/Odac/compare/v0.4.0...v0.4.1) (2025-08-31)

### Bug Fixes

- **server:** Refactor server restart and initialization logic ([#15](https://github.com/Odac/Odac/issues/15)) ([6cc688e](https://github.com/Odac/Odac/commit/6cc688ed95212fa73d022e3f2d8e773a17fe299e))

# [0.4.0](https://github.com/Odac/Odac/compare/v0.3.1...v0.4.0) (2025-08-28)

### Bug Fixes

- Correct license and supported version in docs ([1af458e](https://github.com/Odac/Odac/commit/1af458ead8a1a577e8e4c6c45d8cae4ee1432d5c))
- Update auto-generated PR text to English ([27bab61](https://github.com/Odac/Odac/commit/27bab61461d65737f95e89737bda06753de3bfc5))

### Features

- Add Jest for testing ([4e51bbb](https://github.com/Odac/Odac/commit/4e51bbb1295d44b14f64e661019ac7a526fa96bb))
- Add Jest for unit testing and code coverage ([1bfe78e](https://github.com/Odac/Odac/commit/1bfe78eeabc0af1178ba9bc678ab8a2eaa7d9bf8))
- add semantic-release ([7a88e9e](https://github.com/Odac/Odac/commit/7a88e9eb3cee12d6d316c776e7d88e8de6b26c55))
- add semantic-release with npm publishing ([5c2568d](https://github.com/Odac/Odac/commit/5c2568dac9ca6284718e087ce67a519a21bfe1c5))
- Complete project refactor and feature enhancement ([d3bcc19](https://github.com/Odac/Odac/commit/d3bcc1995af8f0548a0bbd8c0396db6775d4b5cf))
