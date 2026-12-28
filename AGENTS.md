# qits-mirror-node-godaemon: working notes

Read `README.md` first, and the package comment of `internal/stream` before you touch anything that
answers a request.

**This is a port.** The Java daemon (`qits-mirror-node-daemon`) decides what is right, its oddities
included. A deliberate difference goes into the README's list with its reason, in the same commit.
Improvements are tickets of their own. A ported test says in a comment which Java test it was.

**A node can go back to an older version of this mirror** (`docs/take-over.md`), never to the Java daemon, which
is archived. So paths, names, modes and mtimes on the volumes stay as they are: add no file, marker or format.
`internal/app/testdata` has volumes that the Java daemon wrote, and `TestItTakesOverTheVolumesOfTheJavaDaemon`
starts the mirror on them. Stay on `alpine:3.22`: a newer git may write repositories that an older version's git
cannot read.

**The binary has no dependency outside the standard library.** Tests may, and `go.mod` names only theirs.

**A stop ends everything within 6 s**, and docker kills after 10. Whatever runs by itself starts in
`App.start` and ends in `App.stop` of `internal/app`, within a limit of its own and beside the others.
`TestAStopIsQuickWhateverHangs` has everything hang at once; add what is new to it.

**Never a clean end for a truncated answer, and never a wait without a limit.** Requests to upstreams go
through `stream.Do`, listeners are `stream.NewServer`'s, bodies are copied with `stream.Copy`, and an
answer that went wrong ends in `stream.Fail` or `stream.Abort`. Never `http.ServeMux`,
`http.ServeContent`, `net/http/cgi`, `http.Error` or `http.Server.WriteTimeout`.

**A wrong listing deletes clones.** Whatever is odd about an answer in `internal/platform` fails the listing
or makes its part not whole. Never decode a platform answer into a struct: Go matches field names in any
case and turns null, missing and empty into one value. README, "When a mirror is deleted", is the full
list; each case there has a test. The same goes for `internal/inventory` and "When a cached file is deleted".

**The runner's contract**: a part that cannot serve must be 503 on its readiness door, because the
runner sends builds to whatever says 200. `/live` is 200 whatever the parts say.

**The end of git's output is not a whole answer.** `internal/githttp` ends one cleanly only after
`exchange.run` has checked everything its package comment names; whatever else can break an answer goes
into that check.

**git children** go through `gitstore.Runner.Run`, or `gitstore.Whole` for one that is streamed: the daemon
is process 1 of its container, so what a child leaves behind stays. One mirror has one writer, the job of
`gitsync.Queue`; `Store.Sync` and `Store.Remove` are called from nowhere else.

**Secrets**: the client secret is a `logging.Secret`; a token is never logged, never in an error and
never in a child's arguments. Errors about the token endpoint do not quote its answer.

**Tests** use real servers, connections and processes, no mocks. A limit is tested with a short one, and
what must not be cut stays far below it, because the machines are shared and slow. A test that writes a
program and starts it holds `syscall.ForkLock` while it writes. The race detector needs cgo.

**Pacts** come from the daemon's own clients (`internal/contracts`), never from a request built in a test. Use
a provider state that the provider's golden masters have.

There is no `deployments.yml`, and there must not be one: the runner starts this image, and qits-system
says which.
