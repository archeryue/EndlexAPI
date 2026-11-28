# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Status

Design stage only — there is no code, build, or test setup yet. The design lives in
`docs/design.md`; read it before implementing anything. When code is added, update
this file with the real build/test commands.

## What this repo is

Personal services hosted on one workstation (WSL2, Ubuntu 24.04, systemd). The first
component is **EndlexAPI** (binary and systemd unit: `endlexapi`): a local deploy & rollback console for Octopus and
~5 other sites, all published through Cloudflare. One machine, one operator — not
Kubernetes and not an off-the-shelf tool (both rejected deliberately; see the design doc).

The design doc's "Current state" section records what is actually deployed today (bare
systemd units, not Docker yet). Check the live system rather than assuming — the Octopus
code is at `~/octopus-user-1.0` (live install, data in `~/.octopus-dev/`).

## Architecture (from the design)

- `Cloudflare → cloudflared (wildcard *.endlex.ai) → Caddy 127.0.0.1 (HTTP only) → app
  containers`. `station.endlex.ai` goes straight from cloudflared to EndlexAPI, bypassing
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
- **Go, single static binary.** Docker SDK, plain `net/http` for Caddy, `modernc.org/sqlite`
  (no cgo) for snapshots, `yaml.v3`, `html/template` + `embed`. No JS build pipeline; htmx
  if interactivity is needed.
- **Loopback only.** Verify `Cf-Access-Jwt-Assertion`; no login page or session code.
- **EndlexAPI never deploys EndlexAPI, Caddy, cloudflared or the shared Postgres.**
- SQLite: snapshot via backup API / `VACUUM INTO`, never `cp`; never on `/mnt/*` (drvfs).
- Rollback doesn't undo data changes: migrations must be backward compatible.
