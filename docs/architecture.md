# Architecture

How the pieces fit together, as built and running (2026-11-28). It has three
companions:
- [`design.md`](design.md) — why each choice was made, and the alternatives that were rejected;
- [`operations.md`](operations.md) — the runbook: commands, recovery, upgrades;
- Octopus's `docs/plans/deploy-pipeline.md` — the app side of the contract.

> **No secrets in this file, or anywhere in this repo.** Keys, tokens, the Access
> application's identifiers, tunnel credentials and passwords live only on the host, in
> the files named below, with mode 600 where they are secrets. A value in this document
> is either a placeholder or not sensitive: a hostname, a port, a path.

---

## 1. What this system is

One workstation (WSL2, Ubuntu 24.04, systemd) hosts a handful of web services under
`*.endlex.ai`. The main one is **Octopus**, an AI agent workspace. One operator runs
it. **EndlexAPI** is the small control plane:
- it builds each app from git, into an image;
- it checks a release against a copy of the real data before anything changes;
- it switches traffic or processes;
- it rolls back;
- it keeps everything alive.

It deliberately avoids two things:
- no Kubernetes, no off-the-shelf PaaS: one box, one operator (`design.md`);
- no database of its own: every fact it shows comes from Docker, Caddy or the filesystem.

---

## 2. System context

```
                         Internet (browsers, agents' callbacks)
                                      │
                                      ▼
┌───────────────────────────────── Cloudflare ─────────────────────────────────┐
│  DNS *.endlex.ai (CNAME → tunnel)   TLS   Access (guards api.endlex.ai only)   │
└──────────────────────────────────────┬────────────────────────────────────────┘
                                       │ outbound-only tunnel (QUIC)
┌──────────────────────────────────────▼──────────── WSL2 host ─────────────────┐
│ cloudflared.service — hostname → localhost port (ingress from DeployEndlex)    │
│    │            │            │             │              │                    │
│  octo         bak          train          api      staging, bak-staging        │
│  :8090       :8080         :8081         :8099            :8088                │
│    │            │            │             │                │                  │
│    │            │            │             ▼                ▼                  │
│    │            │            │      endlexapi.service   caddy.service          │
│    │            │            │      (console, engine,   (routes by Host,       │
│    │            │            │       watchdog)           written by EndlexAPI) │
│    │            │            │        │      │            │        │           │
│    │            │            │  admin API   Docker API  :8190    :8180          │
│    │            │            │   (:2019)   (socket)       │        │           │
│    ▼            ▼            ▼                            ▼        ▼           │
│ [octopus]  [octopus-     [endlexwdb]                [octopus-   [octopus-      │
│ container   mirror]      container                   staging]    staging-      │
│ live,       passive,     metrics +                               mirror]       │
│ read-write  previous     checkpoints                                           │
│    │            │            │                           │          │          │
│    ▼            ▼            ▼                           ▼          ▼          │
│ ~/.octopus-dev  ~/.endlexapi/ ~/endlex-data       ~/.endlexapi/staging/…       │
│ (bind mount)    mirror/…      (bind mount)        ~/.endlexapi/mirror/…        │
└────────────────────────────────────────────────────────────────────────────────┘
```

**Routing today.** cloudflared sends `octo`, `bak`, `train` and `api` **straight to their
ports**. Only the staging hosts go through Caddy. The design puts every app host behind
Caddy, which gives blue/green switches without touching cloudflared. Octopus is
`exclusive` (one process on a fixed port), and so is EndlexWDB, so neither gains anything
from Caddy yet. Moving
the remaining hosts behind Caddy is open work (§10).

---

## 3. Components and who keeps them alive

| Component | Runs as | Started / restarted by | Role |
| --- | --- | --- | --- |
| `cloudflared.service` | systemd unit, host user | systemd, `Restart=always` | the only way in from the internet |
| `docker.service` | systemd | systemd | runs every app container |
| app containers | Docker | Docker, restart policy `unless-stopped` | the apps themselves |
| `caddy.service` | systemd unit, host user | systemd | local HTTP router for hosts that need switching |
| `endlexapi.service` | systemd unit, host user, `docker` group | systemd | console, release engine, watchdog |

These form layers, and each layer heals the one below it:
- systemd restarts the host daemons;
- Docker restarts a container whose process exits;
- EndlexAPI's watchdog restarts a container that is **running but not answering**,
  which Docker cannot see.

Nothing restarts a container that a person stopped on purpose.

**Bootstrap discipline.** EndlexAPI never deploys EndlexAPI, Caddy, cloudflared or a
shared database. Those change by hand, with `make install`, a checked binary download,
or `apply.sh` in the tunnel repo. Otherwise the last line of defence would depend on
itself.

---

## 4. EndlexAPI inside

A single static Go binary (`CGO_ENABLED=0`) with two dependencies: `yaml.v3` and
`modernc.org/sqlite`, which is pure Go. Docker and Caddy are plain `net/http` REST
clients. The UI is `html/template` + `embed`, with no JS build step.

```
cmd/endlexapi        serve | check | caddy-boot; refuses a non-loopback listen;
                     on SIGTERM waits for a running operation instead of abandoning it
internal/config      apps.yaml → typed config, defaults, validation
internal/source      git: a mirror clone per app, ref → sha
internal/docker      Docker Engine API over the unix socket; builds via `docker build`
internal/caddy       Caddy admin API: routes by @id, writes with If-Match; boot config
internal/health      /health probing: wait for a sha, hold stable, fail fast on exit
internal/sqlitesnap  SQLite snapshots via VACUUM INTO, schema fingerprints
internal/release     the engine: locks, runs, deploy / switch / rollback,
                     exclusive.go, bluegreen.go, mirror.go, status.go (Reconcile), gc
internal/watchdog    probes every running instance and every public host
internal/access      Cloudflare Access JWT verification (RS256, issuer + audience)
internal/web         the console page and the six operations
```

### State model: derived, never stored

| Fact | Where it is read from |
| --- | --- |
| which version is live (exclusive) | the running container's image tag |
| which slot is live (bluegreen) | Caddy's config: the dial address of `<app>-upstream` |
| what can be rolled back to | `docker images` with label `endlexapi.app=<app>` |
| the verified, not-yet-live release | the image tag `<app>:candidate` |
| a container's role | labels `endlexapi.role` (live / slot / preflight / mirror), `endlexapi.slot`, `endlexapi.previous`, `endlexapi.snapshot` |
| which commit an image is | labels `endlexapi.sha`, `endlexapi.ref`; tag `<app>:<UTC date>-<sha7>` |
| the history of operations | append-only run logs, `~/.endlexapi/runs/<app>/` |

When EndlexAPI starts, `Reconcile` re-creates any Caddy route that should exist and
doesn't. A crash of EndlexAPI therefore loses nothing but a run in progress, and on
SIGTERM it waits for that run to finish.

### On-disk layout (state dir, `~/.endlexapi/`)

```
apps.yaml                 the configuration (holds the Access identifiers; not in git)
caddy/boot.json           generated by `endlexapi caddy-boot`; static parts only
caddy/config/…/autosave.json   Caddy's live routes (it starts with --resume)
repos/<app>.git           mirror clones builds are made from
runs/<app>/<id>.log       one log per operation
snapshots/<app>/<id>/     pre-switch SQLite snapshots (+ fingerprints)
scratch/                  preflight's throwaway copies, removed after each run
mirror/<app>/data         the mirror's own copy of the data
staging/<app>/            a staging app's env file and data
```

---

## 5. Release flows

### 5.1 `exclusive` (Octopus)

Two processes on one Octopus database are unsafe: startup sweeps would run twice, and a
second scheduler would fire every job twice. So an exclusive app never runs two live
copies. The release is checked against a **copy** first, then the live process is
replaced.

```
deploy (ref)
  fetch ref → sha
  build <app>:<date>-<sha7>        Dockerfile's gates stage runs the test suites;
                                   a failing commit produces no image
  preflight
    snapshot each SQLite file (VACUUM INTO) → scratch dir; copy listed extras
    start the image PASSIVE on the scratch copy, on its own port
    wait for /health to report this sha (fail at once if the container exits)
    smoke-test a few unauthenticated paths
    remove the container and the scratch dir
  tag <app>:candidate              (a failed image is deleted, never offered again)

switch
  drain the live app        POST /api/admin/drain {"on": true}, then poll
                            GET /api/admin/activity until nothing is in flight
                            (timeout 10 min → abort, undrain, nothing changed)
  snapshot the live databases
  stop the old container (SIGTERM, 30 s grace) → start the candidate
  verify: /health reports the new sha → stays healthy 30 s →
          reachable through https://<host>/health
  ok   → refresh the mirror with the OUTGOING image + this snapshot; gc
  fail → start the previous image again; if that fails on this machine too and
         the schema fingerprint changed, restore the snapshot and start it once
         more. Healthy here but not seen publicly is never a reason to restore
```

**Rollback** is a switch to the previous image. It drains, snapshots, stops, starts and
verifies exactly like a switch. It does **not** restore data unless asked. Code goes back;
data stays, because migrations must be backward compatible (expand/contract).

### 5.2 `bluegreen` (stateless sites)

There are two slots, each a fixed port. The new image starts in the idle slot and must
pass health. Then a single `PATCH /id/<app>-upstream/dial` on Caddy's admin API moves
traffic between slots, and the old slot stays up for an instant switch back. No app uses
this mode yet.

### 5.3 The mirror (`bak.endlex.ai`)

After each successful exclusive switch, the outgoing version is restarted **passive** on
the pre-switch snapshot, in a copy of the data dir. Sign-ins and tokens are excluded from
the copy. It shows "the previous release, with the data as it was". It is not a hot
standby: nothing runs there, and it accepts no writes. A nightly refresh copies the
current data in again, but only while the live schema still equals the mirror's.

### 5.4 Garbage collection

After each release, EndlexAPI keeps the newest `keep` images per app (default 5). Images
in use, the candidate and the mirror's image are never removed. Snapshots are pruned in
the same pass.

---

## 6. The app contract (what Octopus implements)

An app EndlexAPI manages in `exclusive` mode provides the following:

| Contract | Octopus implementation |
| --- | --- |
| `GET /health` → 200 only when ready, with `sha` and `release` | 503 while starting/stopping or when the DB does not answer; also reports `passive`, `draining`, a schema fingerprint and, when passive, `data_as_of` |
| Build args `GIT_SHA`, `RELEASE` | written to `release.json` in the image |
| Passive mode (`OCTOPUS_PASSIVE=1`) | starts no scheduler, notifier, background task, app backend, tunnel or reaper; refuses turns and every write except sign-in/out; a banner says what it is |
| Drain (`/api/admin/drain`, `/api/admin/activity`) | only a deploy token, read from a file on each request, is accepted. Draining refuses **new** work (a person's message, app builds, new research) and lets work in flight finish (background results, delegation replies, research reports). Schedules due during a drain are owed, and fire once afterwards |
| Clean SIGTERM | graceful shutdown well inside the grace period; child processes reaped (`init: true`); SQLite WAL checkpointed |
| Restart-safe | a turn cut off by a restart is closed with an explicit "interrupted" entry at startup |
| One data dir | `OCTOPUS_DATA_DIR`: every path setting not set explicitly lands under it, so one bind mount carries all state |

**The image.** Its stages are toolchain → deps → web → gates → runtime.
- **Toolchain:** the agent toolchain, with every version pinned and verified: Node, bun,
  uv, the two agent CLIs, gh, gcloud, Playwright's Chromium.
- **Gates:** the hermetic tests run inside the build, as the runtime user.
- **No state:** the image contains no data and no secrets.
- **User:** it runs as UID 1000 with the host user's home path. Files written into the
  mounts therefore stay owned by the host user, and absolute paths stored in the
  database are valid on both sides.

**Mounts.** The live container gets the data dir plus the host's CLI sign-ins and
developer configuration (Claude, git, ssh, gh, gcloud), so agents work as they did on the
host. Preflight and the mirror get **none** of these: they never run agents.

---

## 7. Health and the watchdog

- **Probes.** Every 15 s the watchdog probes each running instance (live, idle slot,
  mirror) over loopback, and each public hostname over HTTPS.
- **Restarts.** After 3 failed probes in a row it restarts the container. After 3
  restarts within 10 minutes it stops trying and records that on the console, because a
  restart loop hides the problem.
- **What it skips.** It ignores apps with an operation in progress, since those changes
  are deliberate, and containers that are not running, which are Docker's business.
- **Public probe.** A failing public probe with a healthy local probe points at the
  tunnel, DNS or this host's network, not the app. That distinction shows up in the
  events, on the console and in `journalctl -u endlexapi`.
- **No connection reuse.** Every probe opens its own connection. Reused ones hung for
  about 16 minutes on 2026-12-10, after this host's IPv6 address rotated.

Measured during the rehearsals:

| Failure | Recovery |
| --- | --- |
| app process killed | ~3 s (Docker) |
| app process frozen | ~83 s (watchdog) |
| a release that cannot start | fails in ~2 s instead of waiting out the health timeout |

---

## 8. Security model

| Boundary | Mechanism |
| --- | --- |
| Internet → host | No inbound ports: only cloudflared's outbound tunnel. Everything EndlexAPI, Caddy and the apps listen on is loopback. |
| Internet → console | **Two layers.** A Cloudflare Access application allows one person and one service token (Octopus's connector) at the edge. EndlexAPI then verifies the Access JWT on **every** request: signature against the team's published keys, issuer and audience. Because cloudflared's requests come from loopback too, loopback is not trusted once Access is configured: no or forged token → 403. A mistake in the Access policy fails closed. |
| Console → host | The console can deploy and run containers, which is equivalent to root, because Docker access is root. That is why it gets both layers above, and why it exposes exactly six operations. |
| Release → live data | Preflight runs passive, on a snapshot, in a scratch dir, with no sign-ins mounted. A broken migration damages a copy. |
| Mirror | Passive, its own data copy, with sign-ins and tokens excluded. A leak of the mirror is still a leak of the data, so it sits behind the same app login as live. |
| Drain | A random per-app token in a mode-600 file inside the app's data dir. The app reads it per request, so rotating it needs no restart. |
| Secrets | Never in images, never in git: the Access identifiers in `apps.yaml`, the tunnel credentials, the apps' env files and master keys, the deploy tokens. Snapshots and mirrors live under the operator's home on the Linux filesystem, never on `/mnt/*`. |
| Agents (Octopus) | Agents run inside the container with the operator's own developer credentials. That is a trust decision: anyone who can use Octopus can act as the operator. Accounts are invitation-only. |
| Octopus → console | Octopus's `endlexapi` connector reaches `https://api.endlex.ai` with a Cloudflare Access **service token**, admitted by a Service Auth policy, so it passes the same two layers. Octopus, not EndlexAPI, enforces that a switch or rollback asked for by an agent waits for a person's confirmation (Octopus `docs/plans/endlexapi-connector.md`). Each run log's first line records who asked: an email or `service token <client id>`. The console itself never depends on Octopus, so Octopus can still be rolled back from it when Octopus is down. |

---

## 9. Failure modes

| What breaks | Effect | What happens |
| --- | --- | --- |
| Octopus process crashes | octo down a few seconds | Docker restarts it; interrupted turns are closed at startup |
| Octopus hangs | octo unresponsive ~1 min | watchdog restarts it |
| A release fails verify | octo down until the rollback | the previous image is started again; the snapshot is restored only if the schema changed **and** the old version can't start |
| A release can't even start | caught in preflight | live untouched; the image is deleted |
| EndlexAPI down | no releases, no watchdog, no console | apps keep serving; systemd restarts it |
| Caddy down | staging hosts down | octo/bak/train/api are unaffected (direct routes); systemd restarts it; routes resume from autosave, and EndlexAPI re-creates any missing |
| cloudflared down | **every** site unreachable | systemd restarts it (5 s); a restart drops every site, ~5–7 s when killed, ~37 s with `systemctl restart` |
| Access misconfigured | console inaccessible, or reachable but useless | EndlexAPI's own JWT check still refuses everything |
| Host reboot | everything down until boot | every unit is enabled; Docker brings the containers back; `postboot-check.sh` on the host confirms |
| Data loss / bad migration | — | pre-switch snapshots (manual restore shows what would be lost); the mirror holds the last release's data |

---

## 10. Limits and open work

- **One tunnel connector, one machine.** No redundancy beyond fast restarts. A second
  cloudflared connector is planned.
- **Ingress.** Only staging goes through Caddy. Moving all app hosts behind it (a
  wildcard rule) would make cloudflared changes rare.
- **`exclusive` means a short outage per release:** about 3 s in practice, plus however
  long the drain waits for work in flight.
- **Rollback restores code, not data.** It relies on backward-compatible migrations.
- **Every public app is in Docker** since 2026-11-28: Octopus, and EndlexWDB
  (`train.endlex.ai`, app `endlexwdb`, `exclusive` without drain, preflight or mirror;
  its trainers retry and its uploads resume). A new site picks `bluegreen` or `exclusive`.
  `subtitle-pg` (Postgres) stays outside EndlexAPI by design.
- **Six operations.** The API is deliberately small, and additions need a reason.
