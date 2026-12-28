# A new version of the mirror on a node

For the person at the desk. A new version reaches the nodes by itself: qits-maintenance raises the pin in qits-system,
and each system runner replaces its mirror's container once no release step and no image build runs there. The new
container uses the same three volumes. A download that a workspace makes at that moment fails and has to be repeated.

## Right after

Read the new container's log. All of it must be so:

| Look for | Must be |
|---|---|
| `the listing names N repositories; M not held yet, to clone` | the same N as before, and M is 0, or the few whose clone had not finished |
| `the image cache holds N entries, N bytes` | as before |
| `fetched …` | one line for every repository. That is normal at each start |
| `cloned …`, `artifacts: cached …`, `filled …` | no burst of them |
| `removed the mirror of project …` | only for repositories that were archived or deleted |
| `removing the unfinished clone …`, `removing … which a killed git left behind` | harmless, a few at most |
| `the mirror of … is damaged, removing it to clone it again: … is empty` | only after a power cut. The clone follows by itself; until then `/ready/git` is 503 |
| `… failed after …` and then `fetching … again in N s` | harmless when a `fetched …` of that repository follows |
| other lines with `WARN` or `ERROR` | none that repeat |
| `/ready/git`, `/ready/artifacts`, `/ready/images` | 200 within a few minutes |

## The next day

- `inventory sync, …: N kept, N deleted` comes at the start and every six hours. **A large `deleted` is the alarm.**
  It should be close to what the version before had.
- The container's memory stays well below 512 MiB, and it was not restarted.
- The volumes have about the size they had.

## Back to an older version

    qits targets mirror-image set --target <name> --image <registry>/qits/qits-mirror-node-go:<version>
    qits targets mirror-image clear --target <name>

The first gives one node an older version, on the same volumes; do it while no release step runs there. It stays
until the second, which has the node follow the platform again. The way back leads to an older version of this
mirror only.

## When it goes wrong

| What happens | What to do |
|---|---|
| The container does not start, or starts again and again | Read the last line. Exit 2 is a setting or a directory, 1 is a machine whose name server does not answer yet (it ends by itself once one does) or a port that something else holds. If it is neither, go back to the older version |
| A `cloned` burst, or a large `deleted` | Go back at once and keep the log. What was deleted is fetched again by itself; it costs time, not data |
| `/ready/git` stays 503 | The text says why. If it names the platform, an older version would have the same trouble; wait. Otherwise go back |
| Builds fail with checksum or `not our ref` errors | Go back, keep the log and the name of the file or commit |
| The container is killed for its memory | Note the time and what ran. Go back if it happens twice |
| The older version does not work on the volumes either, or a file is damaged in another way than empty | Reset the node's mirror (`qits targets reset-mirror`). It empties the cache, so it is the last resort |

Nothing on these volumes exists only there. The worst case is a slow day while the caches fill.
