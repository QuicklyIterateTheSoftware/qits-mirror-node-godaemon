# Switching a node to the Go mirror, and back

For the person at the desk. One node at a time; `qits-laptop` first, then `workstation`, then `ws-proof`.
Both mirrors use the same three volumes and the same ports, so exactly one of them runs on a node. Neither
copies or converts anything.

The switch is the node's own mirror image in qits-system (a later platform step; without it all nodes would
switch at once). The system runner then replaces the container by itself.

## Before

All of this must be true:

- The new image `qits/qits-mirror-node-go` **and** the running Java image are in the registry, and both are kept
  there. The way back needs the Java one.
- The node's mirror is healthy: `/ready`, `/ready/git` and `/ready/artifacts` answer 200.
- No release step runs on the node. Put it into maintenance and wait until its leases have ended.

Write down, from the Java mirror's log since its last start and last six-hourly sync:

- `the listing names N repositories`
- `the image cache holds N entries, N bytes`
- `inventory sync, registry files: N kept, N deleted` and the same line for `images`
- the size of the three volumes `qits-system-runner-mirror-state-…`, `-artifacts-…` and `-images-…`

## Switch

Set the node's mirror image. The runner stops the old container (at most 10 s), pulls, and starts the new one.
Until it is ready, builds go straight to the platform, only slower. End the maintenance once it is ready.

## Right after

Read the new log. Go on only when all of it is so:

| Look for | Must be |
|---|---|
| `the listing names N repositories; M not held yet, to clone` | the same N as before, and M is 0, or the few whose clone had not finished |
| `the image cache holds N entries, N bytes` | as before |
| `fetched …` | one line for every repository. That is normal, the Java mirror does it too |
| `cloned …`, `artifacts: cached …`, `filled …` | no burst of them |
| `removed the mirror of project …` | only for repositories that were archived or deleted |
| `removing the unfinished clone …`, `removing … which a killed git left behind` | harmless, a few at most |
| other lines with `WARN` or `ERROR` | none that repeat |
| `/ready/git`, `/ready/artifacts` | 200 within a few minutes |

Then let one release step with an image build run on the node.

## The next day

- `inventory sync, …: N kept, N deleted` comes at the start and every six hours. **A large `deleted` is the alarm.**
  It should be close to what the Java mirror had.
- The container's memory stays well below 512 MiB, and it was not restarted.
- The volumes have about the size they had.

Switch the next node only after a day without a finding.

## Back to the Java mirror

Clear the node's mirror image, again without a running release step. The runner replaces the container on the same
volumes, and the Java mirror reads all that the Go one wrote. Check the same table. Three things differ:

- `removing … which a killed git left behind` is a line of the Go mirror only.
- If the Go mirror was **killed** and not stopped (a power cut, `docker kill`), git may have left
  `objects/maintenance.lock` in one mirror. The Java mirror serves it, but git no longer packs it. Let the Go
  mirror start once more and be ready before going back, it deletes the lock.
- The Java mirror may end with exit code 143 when it is stopped, the Go one ends with 0. Both are normal.

## When it goes wrong

| What happens | What to do |
|---|---|
| The container does not start, or starts again and again | Read the last line. Exit 2 is a setting or a directory, 1 is a machine whose name server does not answer yet (it ends by itself once one does) or a port that something else holds. Go back |
| A `cloned` burst, or a large `deleted` | Go back at once and keep the log. What was deleted is fetched again by itself; it costs time, not data |
| `/ready/git` stays 503 | The text says why. If it names the platform, the Java mirror would have the same trouble; wait. Otherwise go back |
| Builds fail with checksum or `not our ref` errors | Go back, keep the log and the name of the file or commit |
| The container is killed for its memory | Note the time and what ran. Go back if it happens twice |
| The old mirror does not work on the volumes either | Reset the node's mirror (`qits targets reset-mirror`). It empties the caches, so it is the last resort |

Nothing on these volumes exists only there. The worst case is a slow day while the caches fill.
