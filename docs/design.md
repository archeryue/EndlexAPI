# EndlexAPI — a local deploy & rollback console

Design notes. First draft 2026-11-27; revised the same day after reading the Octopus code and
the live deployment, and after testing the Caddy mechanics against a real Caddy (v2.11.9).

**What it is:** a small service that runs on my workstation and manages the handful of
web services hosted there — Octopus and ~5 other sites, all published to the internet
through Cloudflare. It publishes new versions, keeps them running, and rolls them back
when a release goes wrong.

---

## Requirements

1. **Release pipeline for Octopus, driven from a page that is not Octopus.**
   Octopus must be able to deploy itself, so the control surface cannot live inside it.
2. **Always-on** for Octopus and the other sites.
3. **One-click rollback, with the previous version kept ready.** Blue-green where the app
   allows it (see [Release modes](#release-modes) for why Octopus does not).
4. ~5 sites on one machine, all with the same needs.
5. **Every site is reached through Cloudflare.** The domains live there; there is no other
   way in.

## Non-goals

- Multi-node scheduling
- Multi-tenancy, untrusted workloads
- Serving anyone but me

---

## Current state (2026-11-27)

> **Historical.** This is what was running before the migration. For what runs today,
> and how to keep it running, see **[`operations.md`](operations.md)**. As of
> 2026-11-28, Octopus (`octo.endlex.ai`) is a Docker container released by EndlexAPI,
> Caddy and EndlexAPI are system units, `api.endlex.ai` is up behind Cloudflare Access,
> `octopus-next.service` and the old bak install (`octopus.service`) are disabled,
> `bak.endlex.ai` is EndlexAPI's mirror of Octopus, and EndlexWDB (`train.endlex.ai`) is
> the `endlexwdb` container (`endlex.service` is disabled, kept as an escape hatch). Done so far: migration steps 1–6 below,
> except the second cloudflared connector and moving the `*.endlex.ai` ingress onto Caddy.
> The old install's data (`~/Octopus`, `~/octopus.db`, `~/.octopus/`) is left in place.

What was actually running, so the migration starts from facts rather than assumptions.

| Unit | What | Port | Code | Data |
| --- | --- | --- | --- | --- |
| `octopus-next.service` | Octopus, `user-1.0` build — **`octo.endlex.ai`**, the daily driver | 8090 | `~/octopus-user-1.0` (git worktree, `main`) | `~/.octopus-dev/` |
| `octopus.service` | Octopus, old `main` build — `bak.endlex.ai` | 8080 | `~/Octopus` (detached HEAD) | `~/octopus.db`, `~/.octopus/` |
| `endlex.service` | Endlex telemetry + checkpoint server — `train.endlex.ai` | 8081 | `~/Endlex` (see below) | |
| `cloudflared.service` | tunnel `octopus`, per-hostname ingress in `~/.cloudflared/config.yml` | | | |
| docker `subtitle-pg` | `postgres:16` | `0.0.0.0:5432` | | |

- Everything is a bare systemd unit running a Python venv. Nothing but `subtitle-pg` is in
  Docker yet.
- `octo` and `bak` are **two separate installs with separate data**, not two versions of
  one. Switching to `bak` is not a rollback.
- Host: WSL2 (Ubuntu 24.04, systemd enabled). WSL2 auto-start and power-on auto-boot of
  the host are already in place.

**Known problems in the current deployment:**

- `endlex.service` will fail on its next restart: its `WorkingDirectory` and `ExecStart`
  point at `~/Endlex`, which no longer exists (it is `~/EndlexWDB` now), and the venv's
  shebangs hard-code `/home/start-up/Endlex/.venv/bin/python3`. The running process
  survives only because it started before the rename.
- `octopus-next.service`'s `Description` and the comments in `~/.octopus-dev/serve.env`
  still say `bak.endlex.ai`; it serves `octo.endlex.ai`.
- `cloudflared` exits with status 11 every few days around 02:37 (Nov 13, 18, 24);
  systemd restarts it within 5 s.
- `subtitle-pg` listens on all interfaces; it should be `127.0.0.1`.

---

## Decision: no Kubernetes

K3s was considered and rejected.

| Requirement | Docker + Caddy | K3s |
| --- | --- | --- |
| Web release UI | hand-written | hand-written (same work either way) |
| Always-on | restart policy + EndlexAPI watchdog | `restartPolicy` + probes |
| **Blue-green** | **one PATCH to the Caddy admin API** | **not native** — needs Argo Rollouts, or flipping a Service selector by hand |
| Rollback | old slot / old image still there | `rollout undo`, but that is a rolling update, not blue-green |
| 5 sites | 5 containers | 5 × (Deployment + Service + Ingress) |
| Memory floor | ~0 | **~1.4 GB** for a single-node server |

Kubernetes solves *many machines, many teams, many services*. This is **one machine, one
person, five sites**. What would remain is the convenience of the Kubernetes API, bought at
1.4 GB and a great deal of YAML.

**This is separate from Viking.** Viking is designed on K3s + Argo, and that stands: it is
multi-tenant, sandboxes every run, and executes untrusted code. **A workstation's hosting
layer should be boring.** K3s for Viking development belongs in a VM or on another box.

**What would change the decision:** more than one machine; dozens of sites or more than one
operator; running other people's code here.

## Decision: custom, not an off-the-shelf tool

Kamal 2 is the closest existing tool (zero-downtime proxy, `kamal rollback`), but it is a
CLI with no page, and its previous container is stopped rather than kept warm. Coolify and
Dokploy bring a page but also their own database and platform. EndlexAPI is written by hand
so every detail stays under my control and can be changed at any time.

---

## Architecture

```
Internet
   │
Cloudflare  (DNS · TLS · Access)
   │  tunnel
cloudflared ─────────────── api.endlex.ai ──▶ EndlexAPI   127.0.0.1:8099
   │  *.endlex.ai                                   │ Docker socket · Caddy admin API
   ▼                                                ▼
Caddy  127.0.0.1:8088  (HTTP only, host routing)   docker
   ├── octo.endlex.ai  ──▶ octopus          127.0.0.1:8090   (exclusive)
   ├── bak.endlex.ai   ──▶ octopus-mirror   127.0.0.1:8080   (previous version, data copy, passive)
   ├── train.endlex.ai ──▶ endlex           127.0.0.1:8081
   └── a.endlex.ai     ──▶ site-a-blue :8010 / site-a-green :8011   (bluegreen)
                                     shared infra: postgres (docker, 127.0.0.1:5432)

host systemd: cloudflared · caddy · endlexapi · docker
```

Ports above are proposals. Four host components, all under systemd, none of them
deployed by EndlexAPI: **cloudflared, Caddy, EndlexAPI, Docker.** Every app runs in Docker.

---

## Edge: Cloudflare

Cloudflare is configured once and then left alone. Adding a site or switching a version
happens entirely on this machine.

### Wildcard ingress, wildcard DNS

```yaml
# ~/.cloudflared/config.yml
ingress:
  - hostname: api.endlex.ai      # the console — straight to EndlexAPI, bypassing Caddy
    service: http://127.0.0.1:8099
  - hostname: "*.endlex.ai"          # every site — Caddy routes by Host
    service: http://127.0.0.1:8088
  - service: http_status:404
```

Plus one proxied DNS record, `*.endlex.ai` → the tunnel.

- A new site is one entry in `apps.yaml`; EndlexAPI adds the Caddy route. Cloudflare is not
  touched, so **EndlexAPI holds no Cloudflare credentials** and has no dependency on its API.
- Editing a locally-managed cloudflared config needs a cloudflared restart, which drops
  every site at once. The wildcard means that almost never happens.
- **The console bypasses Caddy** so it stays reachable when Caddy is the thing that needs
  fixing.
- **Unknown hostnames:** Caddy answers 404 (a catch-all route), keeping the intent of the
  current config — 404 where nothing is served, not 502.
- **Certificate depth:** Cloudflare's Universal SSL covers `endlex.ai` and `*.endlex.ai`
  only. Sites use one-level names (`x.endlex.ai`), never `a.b.endlex.ai`.

### Two connectors

cloudflared is a single point of failure for every site. Run **two cloudflared replicas
for the same tunnel** (two systemd units); Cloudflare balances across connectors, so a
crash or restart of one does not take the sites down. Cheap, given the crashes above.

### Constraints every site must respect

| Cloudflare behaviour | Rule for apps |
| --- | --- |
| ~100 s without a response → **524** | long operations stream (WebSocket / SSE, bytes keep flowing) or become async jobs |
| request body limit **100 MB** (Free plan) | uploads stay under it, or are chunked |
| HTML is not cached by default; hashed assets are | **no "cache everything" rules** — otherwise a release or rollback serves stale pages and needs a purge |
| the origin connection comes from `127.0.0.1` | real client IP is `CF-Connecting-IP`; scheme is `X-Forwarded-Proto` (see Caddy) |

---

## Local routing: Caddy

### Why Caddy at all

1. **Runtime config API.** `localhost:2019`; an `@id`-tagged object is changed with one
   `PATCH /id/<name>` — atomic, graceful, no reload. nginx would need a template, a file on
   disk and a reload step.
2. **Per-site switching** without restarting cloudflared.
3. Traefik was rejected: its routing follows container labels, so switching traffic means
   relabelling and waiting for rediscovery — automatic discovery is a defect when the
   point is controlling exactly when traffic moves.

Caddy does **no TLS** here: Cloudflare terminates it and the tunnel delivers plain HTTP to
loopback.

### Tested behaviour (Caddy v2.11.9)

| Test | Result |
| --- | --- |
| `@id` in a Caddyfile | **not possible** — `caddy adapt` emits no `@id` |
| JSON config with `@id`, `PATCH /id/octopus-upstream/dial` | 200; the next request goes to the new upstream |
| a 4 s request in flight during the PATCH | completes on the old upstream, not dropped |
| autosave after a PATCH | `autosave.json` holds the new dial immediately |
| restart with `--resume` | keeps the switched upstream |
| restart **without** `--resume` | **reverts** to the boot config |
| config write with a stale `If-Match` ETag | 412, write rejected |
| PATCH an unknown `@id` | 404 |
| routes added at runtime, then restart with `--resume` | routes still there |
| `X-Forwarded-Proto: https` from cloudflared, default config | **rewritten to `http`** |
| same, with `trusted_proxies` = `127.0.0.1/32` | preserved as `https` |

### Rules that follow

1. **No Caddyfile.** Caddy boots from a minimal JSON config — admin endpoint, one server on
   `127.0.0.1:8088`, `trusted_proxies`, a catch-all 404 route — and always runs as
   ```
   caddy run --config /etc/caddy/boot.json --resume
   ```
   with `XDG_CONFIG_HOME` set explicitly in the unit, so `autosave.json` has a known path.
2. **EndlexAPI writes the routes** through the admin API: `<app>-route` and
   `<app>-upstream`. Switching a `bluegreen` app is one field:
   `PATCH /id/<app>-upstream/dial`.
3. **`trusted_proxies` is mandatory.** Without it Caddy rewrites `X-Forwarded-Proto`, and
   Octopus builds its OAuth redirect URI from that header
   (`server/routers/connectors.py:91`) — connector sign-in would get an `http://` callback.
   Also set `client_ip_headers` to `CF-Connecting-IP` so logs show real clients.
4. **Reconcile on EndlexAPI start.** Read `/config/`; an existing route is left alone; a
   missing one (autosave lost) is recreated pointing at a running, healthy slot and flagged
   in the UI as *rebuilt — confirm*.
5. **No lost updates.** One lock per app inside EndlexAPI; every config write carries
   `If-Match`; a 412 means re-read and retry.
6. **Nobody runs `caddy reload` or edits the boot config to change routes.** All route
   changes go through EndlexAPI.

---

## Runtime: Docker for every app

- **An image tag is a release.** `docker images` is the rollback list; rolling back is
  running an older tag.
- **One driver in EndlexAPI** for logs, restarts, health and limits.
- **Dependencies live in the image**, not in host paths — no more venvs broken by a
  directory rename.

Docker does **not** lift the single-process constraint of Octopus (next section): that
lives in the application, not in the runtime.

### Octopus in Docker

Octopus-side work, required before it can be managed here. The Octopus repo's
`docs/plans/deploy-pipeline.md` is the authoritative list; summary:

1. **The image is a full agent toolchain.** Agents run `claude` and `codex`, write code in
   sandboxes and run shell commands; inside a container they can use only what the image
   contains. From the 1,116 recorded background tasks (a lower bound): Python/uv/pytest,
   node/npm/bun, git, gh, curl, **gcloud** (its sign-in in `~/.config/gcloud` is mounted
   too) and **Playwright browsers**. This is the main cost. The upside is that agents no
   longer act on the host directly.
2. **Same paths inside and out.** The database stores absolute paths
   (`sessions.working_dir`, `bg_tasks.working_dir`, `applications.app_dir`,
   `users.extra_roots`), and `serve.env` does too. All live ones are under
   `/home/start-up/.octopus-dev/` (checked 2026-11-27; the `bg_tasks` rows pointing
   elsewhere are history from before 2026-09-29). Mount that directory at the same path and
   nothing needs rewriting.
3. **Run as UID 1000**, so files written in the container stay owned by me on the host.
4. **CLI sign-in state is mounted, not baked:** `~/.claude` and `~/.claude.json` (Octopus
   does not override `CLAUDE_CONFIG_DIR`); Codex uses `~/.octopus-dev/codex-serve`, already
   inside the data directory.
5. **Works unchanged:** in-process MCP calls back to `127.0.0.1:{port}` (loopback inside
   the container); application backends are child processes of Octopus and run in the
   container with it.
6. **Passive mode, drain, a real health check** — see the release flow and
   [Health](#health). Today `/health` returns `{"status":"ok"}` unconditionally.
7. **Exits cleanly under `docker stop`:** `init: true` (it spawns many subprocesses; PID 1
   must reap them), `stop_grace_period: 30s`.
8. **The Docker socket is never mounted into the Octopus container** — that would hand
   agents root on the host. Nor can the container reach EndlexAPI, which listens on the
   host's loopback.

```yaml
# sketch
services:
  octopus:
    image: octopus:2026-11-28-a1b2c3d
    user: "1000:1000"
    env_file: /home/start-up/.octopus-dev/serve.env
    volumes:
      - /home/start-up/.octopus-dev:/home/start-up/.octopus-dev
      - /home/start-up/.claude:/home/start-up/.claude
      - /home/start-up/.claude.json:/home/start-up/.claude.json
      - /home/start-up/.config/gcloud:/home/start-up/.config/gcloud
    ports:
      - "127.0.0.1:8090:8090"
    init: true
    stop_grace_period: 30s
```

A read-only root filesystem (`read_only: true` + tmpfs on `/tmp`) would catch anything that
writes durable state outside the mounts — but also blocks agents' `pip install` /
`npm install` outside them. Decide after observing the container for a while.

---

## State model

$$\textbf{Derive state. Do not store it.}$$

EndlexAPI has **no database of its own.**

| Question | Source of truth |
| --- | --- |
| Which slot serves a `bluegreen` app? | Caddy's live config (persisted by `--resume`) |
| Which version runs an `exclusive` app? | the running container's image tag |
| What can I roll back to? | `docker images` for `<app>:*` |
| Is it healthy? | `docker inspect` + the app's health endpoint |
| Is it reachable from outside? | a probe through the public hostname |

Identity is encoded in names:

```
container   octopus · site-a-blue / site-a-green
image tag   octopus:2026-11-28-a1b2c3d
```

### Application data

**Nothing durable goes into an image.** Images are read-only and the container's writable
layer is deleted with the container — which is exactly what every release and rollback
does.

- **Bind mounts of host directories, not named volumes.** Stored paths stay valid, and
  EndlexAPI and I can reach the files directly (named volumes live under
  `/var/lib/docker/volumes/`, root-only).
- **Mount whole directories**, never a lone `.db` file — SQLite's `-wal` and `-shm` must sit
  beside it.
- **Only on the Linux filesystem** (under `~`), **never `/mnt/c` or `/mnt/d`**: SQLite
  locking is not reliable on drvfs.
- **Never `cp` a live database.** Snapshots use the SQLite backup API or `VACUUM INTO`.
- Secrets such as Octopus's `master.key` (it encrypts every stored credential) stay in the
  mounted data directory — never in an image, never in git.

For Octopus the whole of its state is `~/.octopus-dev/`: the main and metrics databases,
`users/` (~2.8 GB), `applications/`, `sandbox/`, `agents/`, `master.key`, `codex-serve/`.

### Database choice

- **Octopus stays on SQLite.** Its single-writer limit costs nothing because Octopus is
  single-process by design. ~225 MB and ~100 k messages is far from any limit. Snapshots
  are seconds and preflight runs on a plain file copy. Moving to Postgres would mean
  rewriting `server/db/*` (hand-written SQL and migrations) for multi-writer concurrency
  Octopus cannot use.
- **Other apps choose per app.** Anything that wants Postgres uses **one shared Postgres**
  (Docker, `127.0.0.1` only, on an `endlexapi` Docker network), with a database and a role per
  app. It is infrastructure: long-running, never blue-greened, not released by EndlexAPI.

### Snapshots

Pre-switch snapshots live outside every app's data directory, so apps never see them and
they are not backed up twice:

```
~/.endlexapi/snapshots/<app>/<timestamp>-<from-tag>.db
```

EndlexAPI keeps the last N per app.

---

## Release modes

### Why Octopus cannot be blue-green

Two Octopus processes on one database are unsafe. From `server/main.py` (lifespan) and the
managers, a second process starting against the live database:

- marks every running background task `interrupted` (`bg_task_manager.start()`) — tasks
  the first process is still running;
- does the same to running research jobs (`research_manager.recover_interrupted()`);
- loads every schedule into its own APScheduler (`ScheduleRunner.initialize()`), so every
  schedule fires **twice**;
- migrates the database (`db.initialize()`) under a process still using it.

Sessions, held CLI processes and WebSocket subscribers exist only in a process's memory,
so in-flight work cannot be handed over either. A warm standby would need Octopus to block
its startup on a lock — saving only the ~3 s startup and still unable to take over
in-flight turns. Not worth it.

### The two modes

| | `bluegreen` | `exclusive` |
| --- | --- | --- |
| for | apps safe to run twice side by side (stateless, or Postgres-backed with compatible schema) | single-process apps — **Octopus** |
| live processes | two: live + previous | one |
| switch | `PATCH` Caddy — instant, no dropped requests | stop old, start new — **~3 s outage**; in-flight agent turns are interrupted, as on any restart today |
| verification before traffic | health check of the idle slot against live data | **preflight** against a snapshot of the live data |
| "previous version kept" | still running in the other slot | its image, ready to start |
| rollback | `PATCH` back — instant | stop, start previous image — ~3 s |

(~3 s: systemd start to "Application startup complete" at boot on 2026-11-27 was
10:33:07 → 10:33:10. Shutdown adds whatever in-flight turns need to drain.)

### `bluegreen` release flow

```
1.  build <app>:<date>-<sha>
2.  start it in the idle slot
3.  health check (the app's health endpoint), retry until timeout
4.  fail  -> remove the container, report; production untouched
5.  pass  -> switch (manual, or automatic by policy): PATCH Caddy
6.  the old slot keeps running        <- the warm previous version
7.  it is replaced by the next release
```

While step 2–4 run, the idle slot no longer holds the previous version; if the candidate
fails, rollback for that window is "re-run the old tag" (~30 s). Production is never
affected.

### `exclusive` release flow (Octopus)

```
1.  build <app>:<date>-<sha>          the app's test gates run inside the build;
                                      a failing gate produces no image
2.  preflight
      snapshot the live DBs (backup API) into a scratch dir
      run the new image against the scratch copy (mounted at the live path inside the
        container), on a spare port, in passive mode
      wait for health, check its sha, run smoke checks
      fail -> discard scratch, report; production untouched
3.  drain                             ask the app to stop starting work; wait until its
                                      activity is zero (default timeout 10 min ->
                                      leave drain, fail; production untouched)
4.  snapshot the live DBs into ~/.endlexapi/snapshots/<app>/
5.  stop the old container; wait until it has exited  (hard guard: never two at once)
6.  start the new image against the live data
7.  verify: health 200 with the target sha within 60 s, then healthy for 30 s,
            and reachable through the public hostname
      pass -> done; refresh the mirror (if configured) with the outgoing image and the
              step-4 snapshot
      fail -> stop it, start the previous image, verify that, report
```

Steps 3–4 come right before the stop so the snapshot is as fresh as possible and no work is
in flight when the process goes away. With drain, the ~3 s outage interrupts nothing.

**Drain is an app-side contract too:** `GET /api/admin/activity` (running turns, background
tasks, research jobs, delegations, schedules due soon) and `POST /api/admin/drain`
(`{"on": true}` → new work answers 503 and the UI shows an *updating* banner; in memory
only, so a restart clears it). EndlexAPI authenticates with a dedicated **deploy token**
read from a file, valid only on `/api/admin/*` — not the owner's password or session.
Requests from a container arrive from the Docker bridge, not `127.0.0.1`, so source address
is no authentication.

**Preflight runs in passive mode, an app-side contract.** A preflight container runs with real
credentials (`master.key` decrypts the stored connector tokens). Without a guard it would
fire the 7 enabled schedules, run agents and send real email. Octopus must honour a flag
(`OCTOPUS_PASSIVE=1`, shared with the mirror below) that disables the scheduler, background-task delivery,
notifiers and anything else that acts on the outside world, while still running
migrations and serving the API. This is the same idea as
`scripts/rehearse-upgrade.py`, which already rehearses the accounts upgrade on a snapshot.

Preflight only needs the databases plus whatever directories the smoke checks touch — not
the 2.8 GB `users/` tree.

### The mirror: `bak.endlex.ai`

`bak.endlex.ai` stays, as a **passive mirror**: the previous stable Octopus version, running
on a copy of production data. It is for looking at — old behaviour, data as the previous
version saw it — not a second live site. Rollback of the live site is the `rollback`
operation on `octo.endlex.ai`, never a move to `bak`.

Data cannot be literally shared: that is two Octopus processes on one database, which the
section above rules out. So:

- **Version:** the image that was live before the current one. After a release passes its
  post-start check, EndlexAPI recreates the mirror container from the outgoing tag. If the
  live site is later rolled back, the mirror is left as it is.
- **Data:** a copy in `~/.endlexapi/mirror/octopus/data/`, **mounted inside the container at
  `/home/start-up/.octopus-dev`**. Every absolute path stored in the database resolves,
  and none of them can reach the live sandboxes or workspaces. `serve.env` works unchanged.
- **Refresh at release:** the mirror gets the **pre-switch snapshot** (release step 4) — the
  last data the outgoing version wrote, in the schema it understands. The other directories
  (`users/`, `applications/`, `sandbox/`, `agents/`, `master.key`) are synced with
  `rsync --delete`; after the first copy (~3 GB) that is incremental.
- **Nightly refresh,** optional, from a fresh live snapshot — **only if the snapshot's
  `schema_migrations` rows equal the mirror's**. A live migration the mirror's version
  has never seen means no refresh until the next release.
- **Writes are discarded.** Anything done in the mirror is overwritten at the next refresh.
- **Passive mode** (`OCTOPUS_PASSIVE=1`, the same app-side contract as preflight — one flag
  for both): no scheduler, no background-task delivery, no notifiers, nothing that acts on
  the outside world. Octopus shows a banner — *mirror of `<tag>`, data as of `<time>`,
  changes are discarded* — so it is never mistaken for the live site.
- **No agent turns.** CLI sign-in state is **not** mounted: no `~/.claude`, and an empty
  Codex home. `serve.env` already explains why: a token refresh in a second install lets
  the provider rotate the token the live install depends on. With no credentials a turn
  fails cleanly. Stored connector secrets still decrypt (`master.key` is copied), which is
  why passive mode must block outbound actions.
- **State is derived, as everywhere:** mirror version = the container's image tag; data
  age = a `endlexapi.snapshot=<timestamp>` label set when the container is created.
- Routed like any site: `bak.endlex.ai` → Caddy → `127.0.0.1:8080`.

---

## Health

### App contract

Every app implements one health endpoint (path configurable, e.g. Octopus's `/health`):

- **200 only when it can actually serve:** the database answers, migrations are done. Not
  a constant.
- **A JSON body with at least `sha`** — the git SHA the image was built from (passed as the
  `GIT_SHA` build argument), so EndlexAPI can confirm the new version, not a lingering old
  process, is answering. The build also passes `RELEASE` (the tag, `<date>-<sha7>`) for the
  app to report as `release`. `passive` is checked when present: a preflight or mirror
  instance that does not report `true` is warned about. Anything else (`schema`,
  `started_at`) is for a person to read — the schema decisions (mirror's nightly refresh,
  restoring a snapshot on rollback) fingerprint the database file itself, never a field
  the app reports.

### What EndlexAPI does with it

1. **Release:** poll health until timeout before any traffic moves (bluegreen) or as
   the preflight and post-start gate (exclusive).
2. **Watchdog:** every 10–30 s per app over loopback. Docker's restart policy only acts
   when a process **exits**; a hung, alive, unhealthy container is left alone by plain
   Docker. After N consecutive failures EndlexAPI restarts the container and records it;
   repeated restarts within a window stop and alert instead of looping. Paused during a
   release of that app.
3. **External probe:** the same check through the public hostname, so a dead tunnel or a
   Cloudflare-side problem is visible — loopback checks would never see the cloudflared
   crashes above.

---

## Configuration

```yaml
# apps.yaml
apps:
  - name: octopus
    mode: exclusive
    host: octo.endlex.ai
    port: 8090
    health: /health
    drain: { token_file: /home/start-up/.endlexapi/secrets/octopus-deploy-token, timeout: 10m }
    sqlite:                                   # snapshotted before every switch
      - /home/start-up/.octopus-dev/octopus.db
      - /home/start-up/.octopus-dev/octopus-metrics.db
    passive_env: { OCTOPUS_PASSIVE: "1" }    # preflight and mirror
    compose: ./octopus/docker-compose.yml
    mirror:
      host: bak.endlex.ai
      port: 8080
      data: /home/start-up/.endlexapi/mirror/octopus/data   # mounted at /home/start-up/.octopus-dev
      nightly_refresh: true                              # only when schema_migrations match

  - name: site-a
    mode: bluegreen
    host: a.endlex.ai
    ports: [8010, 8011]
    health: /healthz                          # any path; see Health
```

Multi-container apps are driven through `docker compose -p <app>[-<slot>] up -d`;
single-container apps go straight to the Docker API. Shared infrastructure (Postgres) is
never part of an app's compose project.

---

## EndlexAPI API

```
GET  /apps                      list · current version · health · external reachability
GET  /apps/{name}/versions      image tags available to roll back to
POST /apps/{name}/deploy        {git_ref} -> build, verify (health check / preflight)
POST /apps/{name}/switch        move traffic / replace the running version
POST /apps/{name}/rollback      back to the previous version
GET  /apps/{name}/logs          docker logs --tail
```

Six operations. Anything beyond them is scope creep: this tool exists to work when other
things do not, and every added dependency raises the chance that it is the thing that broke.

---

## Implementation

**Go.** A single static binary with no runtime dependencies. Binary and systemd unit: `endlexapi`.

| Concern | Choice |
| --- | --- |
| Docker | the Engine REST API with plain `net/http` over `/var/run/docker.sock`, API version pinned (`v1.44`, the oldest Docker 29 accepts). A dozen calls do not justify the official SDK's dependency tree; the binary depends on two modules |
| Image builds | the `docker build` CLI with the `git archive` tar on stdin, so builds get BuildKit (the API's classic builder lacks it) |
| Caddy | plain `net/http` against `localhost:2019` — it is a REST API |
| SQLite snapshots | `modernc.org/sqlite` (pure Go, no cgo — keeps the binary static), `VACUUM INTO` |
| Source | one bare mirror per app (`git clone --mirror`), exported with `git archive` — no working tree |
| Access | Cloudflare Access JWTs verified with the standard library (RS256 against the team's published keys) |
| Config | `gopkg.in/yaml.v3` |
| **Web UI** | `html/template` + `embed`, compiled into the binary |
| Process | systemd unit, `Restart=always` |

### The UI is embedded, not a separate frontend

A React or Next frontend would give this tool **its own build pipeline** — npm, a bundler,
a node toolchain — which is precisely the bootstrap irony the design exists to avoid. The
break-glass console must not be the most fragile thing on the box. Server-rendered
templates compiled in with `embed` mean deploying EndlexAPI is copying one file, with no
build step that can fail independently and nothing to serve separately. If the interface
later needs to feel live, reach for **htmx** before a framework.

---

## Security

$$\textbf{Bind to 127.0.0.1. Reach it through Cloudflare Access.}$$

EndlexAPI can redeploy and restart everything on the box. It talks to the Docker socket, so
it runs as root or in the `docker` group — effectively root either way.

- **Listens on loopback only.** The only ways in are cloudflared (`api.endlex.ai`) and
  an SSH tunnel.
- **`api.endlex.ai` sits behind a Cloudflare Access policy** allowing only my identity.
  EndlexAPI also verifies the `Cf-Access-Jwt-Assertion` header against the team's Access
  keys, so a misconfigured Access policy fails closed instead of open.
- **SSH tunnel is the fallback** for when Cloudflare itself is the problem.
- No login page, no session handling, no passwords in EndlexAPI.

---

## Bootstrap discipline

$$\textbf{EndlexAPI does not deploy EndlexAPI.}$$

It is updated by a Makefile or `systemctl restart`, by hand. Otherwise the bootstrap
problem moves up one level, onto the component that is supposed to be the last line of
defence. **The same applies to Caddy, cloudflared and the shared Postgres.** Their
configuration changes rarely and by hand; EndlexAPI only drives Caddy's routes through its
API.

### Rollback of code is not rollback of state

Swapping the image back does not undo what the bad version wrote. Migrations must be
**backward compatible** — expand/contract: add first, remove only once the new version has
proven itself. **Never ship a schema the previous version cannot read.** In `bluegreen`
mode both versions use the same data at the same time, so this is a hard requirement there.

For SQLite apps the pre-switch snapshot is a last resort, because restoring it loses
everything written since the switch:

- **Automatic** only inside a release's own verify window, and only when the schema
  fingerprint changed **and** the previous version fails to come up on the new schema.
  The snapshot is then a minute or two old.
- **Otherwise manual:** a later rollback restores the database only on explicit request,
  and EndlexAPI shows exactly which window of writes would be lost before asking.

---

## Migration from the current state

1. Fix `endlex.service` (paths after the rename, rebuilt venv) — independent of the rest.
2. Install Caddy with the JSON boot config and `--resume`; point the `*.endlex.ai` ingress
   and DNS at it; keep explicit cloudflared rules until each host is proven through Caddy.
   Add the second cloudflared connector.
3. Build EndlexAPI: Caddy routes, watchdog, external probe, the six operations.
4. Octopus-side (its `docs/plans/deploy-pipeline.md`): `uv.lock`, Dockerfile with gates
   and the agent toolchain, `/health` that checks the database and reports the sha,
   passive mode (`OCTOPUS_PASSIVE=1`) with its banner, drain endpoints with a deploy
   token, interrupted turns closed out after a restart.
5. Move Octopus (`octo.endlex.ai`, `~/.octopus-dev`) into Docker under EndlexAPI,
   `exclusive` mode.
6. Retire the old `bak` install (`octopus.service`, `~/Octopus`, `~/octopus.db`,
   `~/.octopus/`): archive its data, then let the first release under EndlexAPI create the
   mirror on `bak.endlex.ai`.
7. Move Endlex and the remaining sites into Docker; pick `bluegreen` or `exclusive` per app.
8. Rebind `subtitle-pg` to `127.0.0.1`, or fold it into the shared Postgres.

---

## Open questions

- ~~Is the ~3 s outage per Octopus release acceptable?~~ **Yes** (decided 2026-11-27),
  including interrupted in-flight agent turns. No startup-lock standby.
- ~~What happens to `bak.endlex.ai`?~~ **Kept as a passive mirror** (decided 2026-11-27):
  the previous stable version on a refreshed copy of production data. See
  [The mirror](#the-mirror-bakendlexai).
- Where do images get built — here, or in CI and pulled? Building locally is simpler and
  avoids registry credentials, but ties releases to the workstation being up.
- ~~The console hostname~~ **`api.endlex.ai`** (decided 2026-11-27).
- Automatic switch after a passing check, or always manual?
- How many old image tags and snapshots to keep before pruning.
- Read-only root filesystem for app containers: enforce, or observe first.
