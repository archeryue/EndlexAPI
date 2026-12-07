# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Commands

Go lives in `~/.local/go` (`~/.local/bin/go`). From the repo root:

```bash
make build                 # static binary -> bin/endlexapi (CGO_ENABLED=0)
make test                  # go vet + go test -race ./...
go test ./internal/release/ -run TestExclusiveReleaseAndRollback -v   # one test
make test-caddy CADDY_BIN=/path/to/caddy   # Caddy client tests against a real Caddy
bin/endlexapi check -config deploy/apps.example.yaml   # validate a config + deps
bin/endlexapi caddy-boot -config ...                    # print Caddy's boot JSON
```

`internal/caddy` tests skip unless `CADDY_BIN` points at a caddy binary.

## Code map

- `cmd/endlexapi` — `serve` / `check` / `caddy-boot`; refuses a non-loopback listen;
  on SIGTERM waits for running operations instead of abandoning a switch.
- `internal/release` — the engine. `engine.go` (locks, runs, images, gc),
  `exclusive.go` (preflight, `replace`: drain → snapshot → stop → start → verify →
  rollback / snapshot restore), `bluegreen.go`, `mirror.go` (bak), `status.go` (state
  derived from Docker + Caddy, `Reconcile`). Tests use `fake_test.go`: a fake Docker
  whose containers are real HTTP servers and whose images "migrate" a real SQLite file.
- `internal/docker` (REST over the socket; builds via the `docker build` CLI),
  `internal/caddy` (admin API, `BootConfig`), `internal/watchdog`, `internal/access`
  (Cloudflare Access JWT), `internal/web` (page + six operations, `templates/`).
- `deploy/` — systemd units for EndlexAPI and Caddy, `apps.example.yaml` (Octopus).

All state is derived from container/image **labels** (`endlexapi.*`, see
`internal/release/engine.go`) and Caddy `@id`s (`<app>-route`, `<app>-upstream`).
Image tags are `<app>:<UTC date>-<sha7>`; `<app>:candidate` marks a verified,
not-yet-live exclusive release.

## What this repo is

Personal services hosted on one workstation (WSL2, Ubuntu 24.04, systemd). The first
component is **EndlexAPI** (binary and systemd unit: `endlexapi`): a local deploy & rollback console for Octopus and
~5 other sites, all published through Cloudflare. One machine, one operator — not
Kubernetes and not an off-the-shelf tool (both rejected deliberately; see the design doc).

Architecture: `docs/architecture.md` — the system as built (context diagram, components,
state model, release flows, the app contract, security model, failure modes). No secrets
in it or anywhere in the repo: identifiers and credentials live only on the host.

Operations: `docs/operations.md` is the runbook. It covers what is installed where, what keeps
each piece alive across crashes and reboots, the console (api.endlex.ai, behind Cloudflare
Access), upgrades and recovery. Update it in the same commit as any change to the setup.

Design: `docs/design.md`. Its "Current state" section records what was deployed before the
migration. Check the live system rather than assuming. Since 2026-11-28, Octopus runs as the
`octopus` container with its data in `~/.octopus-dev/`. Since 2026-12-06, `octopus` and
`octopus-staging` build from GitHub (`git@github.com:archeryue/Octopus.git`, `main` by
default), not from a local checkout: only pushed commits can be deployed. The Octopus side of the contract is its
`docs/plans/deploy-pipeline.md`.

## Architecture (from the design)

- `Cloudflare → cloudflared (wildcard *.endlex.ai) → Caddy 127.0.0.1 (HTTP only) → app
  containers`. `api.endlex.ai` goes straight from cloudflared to EndlexAPI, bypassing
  Caddy, behind Cloudflare Access.
- Host components under systemd: cloudflared, Caddy, EndlexAPI, Docker. Every app runs in
  Docker; data lives in host bind mounts at the same paths, never in images.
- Two per-app modes: `bluegreen` (two live slots, switched by `PATCH /id/<app>-upstream/dial`
  on the Caddy admin API) and `exclusive` (single process: preflight on a DB snapshot, then
  stop old → start new; rollback = start the previous image). **Octopus is `exclusive`** —
  two Octopus processes on one database are unsafe (startup sweeps, duplicate scheduler).
- API is exactly six operations: `GET /apps`, `GET /apps/{name}/versions`,
  `POST /apps/{name}/deploy|switch|rollback`, `GET /apps/{name}/logs`. Treat additions as
  scope creep unless asked.

## Hard constraints

- **No database of its own. Derive state:** bluegreen slot = live Caddy config; exclusive
  version = running container's image tag; rollback candidates = `docker images`.
- **Caddy: JSON config only (Caddyfile cannot express `@id`), always `--resume`,
  `trusted_proxies` 127.0.0.1/32** (otherwise `X-Forwarded-Proto` is rewritten and Octopus
  OAuth callbacks break). Writes use `If-Match`. These were tested, see the doc's table.
- **Go, single static binary, two dependencies** (`yaml.v3`, `modernc.org/sqlite` — no cgo).
  Docker and Caddy are plain `net/http` REST clients; `html/template` + `embed` for the UI.
  No JS build pipeline; htmx if interactivity is needed.
- **Loopback only.** Verify `Cf-Access-Jwt-Assertion`; no login page or session code.
- **EndlexAPI never deploys EndlexAPI, Caddy, cloudflared or the shared Postgres.**
- SQLite: snapshot via backup API / `VACUUM INTO`, never `cp`; never on `/mnt/*` (drvfs).
- Rollback doesn't undo data changes: migrations must be backward compatible.
