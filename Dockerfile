# Stage 0: Build the Go binaries
FROM golang:1.26-alpine AS go-builder
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
# Static binaries; -ldflags="-s -w" strips debug symbols to reduce size.
# Builds all seven: odac, odac-server, odac-watchdog, odac-proxy, odac-dns,
# odac-mail, odac-backup.
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /build/bin/ ./cmd/...
# The notices of everything linked into them, which the image has to carry too.
COPY LICENSE ./
COPY scripts ./scripts
RUN CGO_ENABLED=0 ./scripts/licenses.sh /build/licenses

# Stage 1: The operating system the image runs on
FROM alpine:3.22 AS runtime

LABEL maintainer="emre.red <mail@emre.red>"
LABEL description="Odac Server - Next-Gen hosting platform with DNS, SSL, Mail & Monitoring"

# Runtime dependencies:
#   docker-cli / docker-cli-compose — container management (odac monitor shells
#     out to `docker`; everything else goes through the socket API)
#   smartmontools — smartctl, which reads the physical disks' SMART health
#   sqlite — CLI for inspecting the mail database (the server itself uses a
#     pure-Go driver and does not need it)
#   ca-certificates — outbound TLS (hub, ACME, image pulls)
#   tzdata — TZ env support for Go binaries (Node bundled its own tz database)
RUN apk add --no-cache \
    docker-cli \
    docker-cli-compose \
    smartmontools \
    sqlite \
    ca-certificates \
    tzdata

# Stage 2: What the installed packages are licensed under. Alpine ships no license
# texts, so they come from its SPDX package, in a stage of their own because only the
# few that apply belong in the image. The commit is the one each package was built
# from: its sources and patches are found there.
FROM runtime AS os-licenses
RUN mkdir -p /licenses/alpine \
  && awk -F: 'BEGIN { print "Alpine packages in this image: name, version, license, build recipe and sources\n" } \
       { k = $1; v = substr($0, 3) } \
       k == "P" { p = v } k == "V" { n = v } k == "L" { l = v } k == "o" { o = v } k == "c" { c = v } \
       /^$/ && p { printf "%s %s  %s  https://gitlab.alpinelinux.org/alpine/aports/-/tree/%s (%s)\n", p, n, l, c, o; p = "" }' \
       /lib/apk/db/installed > /licenses/alpine/PACKAGES.txt \
  && ids=$(sed -n 's/^L://p' /lib/apk/db/installed | sed 's/ AND \| OR \| WITH /\n/g' | tr -d '()' | sort -u) \
  && apk add --no-cache spdx-licenses-text \
  && for id in $ids; do \
       if [ "$id" = Public-Domain ]; then continue; fi; \
       cp "/usr/share/spdx/text/$id.txt" /licenses/alpine/ || exit 1; \
     done

# Stage 3: Production Image
FROM runtime

WORKDIR /app

COPY --from=go-builder /build/bin ./bin
COPY --from=go-builder /build/licenses /usr/share/licenses/odac
COPY --from=os-licenses /licenses /usr/share/licenses/odac

# The CLI on PATH (replaces the Node image's `npm link`)
RUN ln -s /app/bin/odac /usr/local/bin/odac

# Create necessary directories
RUN mkdir -p /app/.odac

# Expose ports (documentation only, will use host network)
EXPOSE 80 443/tcp 443/udp 25 587 993 143 53/udp 53/tcp

# Health check: exits 0 while the server accepts API connections
HEALTHCHECK --interval=30s --timeout=10s --start-period=40s --retries=3 \
  CMD ["/app/bin/odac", "healthcheck"]

# Config lives in $HOME/.odac
ENV HOME=/app

# Volumes for persistence
VOLUME ["/app/.odac"]

# Start Odac daemon (Go watchdog supervising the Go server)
CMD ["./bin/odac-watchdog"]
