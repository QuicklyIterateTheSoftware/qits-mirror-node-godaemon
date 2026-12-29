# qits-mirror-node-godaemon

The **node mirror** in Go: one container per build node, started by the node's system runner, that
serves what the node's builds read most. It has three independent parts:

- **git**: bare mirrors of the platform's repositories, served read-only over HTTP and kept fresh by
  the event stream.
- **artifacts**: a read-through cache in front of qits-artifacts (Maven, npm, Go, and the
  picture baselines of web app releases: the blobs of its repository `ci-baselines`).
- **images**: a read-through cache for the container images the node's builder pulls.

It is the port of `qits-mirror-node-daemon` (Java) under work item qits-5049: the same settings, exit
codes, paths and texts, and the same files on the same volumes. The image is `qits/qits-mirror-node-go`.

**Status: it runs on the build nodes; the Java daemon is archived.** What to look at after a new version, and how to
give one node an older one: `docs/take-over.md`.

## Running

    qits-mirror-node            the mirror, until SIGTERM
    qits-mirror-node probe      asks this container's own /live; 0 on a 200, else 1 (the HEALTHCHECK)
    qits-mirror-node --version  qits-mirror-node <version>

Exit codes: 0 after a stop, 2 for a bad setting or a directory that cannot be made or read, 1 for a port
that cannot be bound, a listener that failed, or name servers that do not answer.

Docker copies the machine's `/etc/resolv.conf` only when it starts the container. A mirror that was quicker than
the machine's network (qits-5201), or whose machine has moved to another one (qits-5449), would stay without
names. So it asks every server that the file names, three at most, for the root zone. One answer within 5 s is
enough, also an error such as SERVFAIL. No server is needed when the platform's host is an address or is found
all the same, for example in the hosts file. The check runs:

- at the start: when it fails, the mirror exits with 1;
- every 30 s from then on: when every check has failed for 5 minutes, the mirror stops in order and exits with 1.
  The log has one warning when that begins, and one line when it is over before.

The restart policy then starts it with the machine's new file. Docker doubles its pause between starts, up to a
minute, as long as each run is shorter than 10 s, and a start that fails is. So a machine without a network
tries about once a minute.

An outage of the platform changes nothing on purpose: the mirror keeps running, `/live` stays 200, and it serves
what it holds. Not covered is therefore a server that answers but does not know the platform, such as a guest
network's: it looks the same as an outage.

A stop takes 6 s at most, whatever git, the platform or a client does; docker kills after 10 s. The package
comment of `internal/app` has the order. Go's memory limit is set to 160 MiB, unless
`GOMEMLIMIT` is set: the container's 512 MiB are for the git children too. Measured, daemon and gits together:
145 MB for eight clones at once, 160 MB for four package descriptions of 31 MB, 280 MB for these and eight image
layers together. What can go past 512 MB is git: eight *shallow* clones at once of a repository of 120 MB and
220,000 objects take 480 MB, 670 MB under the Java daemon, and with the four package descriptions 630 MB. Up to 80
MB of this are the pack file in the page cache, which the kernel can take back. This is the sum of what the
processes hold (PSS), taken outside a container: a measurement, no proof under a real limit.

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
| `internal/app` | the wiring: directories, listeners, which part answers what, the order of start and stop | `Main.run`, `GitHttpServer.onRequest` |
| `internal/settings` | the environment | `MirrorNodeSettings` |
| `internal/names` | whether a name server answers, at the start and while the mirror runs | – |
| `internal/probe` | the health check | `Probe` |
| `internal/doors` | `/live` and `/ready…` | `GitHttpServer.doors` |
| `internal/token` | the platform token | `Bearer` |
| `internal/stream` | asking upstreams and answering clients within limits; read its package comment first | spread over the three servers |
| `internal/artifacts` | the artifacts part: the proxy, which paths it refuses, caches and answers itself, and the rewriting of tarball urls | `ArtifactsProxy`, `ArtifactPaths`, `PackumentRewriter` |
| `internal/artifactstore` | the artifacts volume; its package comment is the format | `ArtifactStore`, `InventorySync.heldFiles` |
| `internal/imagestore` | the image cache's disk; its package comment says how to answer a request from it | `ImageStore` |
| `internal/images` | the images part: `Server` answers `/v2/`, `RegistryUpstream` is the way to the registry with login, redirects and retries | `ImageHttpServer`, `RegistryUpstream` |
| `internal/inventory` | deletes from the two caches what qits-artifacts no longer has, at start and every six hours | `Inventory`, `InventorySync` |
| `internal/platform` | which repositories exist, and which mirrors may be deleted | `ProjectsDirectory`, `Catalog`, `Repo` |
| `internal/events` | the event stream | `EventFollower`, `SseParser`, `RepoEvent` |
| `internal/gitsync` | when which mirror is cloned, fetched or removed, and the git part's readiness; its package comment has the wiring | `MirrorNode`, `SyncQueue` |
| `internal/gitstore` | the mirrors on disk and the git children; its package comment says what a reader may rely on | `MirrorStore`, `GitRunner` |
| `internal/githttp` | the git part's HTTP side: `/git/…` through `git http-backend`; its package comment says when an answer is whole | `GitHttpServer` |
| `internal/contracts` | tests only: the consumer pacts | `GithostPactTest`, `ProjectsPactTest`, `InventoryPactTest` |
| `internal/standin` | tests only: a platform with a real githost, and its registry | `StandInPlatform`, `Gits`, `StandInRegistry` |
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
when it has no repository at all.

An empty answer to a slug is asked again by the project's id, because the githost answers 200 and nothing
for a project it does not know. Empty both times is still not whole: the mirrors of a project that was
really emptied stay on disk until the project itself is gone, or has a repository again.

## When a cached file is deleted

The inventory sync reads two paged lists of qits-artifacts: its files, for the artifacts volume's
`registry/`, and its image digests, for the image cache. What is held and not listed is deleted, except

- a file put in place, or an image put in place or read, since the moment before the first page was asked
  for,
- what is being served or filled, and what the disk does not let go (both count as `in use`),
- a `.md5`, `.sha1`, `.sha256` or `.sha512` whose file is listed, because qits-artifacts lists none,
- hidden files, and everything in `mirror/`. That holds the picture baselines, which qits-artifacts neither
  lists nor deletes; over `QITS_MIRROR_NODE_ARTIFACTS_MIRROR_MAX_BYTES` the least recently read ones go.

**Nothing at all is deleted on a list's account**, and a WARN says why, when any of its pages

- gives no answer, any status but 200 (after one new token on a 401), another type than
  `application/json`, or an answer that breaks off, stalls for 60 s or is over 32 MiB,
- is not one JSON object with an array of strings and a `next`, or has a field twice,
- has an entry that this list cannot have: for a file anything but an unescaped path in its shortest form
  under `/artifacts/`, for an image anything but a digest. A `%` followed by two hex digits counts as an
  escape; any other `%` is part of the name,
- has an entry that was there before,
- has a `next` that is not its last entry,

when the list is empty, when it is over 500,000 entries, or when the cache cannot be listed. The two lists
do not depend on each other, and a part that is off is not synced.

## Build and test

    go vet ./... && go test ./...
    CGO_ENABLED=0 go build ./cmd/qits-mirror-node

`internal/contracts` needs cgo and `libpact_ffi`, as the release's build image has them; without them test
the rest: `go test $(go list ./... | grep -v internal/contracts)`.

The binary uses the standard library alone. The image: see the head of `docker/Dockerfile`; its build
stage runs the binary's two smoke checks.

## Contracts

`pacts/` holds one consumer pact per qits service that the mirror asks on its own account: qits-idp (its
token), qits-projects and the githost (the repository listing), qits-artifacts (the two inventories).
`internal/contracts` writes them through the mirror's own clients from the providers' golden masters:

    QITS_GOLDEN_UPDATE=true CGO_ENABLED=1 go test ./internal/contracts -run TestOwnPacts

A new request without a pact or a written reason fails `TestEveryCallHasAPact`. The event stream has none,
because its answer never ends. What the mirror passes on for git, Maven, npm, Go and buildkit is no contract
of its own. No pact can say that a page's `next` is its last entry, because no provider state has two pages;
that nothing comes after the last entry is in the pact.

## Differences from the Java daemon

Everything not listed here is meant to be the same. A difference that is not here is a fault.

**Limits and broken answers**

- The upstream's idle limit counts only while the mirror waits for the upstream. Java's clock also ran
  while a slow client was being written to, so on a forwarded answer a client that paused for 30 s was
  cut, though it was meant to have 10 minutes.
- An answer that cannot be finished ends in a TCP reset. Java closed the connection, which an HTTP/1.0
  client without a `Content-Length` takes for the end of the file.
- The connect limit also bounds the TLS handshake.
- Upstreams are asked over HTTP/1.1 only, each request on its own connection: one TCP connection through the
  gateway carries about 0.6 MB/s (qits-5360), so parallel fetches need parallel connections. A dead connection
  fails only its own request, which the head and idle limits bound.

**Token**

- When a token request fails, all callers who waited for it get that error. In Java each of them then
  asked again, one after the other.
- A 401 drops the token it was answered to, not one that another caller has fetched meanwhile.
- The 30 s limit includes the answer's body, the answer may have 1 MiB, and a token is kept for a year
  at most.

**Artifacts**

- A package list (an npm packument) over 32 MB has its tarball urls changed to the mirror as it passes; Java
  sent it on unchanged. vite's has 39 MB: pnpm wrote the platform's address from it into a lockfile, and an
  install through the mirror then got a 401.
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

- An empty file of the upstream is forwarded each time and not stored. Java stored it.

**Artifacts volume**

- A cached file without a byte counts as not held, and the next request fetches it again: a power cut can leave
  it. Java served it for ever.
- Unfinished downloads and readiness probes that a killed process left behind are deleted after a
  start, by the exact form of their names. Java kept them for ever.
- A commit that fails leaves no temporary type file behind. Java left one.
- Of two downloads of one file at once, the file and its type come from the same one.
- The store itself refuses a path that is not in its shortest form (`/a/../b`, `/a//b`). Java's resolved
  it. The proxy refuses such paths before, in both.
- A cached file that turns out shorter than it was when its answer began ends that answer in an error.
- Listing the held files is not broken off by a download that ends meanwhile. In Java that could cost
  an inventory run.

**Inventory sync**: each of these deletes nothing where Java deleted every file that the odd list did
not name, or ends a wait that Java did not.

- An empty list. In Java it emptied the cache.
- An entry that cannot be a file's path or a digest, such as an escaped path or a digest without its
  `sha256:`. It would mean that the list's form has changed, and then no held file is found in it.
- A `next` that is not the page's last entry, an empty page with a `next`, and an entry that is there twice.
  Java refused only the cursor that was asked with, and could go round others 100,000 times.
- A field that is there twice, bytes that are not UTF-8, and another type than `application/json`.
- An answer that stalls for 60 s in its body, a page over 32 MiB, a list over 500,000 entries.
- An INFO line more says how long each list is, and after a registry sync another says how many files and bytes `registry/` holds. A run that a stop breaks off logs nothing.

**Repository listing**: each of these deletes less than Java does, or ends a wait that Java did not.

- No project at all, a project without any repository, and a project or repository listed twice count as
  not whole. Java took them for whole. The first would have deleted every mirror of the node, the second
  every mirror of the project.
- An id or a name that is a JSON number, boolean, object or array makes its row odd. Java took its text.
- An answer that stalls for 60 s in its body fails the listing; Java's 60 s ended with the headers, and
  the listing then never came back. One over 32 MiB fails it too.
- JSON with comments in it is not read.

**Event stream**

- The 60 s of silence are counted while the mirror waits for bytes, and any byte ends them. Java counted
  whole lines, also while it handled a frame, and looked every 15 s only.
- A frame over 8 MiB drops the stream. The reconnect fetches everything, so nothing is missed.
- A stop also ends a request that still waits for the stream's headers.

**Git children**

- A git child is ended with all its children, and none is left as a zombie. Java ended git alone, and its
  children only when they noticed. What a finished git left running is ended too.
- A git that is stopped or runs too long gets a SIGTERM and 2 s to delete its lock files before it is
  killed. Java killed it at once, and a lock that was left failed every later fetch of that mirror.
- A lock file that a killed git did leave is deleted when it fails a fetch, and the fetch is done again.
  One that fails the upkeep is deleted before the next fetch. The upkeep's own lock,
  `objects/maintenance.lock`, is deleted at start and before each upkeep, because git says nothing about it
  and does nothing.
- git's own upkeep after a fetch (`git maintenance run --auto`) is a child of the daemon, one at a time
  and with one pack thread. In Java git put it into the background, where a removal ran into it and nobody
  reaped it.
- That upkeep leaves a pack of 100 MB or more as it is and joins the smaller ones (`gc.bigPackThreshold`).
  Workspaces hold hardlinks to the packs (qits-5400), so a big one that is written anew would be on the disk
  twice until the last of them ends. The daemon hands the setting to each run: it holds for every mirror on the
  volume, and none of their config files changes. With 50 such packs in one mirror git joins all but the
  largest once. Java had no such limit.
- When the githost refuses the token, git runs once more with a new one. In Java the refused token was
  used until it expired or another request had dropped it.
- git never looks for a repository above the mirror's directory.

**Git mirrors**

- A fetch that failed is repeated after 30 s, doubling to 5 min, until one succeeds. In Java the mirror stayed
  behind until the next push or reconnect. `/ready/git` stays 200 meanwhile: the runner lets no release step start
  on a 503, and one repository that is a little behind is no reason for that.
- At each start, a mirror in which `HEAD`, `packed-refs`, a ref or a loose object has no bytes is deleted and cloned
  again. A power cut can leave such files, because git does not sync small fetches. In Java every fetch and clone of
  that mirror then failed for ever.
- A mirror that git no longer takes for a repository, or a `<name>.git` without a `HEAD`, is cloned again
  and replaced. Java fetched into the first in vain for ever, and could never put a clone in the place of
  the second.
- A removed mirror leaves its name before it is deleted. A removal that was cut short in Java could leave a
  directory that looked like a mirror.
- Links and names that the daemon cannot have made are neither listed nor swept. Java followed a link.
- A repository that is new to the listing is synced also when a mirror of its name is there already: it was
  deleted and created again, or two names were swapped. Java took the old mirror for it until the next
  event, and lost the push that had brought it in.
- A refresh of the listing that fails in a way nobody expected is logged and done again. In Java there was
  no refresh any more until the next start.
- There is one retry at a time per repository. In Java each failed clone started its own, which went on
  beside the others.

**Git over HTTP**

- An answer ends cleanly only when the whole request was handed over, git exited with 0 and the mirror is
  still the one it began with. Java ended it cleanly whenever git's output ended, so that a git that was
  killed or lost its mirror left an answer that looked complete. Now it is a 500 while nothing was sent
  (Java: often an empty 200), and a reset after that. That holds for a git that refuses, too (`not our
  ref`); its message is sent before the reset, and git clients print it.
- A git that sends nothing for 10 minutes while the mirror waits for it is ended, and a client that sends
  nothing of its request for 10 minutes is cut. In Java either kept one of the eight places for ever.
- A client that leaves while it waits for a place gives up its turn. Java started a git for it.
- After a 500 or a 503 for a request that git had, the connection is closed.
- Every `service` in the query must be `git-upload-pack`, and git gets that alone as its query. Java looked
  at the first one, git at the last; Java also took `Service=` and `;` between parameters, and never
  answered a query with a broken escape.
- A header block of git's that is empty, or whose status is not between 200 and 599, is a 500. Java sent
  such a status on. git's own words behind the status are not passed on, nor is a `Transfer-Encoding`.
- `served …` is logged for whole answers only. Java logged it for the others as well.

**Sync queue**

- A job that fails in a way nobody expected (a panic) is logged; Java dropped it without a word.
- What is asked after the stop is ignored; Java threw an exception at the caller.

**Texts**

- Log lines are `log/slog` text (`time=… level=INFO msg="…"`), like the Go runner's. The words of the
  messages are Java's. Secret-shaped spans are redacted.
- The settings' line and the inventory sync's first line show the interval as `6h0m0s`, not `PT6H`.
- What a refusal quotes from the platform's libraries is Go's wording: the detail after `is not a url:`,
  after `cannot listen on …`, `no answer from …`, `the upstream could not be reached:` and `the upstream
  failed:`.
- An error about an upstream never contains its URL, except the listing's: they name the door that was
  asked, as Java's do.
- The 404 for an unknown artifacts upstream names `/artifacts/registry/` only, not `/artifacts/mirror/`.

**HTTP**

- Go's server answers a request it cannot parse (`%zz` in the path, no `Host` or a malformed one) with
  400 by itself. It takes a request line of any length up to 1 MiB; Java's answered 414 past 4 KiB.
- It offers no upgrade from HTTP/1.1 to cleartext HTTP/2; such a client gets HTTP/1.1.
- It answers `Expect: 100-continue`; Java let such a client wait until it went on by itself. A request
  with a `Content-Length` and chunks is read as chunks; Java's server answered 400.
- An answer that turns out to have no body has `Content-Length: 0`; Java sent an empty chunked one.
- A 304 carries no `Content-Type` or `Content-Length`, a 204 no `Content-Length`.
- The words behind the status are Go's (`418 I'm a teapot`), Java's were its own for some.
- After a refusal of a request whose body was not sent yet, the connection is closed. Java kept it open and
  waited for the body.

**Process**

- A stop waits, within its 6 s, until git, the downloads and the inventory sync have ended. Java waited for
  the event stream alone, up to 5 s, and its git children were killed with the container. Whoever still
  waits for a file or for git is told that the mirror is stopping. Answers that are being sent on the main port
  get up to 2 s of the 6 to end, then they are cut.
- A stop by a signal exits with 0. The Java daemon ended with 143 (seen on the JVM, not on the native binary).
- The first token and the housekeeping of the artifacts volume begin after the listeners are up, not
  before.
- A listener that fails after it was bound ends the process with 1, so that docker starts it again.
- So does a name server that does not answer: at the start, or for 5 minutes while the mirror runs ("Running" has
  the details). Java stayed up and healthy without names until somebody started it again.
- The certificate authorities are the image's, read at run time. The Java binary carried its own.
- An inventory interval over 292 years counts as 292 years.

**Images**

- A held blob or manifest without a byte is forgotten and filled again, but for the blob whose digest is that of
  no bytes. Java served it for ever.
- An upstream that sends nothing for 60 s ends a fill. Java waited for ever, and with it every request
  for that digest.
- A fill always frees its digest. In Java an error that was not an `IOException`, or a full disk while
  a tag's manifest was stored, left the digest blocked until the next start.
- A manifest's media type is renamed into place. Java wrote it in place, and a disk that was full just
  then left an empty type for good. A blank or unreadable type now counts as none, so that a request
  for the manifest fetches it again.
- When a blob cannot be put in place, the type that was written for it is deleted at once, not at the
  next start.
- What cannot be read for another reason than being gone stays in the index, so that its bytes count.
- A media type that already lies beside a blob counts into its size from the fill on, not only after
  the next start.
- Entries with the same modification time at start are ordered by name. In Java their order was chance.
- A `WWW-Authenticate` line may hold several challenges and escaped quotes. Java read the whole line as
  one challenge, and none when `Bearer` was not the first.
- A login challenge counts only from the registry's own origin. Java also answered that of a storage it
  was redirected to, with the client's secret at the realm the storage named; the token could not have
  been used there.
- A redirect or a realm without a host is refused with a sentence, and a token that no header can carry
  too. In Java they were unexpected errors, which left the digest blocked.
- A redirect to `?query` alone keeps the whole path, as RFC 3986 says. Java dropped its last segment.
- The token request's 30 s include the answer's body, the answer may have 1 MiB, and a token is kept
  for a year at most.
- Only the refused token is dropped, not one that another request has fetched meanwhile.
- A digest is pinned for the whole request. A blob larger than the whole limit therefore reaches
  those who waited for its fill, and the next fill evicts it. In Java its own fill did, before they had it.
- A client that takes nothing of a held file for 10 minutes is cut. Java had no limit there.
- A held file that cannot be opened is answered 502. Java never answered.
- Behind `failed: ` in a refusal or a log line stands Go's wording. A path with raw bytes beyond ASCII is
  quoted as UTF-8, Java quoted it as Latin-1.
