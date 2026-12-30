# The loader's contract

What other parts read and write of a container the release loader owns. The code is the authority;
each section names its owner. zcp's side of the same seam is `zeropsio/zcp:docs/mate-contract.md`
(The release loader).

## Files

| path | what | owner |
|---|---|---|
| `/var/lib/mate-loader/` | the store: the record, `versions/<component>/<version>/`, `inbox/`, `loader/` | `internal/units` |
| `/var/lib/mate-loader/state.json` | the public projection of the record, rewritten after every change; its presence is what makes a container loader-owned | `internal/run/state.go` |
| `/var/lib/mate-loader/inbox/` | requests, one JSON file each | `internal/run/requests.go` |
| `/var/lib/mate-loader/mate-current` | symlink to the committed Mate's directory | `internal/run/mate.go` |
| `/usr/local/bin/zcp` | symlink to the committed zcp | `internal/run/mate.go` |
| `/var/lib/mate-loader/loader/boot.json` | the bootstrap's record: good and previous loader | `cmd/mate-boot` |
| `/var/lib/mate-loader/watch/state.json` | what the watcher saw and has not yet told; it is kept in memory over a restart and here over a start of the container | `internal/watch/state.go` |
| `~/.t3/computer-addresses.json` | written by the Mate server, read by the watcher: `{"addresses": [...]}`, from which the computers its person let in dial port 22. Absent: every connection counts | `internal/watch/loop.go` |
| `/run/mate-loader/gate.sock` | the gate a slot's server is started through (held during a run) | `internal/gate` |

A component's directory holds the payload (`zcp`, or the Mate under `package/` with its
dependencies in `package/node_modules` and an executable `package/bin/mate`), `manifest.json` (the
release entry it was checked against), the release's `release.json` and `.verified`.

## Requests

A writer writes `inbox/<id>.json` to a dot-named temp file and renames it: the rename is acceptance,
and a request is read whole or not at all. Requests are taken in arrival order (the file's mtime,
the name breaking a tie); an id already known is taken once. A file is removed only after the record
holds it.

```json
{"id": "<uuid>", "kind": "update", "targets": {"mate": "", "zcp": "9.430.0"}}
```

- `targets` is an object of component (`mate`, `zcp`) to bare version; `""` is the newest
  offered; a leading `v` is dropped. Any other shape is refused.
- Kinds:
  - `update`: install the targets. A named version is installed exactly or the request fails.
    `""` is the newest offered when the update starts: a release while it waits (a busy Mate) moves
    it to that one, and it fails for a version withdrawn only when no other is offered. Each component
    ends once, on its own: one with nothing newer, or installed while another waits, is done.
  - `dev`: install a dev build: `"artifacts": {"<component>": {"path": "...", "version": "..."}}`.
    Refused against production or an unreadable environment, without an active pin, or naming no
    artifact. A Mate artifact must be a `.tgz` or `.tar.gz` (extracted); any other file is a binary. The file must stay until the receipt is done.
  - `restart`: a handover onto the committed pair.
  - `pin` (`reason`, `until`: default 24 h, at most 7 days) and `pin-end`: while a pin is active
    the loader takes no release on its own, only one a person's request names.
  - `hold-local` (at most 30 min) and `release-local`: a maintenance hold; staging waits.
  - `off` and `on`: stop the Mate until `on`, and start it again; each drops a pending one of the other.
  - `wake`: ask for a run.
- A request that cannot be read or has an unknown kind is refused with a done, failed receipt.

## state.json

Schema 1 (`internal/run/state.go`). Readers must ignore fields they do not know.

| field | meaning |
|---|---|
| `schema` | 1 |
| `phase` | the run's phase; `off` once `mate-loader off` stopped it |
| `committed` | per component (`mate`, `zcp`, and `loader`: the bootstrap's good loader) the committed version |
| `zcpGeneration` | bumps on every zcp commit; the server rotates idle sessions on it |
| `available` | per component the newest discovered version that is newer than committed and still eligible |
| `offer` | per component the version an attended update installs now, recovery from a dev build whose pin ended included; `{}` when none. A page shows Update when it is not empty and holds no rule of its own |
| `policy` | the organization's update policy as stored (`hold` or `auto`), `unknown` before any |
| `lastAsk`, `lastAskError` | the last ask of HQ and its error |
| `lastDiscovery` | the last successful discovery (HQ or GitHub) |
| `waiting` | per component what an update waits on |
| `failed` | per component the newest failed version still not eligible: `version`, `why`, `class`, `at`, `until` (absent for a permanent mark) |
| `requests` | each request with its receipt: `id`, `kind`, `targets`, `at`, `done`, `outcome`, `resolved`, `result` (`pending`, then `committed`, `failed`, `partial`, `held` or `done`) |
| `capabilities` | per component the committed version's capability list: a release's from its `release.json`; a dev or imported zcp's from the staged binary's own `zcp capabilities --json` |
| `pin` | the active pin (`reason`, `until`) or null |
| `abandoned` | an attempt given up, or null |
| `enabled` | false after `off` until `on` |
| `serving` | the committed Mate version while idle and a server is ready, else null |

A failure class is `bad-artifact` (permanent), `no-space`, `timeout` or `transient` (back-off).

## Units

Written by `mate-boot units` from `internal/units`; enabled: `mate-server.socket`, `mate-loader.timer`,
`mate-loader-inbox.path`, `mate-loader.service`, `zcp-work.service`. Also `mate-socket-hold.service`,
`mate-server@.service` (a slot; its ExecStart is `mate-loader gate-exec`) and `mate-loader-wake.service`.
The loader keeps two drop-ins, because a loader release reaches every container and a new `mate-boot` does not. They
apply to a running unit without a restart.
`mate-server@.service.d/out-of-memory.conf`: the agents and their commands run in the server's unit, so a command that
is killed for memory fails alone. The server and the other turns go on, and the agent reads the command's exit.
Its watchdog is 180 s, from the server's next start, because a lack of memory can hold the whole container still for a minute.
The loader also keeps a marked block in `/etc/zsh/zshenv`: every shell sets its `oom_score_adj` to 600, and what it
runs inherits that. The agents run their commands in zsh, and the server and the agents start without a shell, so
the kernel takes a command before the server or another turn.
`zcp-work.service.d/restart-delay.conf`: a zcp-work that ends by itself starts
again after 3 s, then after a growing delay up to 5 min; a zcp the loader installs starts at once. The
count starts over once zcp-work has stayed up for an hour. An end with exit code 2 is not restarted by systemd:
the next loader run starts it again and tells it as one end.
`mate-watch.service` is written, linked and kept running by the loader too (`internal/run/watcher.go`), only by a loader that
`/usr/local/lib/mate-loader/mate-loader` names, never by one on trial. It runs `mate-loader watch` as `zerops` with
`CAP_NET_RAW` alone and is up before Zerops's daemon lets anybody in; one that is missing, broken or frozen delays that by at
most 2 s and keeps nobody out. See The watcher.
A new inbox file wakes a run through the path unit. The server's changing environment (the live env
store) is read when a slot starts (`internal/launchenv`), never written into a unit.

## The watcher

`mate-loader watch` (`internal/watch`) sees the first packet of every connection to SSH (22) and to Zerops's terminal (65436)
and tells HQ before the visitor's first command can run. It only copies packets: none is held, changed or refused. The
container's own connections are no visits. It also checks who is connected when it starts.

- It tells `POST /api/mate/visits` with the project's key: `{"container": "...", "items": [...]}`. An item is a visit (its way,
  address, first and last sight, number of tries), a start, a time nobody watched, or that the environment's variables
  changed (no name, no value). It is resent until HQ's own answer names its number in
  `kept`; any other answer, a balancer's among them, keeps it. An empty list says every 4 minutes that somebody watches.
- The address of a service that dials over IPv4 is told as its IPv6 one, found by the project's own names.
- What it did not see it says: a start of the container without a clean end before it, dropped packets, no socket.
- Of the environment it reads `env` and `env.json` in the live env store's folder. It keeps fingerprints, never values.
- systemd keeps its packet socket and its memory over its restart, so a crash loses no connection. A full disk stops only the
  copy a start of the container would read.

The Mate's server connects to the Unix socket `/var/lib/mate-loader/watch/door` (0600). Each side writes one JSON
object per line. A bad line, a line over 4 KiB from the server or a full queue closes that connection.
The watcher sends `{"hello":{"container":"...","number":N}}` with its last number, then a `closing` for each
new connection, even when HQ gets several tries together. For example, it sends
`{"closing":{"number":7,"kind":"visit","at":"2026-01-01T00:00:00Z","visit":2,"way":"ssh","address":"192.0.2.1"}}`.
The time is the packet's UTC time and `visit` is the first number of the visit. For `variables`, `unwatched` and
`started` it sends only `number`, `kind` and `at` inside `closing`.

After `{"read":"id"}` the watcher checks packets, drops, standing connections as needed and the environment.
It sends all closings through N before `{"read":"id","number":N,"now":"..."}`. If capture is unavailable or
a look failed it replies `{"read":"id","unknown":"..."}`. For `{"told":"id","number":N}` it waits until nothing
through N needs HQ's answer, then replies `{"told":"id","number":M}` with the highest number HQ has kept.

The watcher ignores SSH from addresses in `~/.t3/computer-addresses.json` unless the file includes `"vouched":true`.
Then it sends the server a closing with `"computer":true`. The server proves the link with `{"mine":"address"}`
at most ten seconds before the connection or thirty after it. Without proof the watcher reports the visit to HQ and sends
the closing again without `computer`, keeping the original number and time.

## The server

A slot's server is started through the gate: the shim says hello, gets its attempt and passes the
connection to the server as fd 4; the server says prepared and waits for go. No go (end of file)
means the server exits 0 touching nothing. During a run the loader talks to the server on
`127.0.0.1:3773` under `/api/mate/update/`: `readiness` (protocol, version, bootId, phase
`candidate` or `committed`, attempt, schema, ready, blockers), `drain`, `cancel`, `exit`, `commit` and
`abandon` (`internal/server`). An `exit` that gets no answer (the line broke, no status) is no
refusal by itself: the loader waits for the old server's process as after a `200`, and goes on once
it is gone or the old boot's readiness names this attempt's exit; the old boot answering without it,
or neither within the old server's exit time, is a refusal. A Mate release declares `mate.contract`
in its `package.json`; one without it is never started.

A staged zcp is smoke-tested with `zcp version` and `zcp selfcheck --mate` before it is committed.

## Releases

Each component's GitHub release carries `release.json` (`internal/release`, written by
`mate-release`): each asset's size and sha256, the component, repository, channel and platform, and
floors. Nothing is signed: every download is checked against it. A zcp comes from the newest one Zerops keeps
read-only on every host, `/opt/zerops/bin/zcp`, when that is exactly the release wanted: it is copied, never run
or linked there; any other or no file there means the download, at once. The loader asks HQ first (project
key to HQ's origin only, redirects not followed), telling it what this container runs; `crashing` in that ask
names a side job that keeps ending by itself and how often it did, which HQ's operator screens show.
Without a usable answer, or when HQ's catalog has not changed for 24 h, it reads the Mate's and zcp's `releases/latest/download/release.json` on GitHub,
at most once an hour per Mate with back-off on 403 and 429 (`internal/ghlatest`). A loader release
comes only through HQ, or with zcp's carried loader version at a birth or crossing. A switch of the Mate and zcp is
ordered so that every pair passed through meets both floors (`internal/plan`).

## Self-recovery

`mate-boot` runs the previous loader instead of the good one after 3 consecutive failed runs, or
when a promoted loader has not discovered within 24 h; an environment failure (exit 75) does not
count. This is the bootstrap keeping a working loader, not a rollback of a release: releases are
fixed forward.
