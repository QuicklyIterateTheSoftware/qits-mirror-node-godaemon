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

**Status: the frame, and what the git part builds on.** Settings, `probe`, `--version`, logging, the
platform token, the doors (`/live`, `/ready…`) and the shared streaming helpers are here, and the
repository listing, the event stream and the sync queue, which nothing uses yet. The three parts are not:
a part that is on answers 503 and is never ready, so the runner routes nothing to it.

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
| `internal/platform` | which repositories exist, and which mirrors may be deleted | `ProjectsDirectory`, `Catalog`, `Repo` |
| `internal/events` | the event stream | `EventFollower`, `SseParser`, `RepoEvent` |
| `internal/gitsync` | the queue of syncs and removals | `SyncQueue` |
| `internal/logging`, `internal/buildinfo` | the redacting logger, the name and version | `MirrorNodeBinary` |

## When a mirror is deleted

The listing is the projects from qits-projects and each project's repositories from the githost. A mirror
on disk is deleted when the listing no longer names it, and only when the part of the listing that would
name it is whole: its project's repositories, or the projects when its project is not among them.

**The whole listing fails, and is read again,** when any of its requests gives no answer, any status but
200 (after one new token on a 401), an answer that breaks off, stalls or is too large, anything but one
JSON object, or no `entries` array in it.

**The projects are not whole** when there are none, when an entry has no `project` object or an id that is
no path segment (the entry is skipped), or when an id or a slug is there twice.

**A project's repositories are not whole** when an entry has no `repository` object, no id or a name that
is no path segment (the entry is skipped), when a repository's id or name is there twice (an id also
across projects, then for both), when the project is listed twice and one of its answers is not whole, or
when the answer is empty and the project has no usable slug.

An empty answer to a slug is asked again by the project's id. Empty both times is whole.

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

**Repository listing**: each of these deletes less than Java does, or ends a wait that Java did not.

- No project at all, a project or repository listed twice, and an empty answer for a project without a
  usable slug (it cannot be asked twice) count as not whole. Java took them for whole. The first would
  have deleted every mirror of the node.
- An id or a name that is a JSON number, boolean, object or array makes its row odd. Java took its text.
- An answer that stalls for 60 s in its body fails the listing; Java's 60 s ended with the headers, and
  the listing then never came back. One over 32 MiB fails it too.
- JSON with comments in it is not read.

**Event stream**

- The 60 s of silence are counted while the mirror waits for bytes, and any byte ends them. Java counted
  whole lines, also while it handled a frame, and looked every 15 s only.
- A frame over 8 MiB drops the stream. The reconnect fetches everything, so nothing is missed.
- A stop also ends a request that still waits for the stream's headers.

**Sync queue**

- A job that fails in a way nobody expected (a panic) is logged; Java dropped it without a word.
- What is asked after the stop is ignored; Java threw an exception at the caller.

**Texts**

- Log lines are `log/slog` text (`time=… level=INFO msg="…"`), like the Go runner's. The words of the
  messages are Java's. Secret-shaped spans are redacted.
- The settings' line shows the inventory interval as `6h0m0s`, not `PT6H`.
- What a refusal quotes from the platform's libraries is Go's wording: the detail after `is not a url:`,
  after `cannot listen on …` and after `no answer from …`.
- An error about an upstream never contains its URL, except the listing's: they name the door that was
  asked, as Java's do.

**HTTP**

- Go's server answers a request it cannot parse (`%zz` in the path, no `Host`) with 400 by itself.
- It offers no upgrade from HTTP/1.1 to cleartext HTTP/2; such a client gets HTTP/1.1.
- A 304 carries no `Content-Type` or `Content-Length`, a 204 no `Content-Length`.

**Process**

- A listener that fails after it was bound ends the process with 1, so that docker starts it again.
- The certificate authorities are the image's, read at run time. The Java binary carried its own.
- An inventory interval over 292 years counts as 292 years.
