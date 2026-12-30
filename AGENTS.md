# mate-loader

The release loader of a Zerops Mate container. It decides which Mate server and which zcp run there,
stages them, starts them behind a gate, judges them and commits or marks them failed. One record on
disk (`/var/lib/mate-loader`) is its authority; every effect is preceded by a durable write of it.

Two binaries ship from `cmd/`: `mate-loader` (the run, the wake, a slot's `gate-exec`, the watchdog
feeder `wdfeed`, the watcher of who enters the container `watch`, `status`, `off`) and `mate-boot` (the bootstrap: keeps the units, picks which loader runs, proves a staged newer
loader before promoting it). `mate-release` writes a release's `release.json`; this repository's
and the Mate's release workflows run it.

## What it must never depend on

- A running Mate server or zcp: a run reaches its verdict when either is broken, absent or old.
  The server is asked only over its loopback protocol (`internal/server`); a staged zcp only by
  `zcp version` and `zcp selfcheck --mate`.
- HQ: HQ carries offers, it is never trusted. Every artifact is checked against its
  `release.json` (size and sha256), and without HQ the loader reads the Mate's and zcp's latest
  releases on GitHub itself (`internal/ghlatest`, at most hourly, backing off on 403 and 429). A
  loader release comes only through HQ.
- npm, a registry, a compiler or anything installed at run time: an artifact installs by extraction
  and a rename.
- Anything beyond the Go standard library and `klauspost/compress` (`go.mod`).
- `mate-boot` takes no network action. It changes only through `mate-boot install --from` (zcp's birth
  of a container or `zcp cross-loader [--reinstall]`), never through the loader, so a change to
  `cmd/mate-boot` reaches Mates with the next zcp that carries this loader version.

The contract other parts read (files, requests, `state.json`, units, the server's gate and
protocol) is [docs/contract.md](docs/contract.md). A change to it names its readers (zcp's
`internal/loader` and `docs/mate-contract.md`, the Mate server's update routes, HQ's fleet view) and
updates them with it.

## Gate

```sh
go vet ./... && go test ./...
```

The release workflow runs the same line on a tag; nothing else runs it in CI, so the gate before
landing is the one check every change gets.

## Landing

Land through `bench ship` (it gates, has a risky diff reviewed, and lands). A raw `git push` to `main`
is denied: the landing is main's one writer, so changes are gated and land one at a time.

## Release

A `v<version>` tag on `main` starts `.github/workflows/release.yml`: it tests, builds `mate-loader`,
`mate-boot` and `mate-release` for linux/amd64 (with packed `.zst` forms), writes `release.json` and
publishes the release once every asset is up. HQ learns of it by GitHub's webhook; zcp carries the
loader version it births and crosses containers with (`internal/crossing/loader-version` there).
A running loader takes a newer loader release only through HQ (never from GitHub directly):
`mate-boot` promotes a staged newer one only after it proved itself on throwaway state.

Code and releases are never rolled back; a bad release is fixed forward by a newer one. The
bootstrap's own recovery (below in the contract, Self-recovery) is not a rollback of a release.
