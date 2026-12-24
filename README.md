# qits-mirror-node-godaemon

The **node mirror** in Go: one container per build node, started by the node's system runner, that
serves what the node's builds read most. It has three independent parts:

- **git**: bare mirrors of the platform's repositories, served read-only over HTTP and kept fresh by
  the event stream.
- **artifacts**: a read-through cache in front of qits-artifacts (Maven, npm, Go).
- **images**: a read-through cache for the container images the node's builder pulls.

It is the port of `qits-mirror-node-daemon` (Java) under work item qits-5049: the same settings, exit
codes, paths and texts, and the same files on the same volumes, so that either can take over from the
other. The image is `qits/qits-mirror-node-go`; the Java one's name stays its own.

**Status: the frame.** Settings, `probe`, `--version`, logging, the platform token, the doors
(`/live`, `/ready…`) and the shared streaming helpers are here. The artifacts part is written and not yet
wired in; git and images are not here. A part that is on answers 503 and is never ready, so the runner
routes nothing to it.

## Running

    qits-mirror-node            the mirror, until SIGTERM
    qits-mirror-node probe      asks this container's own /live; 0 on a 200, else 1 (the HEALTHCHECK)
    qits-mirror-node --version  qits-mirror-node <version>

Exit codes: 0 after a stop, 2 for a bad setting or a directory that cannot be made, 1 for a port that
cannot be bound.

Every setting is a `QITS_MIRROR_NODE_*` variable. `internal/settings` is the list, with defaults and
refusals. The runner sets them (`internal/nodemirror` of qits-system-runner-godaemon).
`…_MIRROR_URL` and `…_IMAGE_MIRROR_URL` are accepted and ignored, because the runner still sends them.

| Path | Answer |
|---|---|
| `/live` | 200 `live` as soon as the server answers |
| `/ready` | 200 `ready` when every part that is on is ready, else 503 with the reasons |
| `/ready/git`, `/ready/artifacts`, `/ready/images` | that part alone; 503 while it is off |

With only the images part on, the image listener answers them; otherwise the main one does.

## Layout

| Package | What | Java |
|---|---|---|
| `cmd/qits-mirror-node` | arguments and exit codes | `Main` |
| `internal/app` | directories, listeners, which part answers what | `Main.run`, `GitHttpServer.onRequest` |
| `internal/settings` | the environment | `MirrorNodeSettings` |
| `internal/probe` | the health check | `Probe` |
| `internal/doors` | `/live` and `/ready…` | `GitHttpServer.doors` |
| `internal/token` | the platform token | `Bearer` |
| `internal/stream` | asking upstreams and answering clients within limits; read its package comment first | spread over the three servers |
| `internal/artifacts` | the artifacts part: the proxy, which paths it refuses, caches and answers itself, and the rewriting of tarball urls | `ArtifactsProxy`, `ArtifactPaths`, `PackumentRewriter` |
| `internal/artifactstore` | the artifacts volume; its package comment is the format | `ArtifactStore`, `InventorySync.heldFiles` |
| `internal/logging`, `internal/buildinfo` | the redacting logger, the name and version | `MirrorNodeBinary` |

## Build and test

    go vet ./... && go test ./...
    CGO_ENABLED=0 go build ./cmd/qits-mirror-node

The binary uses the standard library alone. The image: see the head of `docker/Dockerfile`; its build
stage runs the binary's two smoke checks.

## Differences from the Java daemon

Everything not listed here is meant to be the same. A difference that is not here is a fault.

**Limits and broken answers**

- The upstream's idle limit counts only while the mirror waits for the upstream. Java's clock also ran
  while a slow client was being written to, so on a forwarded answer a client that paused for 30 s was
  cut, though it was meant to have 10 minutes.
- An answer that cannot be finished ends in a TCP reset. Java closed the connection, which an HTTP/1.0
  client without a `Content-Length` takes for the end of the file.
- The connect limit also bounds the TLS handshake.
- An HTTP/2 connection to an upstream is pinged after 30 s of silence, so that a dead one is replaced.

**Token**

- When a token request fails, all callers who waited for it get that error. In Java each of them then
  asked again, one after the other.
- A 401 drops the token it was answered to, not one that another caller has fetched meanwhile.
- The 30 s limit includes the answer's body, the answer may have 1 MiB, and a token is kept for a year
  at most.

**Artifacts**

- A path with raw bytes beyond ASCII, which no client sends unescaped, is never cached. The name Java
  gives such a file depends on the locale its binary was built with. Such bytes, in a path or a header,
  are forwarded as they came; Java escaped them wrongly or sent question marks.
- Whatever the cache's disk refuses, a waiting request is forwarded without storing, as long as nothing
  was sent to it. Java did so only when the directory could not be made; a full disk, a name that is too
  long or a file that cannot be read was a 502, although the upstream had the file.
- A 200 is forwarded and not stored when it has a `Content-Encoding`, because the cache does not keep
  that header, or when only the end of the connection says where it ends, because then a broken one
  looks whole. Java stored both. qits-artifacts sends neither.
- `Content-Encoding` is passed on, and such a JSON body is not searched for tarball urls. Java dropped the
  header, so that the client could not read the body.
- When a file's download is answered with another success than 200 and more than 64 KiB, each waiting
  request is forwarded. Java cut the body at 64 KiB and sent it as a whole one. Refusals are still cut.
- An upstream's answer without sense (a `Content-Length` that is no number, a 101) is always a 502.
  On a forwarded request Java left the client waiting without an answer.
- A connection that ends before the first byte of an answer is replaced once, as in Java; when it was a
  kept one, `net/http` may already have done so, which makes three tries.

**Artifacts volume**

- Unfinished downloads and readiness probes that a killed process left behind are deleted after a
  start, by the exact form of their names. Java kept them for ever.
- A commit that fails leaves no temporary type file behind. Java left one.
- Of two downloads of one file at once, the file and its type come from the same one.
- The store itself refuses a path that is not in its shortest form (`/a/../b`, `/a//b`). Java's resolved
  it. The proxy refuses such paths before, in both.
- A cached file that turns out shorter than it was when its answer began ends that answer in an error.
- Listing the held files is not broken off by a download that ends meanwhile. In Java that could cost
  an inventory run.

**Texts**

- Log lines are `log/slog` text (`time=… level=INFO msg="…"`), like the Go runner's. The words of the
  messages are Java's. Secret-shaped spans are redacted.
- The settings' line shows the inventory interval as `6h0m0s`, not `PT6H`.
- What a refusal quotes from the platform's libraries is Go's wording: the detail after `is not a url:`,
  after `cannot listen on …`, `no answer from …`, `the upstream could not be reached:` and `the upstream
  failed:`.
- An error about an upstream never contains its URL.

**HTTP**

- Go's server answers a request it cannot parse (`%zz` in the path, no `Host` or a malformed one) with
  400 by itself. It takes a request line of any length up to 1 MiB; Java's answered 414 past 4 KiB.
- It offers no upgrade from HTTP/1.1 to cleartext HTTP/2; such a client gets HTTP/1.1.
- A 304 carries no `Content-Type` or `Content-Length`, a 204 no `Content-Length`.

**Process**

- A listener that fails after it was bound ends the process with 1, so that docker starts it again.
- The certificate authorities are the image's, read at run time. The Java binary carried its own.
- An inventory interval over 292 years counts as 292 years.
