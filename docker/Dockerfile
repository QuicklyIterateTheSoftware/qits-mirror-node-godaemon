# qits-mirror-node-godaemon: the node mirror, in Go (qits-5049).
#
# THE ARTIFACT IS AN IMAGE, as the Java mirror's was: the static `qits-mirror-node` binary and git, in
# a container the system runner starts on its node (`qits-system-runner-mirror-<id8>`, `--network
# host`). The binary's path, the entrypoint, the user, the directories, their modes and the health
# check are the Java image's, unchanged, because the two take over each other's volumes. The image
# name is its own, qits/qits-mirror-node-go (see .config/qits/release.yml for why).
#
# Build from the repository root:
#
#     docker build -f docker/Dockerfile --build-arg QITS_DOMAIN=<domain> \
#       --build-arg QITS_VERSION=<version> \
#       --secret id=qits-client-id,src=<file> --secret id=qits-client-secret,src=<file> .

ARG QITS_DOMAIN=wohlben.eu

# --- build: one static Go binary (CGO_ENABLED=0) ----------------------------------------------
FROM registry.qits.${QITS_DOMAIN}/hub/library/golang:1.27 AS build
ARG QITS_DOMAIN
ARG GOPROXY
ARG GONOSUMDB
ARG QITS_VERSION=dev
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
WORKDIR /src
# The modules are the tests' alone; the binary has none.
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    --mount=type=secret,id=qits-client-id \
    --mount=type=secret,id=qits-client-secret \
    set -eu; \
    GOPROXY="${GOPROXY:-https://registry.qits.$QITS_DOMAIN/artifacts/go/go,https://registry.qits.$QITS_DOMAIN/artifacts/go/golang,off}"; \
    GONOSUMDB="${GONOSUMDB:-qits.$QITS_DOMAIN}"; \
    export GOPROXY GONOSUMDB; \
    id="$(cat /run/secrets/qits-client-id 2>/dev/null || true)"; \
    secret="$(cat /run/secrets/qits-client-secret 2>/dev/null || true)"; \
    if [ -n "$secret" ]; then \
      NETRC=/tmp/qits-netrc; export NETRC; \
      (umask 077; printf 'machine registry.qits.%s login %s password %s\n' \
        "$QITS_DOMAIN" "$id" "$secret" > "$NETRC"); \
    fi; \
    status=0; \
    go mod download || status=$?; \
    rm -f /tmp/qits-netrc; \
    [ "$status" = 0 ] || exit "$status"; \
    GOPROXY=off go build -trimpath \
    -ldflags "-s -w -X qits.wohlben.eu/qits-mirror-node-godaemon/internal/buildinfo.Version=${QITS_VERSION}" \
    -o /out/qits-mirror-node ./cmd/qits-mirror-node

# --- the binary's smoke (the Java Dockerfile's, qits-3756) --------------------------------------
# THE VERSION PROBE: `--version` prints `qits-mirror-node <version>`, that one line, with the version
# the release stamped. Under `env -i`, so nothing of this RUN's environment can stand in for it.
# THE NO-ENVIRONMENT PROBE: the line an operator who ran the image bare gets, exit 2.
RUN binary=/out/qits-mirror-node; \
    printed=$(env -i "$binary" --version); \
    [ "$printed" = "qits-mirror-node $QITS_VERSION" ] || { \
      echo "the binary printed '$printed', the build stamped '$QITS_VERSION'" >&2; exit 1; }; \
    code=0; \
    env -i "$binary" >/dev/null 2>&1 || code=$?; \
    [ "$code" = 2 ] || { echo "the mirror binary started with no environment exited $code, expected 2" >&2; exit 1; }; \
    echo "qits-mirror-node built: $printed, $(sha256sum "$binary" | cut -d' ' -f1)"

# --- image: THE ARTIFACT, AND THE DEFAULT (LAST) STAGE ------------------------------------------
# Alpine, because the mirror shells `git` for every clone, fetch and served request. `git-daemon` is
# the package that carries git-http-backend, which `git` does not; without it every request the
# mirror serves answers 500, so the RUN asserts it is there. The CA bundle is asserted too: the Go
# binary reads the system's roots at run time, where the Java native image carried its own.
#
# 3.22 AND NOT NEWER without a ticket of its own: a node can go back to an older version of this
# image, and a newer git could write a repository the older one cannot read. A bare Docker Hub name on purpose, as in the Java
# Dockerfile: the platform's builder rewrites docker.io to its mirror.
#
# NON-ROOT, uid 10001, which owns the three directories: docker seeds a fresh named volume from what
# the image has at the mount path, ownership included, so the runner's volumes arrive writable.
#
# THE HEALTHCHECK IS LIVENESS, NOT READINESS (qits-3004): `probe` asks the daemon's own /live. The
# parts are ready independently, and the runner asks /ready/<part> itself before it routes each.
# --start-interval, because the node's release steps wait until docker says "healthy" (qits-5564):
# without it Docker Engine 25 and 26 make the first check only after --interval. It counts within
# --start-period alone; a mirror that needs longer is then checked every --interval.
FROM alpine:3.22 AS image
RUN apk add --no-cache git git-daemon \
 && test -x "$(git --exec-path)/git-http-backend" \
 && test -s /etc/ssl/certs/ca-certificates.crt \
 && addgroup -S -g 10001 qits-mirror \
 && adduser -S -D -u 10001 -G qits-mirror -h /home/qits-mirror qits-mirror \
 && mkdir -p /var/lib/qits-mirror-node /var/lib/qits-mirror-node-artifacts \
      /var/lib/qits-mirror-node-images \
 && chown 10001:10001 /var/lib/qits-mirror-node /var/lib/qits-mirror-node-artifacts \
      /var/lib/qits-mirror-node-images \
 && chmod 750 /var/lib/qits-mirror-node /var/lib/qits-mirror-node-artifacts \
      /var/lib/qits-mirror-node-images
COPY --from=build /out/qits-mirror-node /usr/local/bin/qits-mirror-node
ENV QITS_MIRROR_NODE_DATA_DIR=/var/lib/qits-mirror-node \
    QITS_MIRROR_NODE_IMAGES_DIR=/var/lib/qits-mirror-node-images
USER 10001:10001
WORKDIR /var/lib/qits-mirror-node
HEALTHCHECK --interval=15s --timeout=5s --start-period=20s --start-interval=1s --retries=2 \
  CMD ["/usr/local/bin/qits-mirror-node", "probe"]
ENTRYPOINT ["/usr/local/bin/qits-mirror-node"]
CMD []
