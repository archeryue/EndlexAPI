# Operations — what keeps this box running

The runbook. `design.md` says why things are built the way they are, and
`architecture.md` how they fit together. This file says what
is installed, what brings each piece back after a crash or a reboot, and what to type
when something is wrong. Keep it current: change it in the same commit as the change it
describes.

Last verified: 2026-11-28, after Octopus and then EndlexWDB (`train.endlex.ai`) moved into
Docker, the units moved to system systemd and `api.endlex.ai` went up behind Access.

---

## Rebuilding this setup from scratch

The order, if the box is ever rebuilt. Each step names the section below that covers it.

1. Docker, cloudflared (tunnel `octopus`, `~/.cloudflared/`) and systemd: host basics.
2. Caddy into `~/.local/bin` ("Upgrading Caddy"), EndlexAPI with `make install`.
3. `~/.endlexapi/apps.yaml` from `deploy/apps.example.yaml`. Generate the boot config with `endlexapi caddy-boot -config ~/.endlexapi/apps.yaml > ~/.endlexapi/caddy/boot.json`.
4. Every app's drain token (`head -c 32 /dev/urandom | base64 > …; chmod 600 …`) and EndlexWDB's env file (`~/EndlexWDB/.env`, from its `deploy/endlex.env.example`), then `endlexapi check -config ~/.endlexapi/apps.yaml`.
5. The units ("The systemd units"), then `sudo systemctl enable --now caddy endlexapi`.
6. A Cloudflare Access application for `api.endlex.ai` ("The console"), its `access:` block in `apps.yaml`, then `./apply.sh` in `~/DeployEndlex` (the rule for `api.endlex.ai` is already there).
7. Deploy and switch each app from the console.

---

## What runs, and what brings it back

Power on → Windows → WSL2 (auto-start) → systemd → the units below.

| Piece | Kept alive by | After a crash | After a reboot |
| --- | --- | --- | --- |
| `docker.service` | systemd (system, enabled) | systemd | starts at boot |
| App containers (`octopus`, `octopus-mirror`, `octopus-staging`, `octopus-staging-mirror`, `endlexwdb`) | Docker, restart policy `unless-stopped` | Docker restarts it within seconds | Docker starts it, **without EndlexAPI** |
| A hung container (alive, not answering) | EndlexAPI's watchdog | restarted after 3 failed probes, 15 s apart (≈1 min); at most 3 restarts per 10 min, then it stops trying and says so on the console | — |
| `cloudflared.service` | systemd (system, enabled) | systemd, `Restart=always` | starts at boot |
| `caddy.service` | systemd (system, enabled) | systemd, 2 s | starts at boot and resumes its routes from `autosave.json` |
| `endlexapi.service` | systemd (system, enabled) | systemd, 5 s | starts after Docker and Caddy, then writes any missing Caddy routes |

**What nothing restarts.** A container somebody stopped (`docker stop` or `docker kill`)
stays stopped. Docker treats it as a manual stop, and the watchdog only probes running
containers. A person meant that, so leave it. To bring it back: `docker start <name>`.

`endlex.service`, which ran EndlexWDB from a venv until 2026-11-28, is stopped and
disabled; it is kept only as an escape hatch ("When something is wrong").

**octo and train do not depend on EndlexAPI or Caddy.** cloudflared sends
`octo.endlex.ai` straight to `127.0.0.1:8090` and `train.endlex.ai` to `127.0.0.1:8081`,
and Docker restarts the containers by itself. If EndlexAPI and Caddy
are both down, octo keeps serving. What you lose is releases, the watchdog, the console
and staging (which goes through Caddy).

---

## Where things are

| Path | What |
| --- | --- |
| `~/.local/bin/endlexapi` | the binary (`make install`) |
| `~/.local/bin/caddy` | Caddy, a checked release download, not the apt package |
| `/etc/systemd/system/{caddy,endlexapi}.service` | installed from `deploy/` |
| `~/.endlexapi/apps.yaml` | the real config (`deploy/apps.example.yaml` is the template) |
| `~/.endlexapi/caddy/boot.json` | Caddy's boot config, generated (`endlexapi caddy-boot`); never edited by hand |
| `~/.endlexapi/caddy/config/caddy/autosave.json` | Caddy's live routes, which EndlexAPI writes through the admin API |
| `~/.endlexapi/runs/<app>/*.log` | one log per deploy, switch or rollback |
| `~/.endlexapi/snapshots/<app>/` | the SQLite snapshots taken before each switch |
| `~/.endlexapi/repos/<app>.git` | the mirror clones builds are made from. Each deploy fetches the app's `source.repo` first: GitHub for both Octopus apps (with `~/.ssh/id_rsa`, no agent needed), so only pushed commits can be deployed; EndlexWDB still builds from `~/EndlexWDB` |
| `~/.endlexapi/staging/octopus/` | octopus-staging: its `serve.env` and data |
| `~/.endlexapi/mirror/<app>/data` | the mirror's copy of the data |
| `~/.octopus-dev/` | live Octopus data, mounted into the container at the same path |
| `~/.octopus-dev/serve.env` | live Octopus settings (the container's `env_file`) |
| `~/.octopus-dev/deploy-token` | the token EndlexAPI uses to drain Octopus (mode 600) |
| `~/endlex-data/` | EndlexWDB data (runs, checkpoints), mounted into `endlexwdb` at the same path |
| `~/EndlexWDB/.env` | EndlexWDB settings, including its write token (the container's `env_file`; gitignored, mode 600) |
| `~/EndlexWDB` | EndlexWDB source (GitHub `archeryue/EndlexWDB`, Python package `endlex`), what builds are made from |
| `~/DeployEndlex/config.yml` | tunnel ingress, the source of truth; `./apply.sh` installs it |
| `~/.cloudflared/config.yml` | the installed copy, with dated `.bak.*` copies beside it; never edit it directly |

Ports, all loopback except where noted:

| Port | What |
| --- | --- |
| 8099 | EndlexAPI console (api.endlex.ai, via cloudflared) |
| 2019 | Caddy admin API |
| 8088 | Caddy, where cloudflared sends the hosts that go through Caddy |
| 8090 | Octopus (live) |
| 8092 | Octopus preflight |
| 8190 / 8192 / 8180 | octopus-staging: live / preflight / mirror |
| 8080 | Octopus mirror (bak.endlex.ai) |
| 8081 | EndlexWDB (train.endlex.ai) |

---

## Is everything up?

```bash
systemctl is-active docker cloudflared caddy endlexapi
docker ps --format '{{.Names}}\t{{.Image}}\t{{.Status}}'
for h in octo train bak staging; do curl -s -m8 -o /dev/null -w "$h %{http_code}\n" https://$h.endlex.ai/; done
curl -s https://octo.endlex.ai/health     # sha, release, passive, draining
```

Logs:

```bash
journalctl -u endlexapi -f        # releases, watchdog, Caddy reconciliation
journalctl -u caddy -n 50
docker logs --tail 100 octopus
```

---

## The console

**https://api.endlex.ai**, behind Cloudflare Access. It shows, per app:
- the live, candidate and mirror versions and their health;
- the versions you can roll back to, and the snapshots;
- the deploy, switch and rollback buttons;
- the log of every run;
- the watchdog's events.

How it is protected, in two layers:
- **Cloudflare Access application "EndlexAPI"** (Zero Trust → Access → Applications).
  Its policy allows one email address. The team domain and the AUD tag live only in
  `~/.endlexapi/apps.yaml`, never in this repo. An unauthenticated request never reaches
  the box: Access answers 302 to its login page.
- **EndlexAPI checks the Access JWT on every request**: the `access:` block in
  `apps.yaml` (team domain and the application's AUD tag). Local requests are checked
  too, since cloudflared's come from loopback as well. A misconfigured Access policy
  therefore fails closed: no token or a forged token gets 403.

The AUD tag is not shown on the application's edit page in the new dashboard. Read it
from the login redirect, where `kid=` is the AUD:
`curl -s -o /dev/null -w '%{redirect_url}\n' https://api.endlex.ai/`

The same operations from a terminal need an Access token too:

```bash
cloudflared access login https://api.endlex.ai        # once; opens a browser
cloudflared access curl https://api.endlex.ai/apps
cloudflared access curl https://api.endlex.ai/apps/octopus/deploy -X POST -H 'Content-Type: application/json' -d '{}'
cloudflared access curl https://api.endlex.ai/apps/octopus/deploy -X POST -H 'Content-Type: application/json' -d '{"git_ref":"some-branch"}'
cloudflared access curl https://api.endlex.ai/apps/octopus/switch -X POST -H 'Content-Type: application/json' -d '{}'
cloudflared access curl https://api.endlex.ai/apps/octopus/rollback -X POST -H 'Content-Type: application/json' -d '{}'
```

**From Octopus (the `endlexapi` connector).** Octopus reaches the same API with a
Cloudflare Access service token instead of a person's login. To set it up in the Zero
Trust dashboard:

1. Access → Service Auth → Service Tokens → Create. Name it `octopus-connector` and
   pick a duration (a year, say; note the expiry date). Copy the Client ID and Client
   Secret. The secret is shown only once.
2. Access → Applications → "EndlexAPI" → Policies → add a policy with **Action:
   Service Auth** and **Include: Service Token = octopus-connector**. Keep the existing
   Allow policy for your email.
3. In Octopus: Connectors → EndlexAPI → Connect. Enter the console URL
   (`https://api.endlex.ai`), the Client ID and the Client Secret. Octopus checks them
   with `GET /apps` before saving.
4. Enable the connector on the agents (and applications) that should have it.

Agents can list apps, read versions and logs, and deploy freely. A switch or a rollback
asks you in the conversation first. Each run log's first line says who asked, either
your email or `service token <client id>`.

To rotate or revoke the token, make a new one, replace the fields in Octopus, then
delete the old token. Deleting the token alone cuts Octopus off at once, and the console
keeps working for you.

**If Access itself is broken** (a lost policy, say), take the `access:` block out of
`apps.yaml` and remove the `api.endlex.ai` rule from cloudflared **together**.
`sudo systemctl restart endlexapi` then gives a console that trusts loopback, which you
reach over `ssh -L 8099:127.0.0.1:8099 start-up@<host>` →
`http://localhost:8099`. Never take out one without the other.

**EndlexWDB** (`endlexwdb`, train.endlex.ai) is `exclusive` with no drain, preflight or
mirror. Its data is plain files, and the clients already tolerate a short outage:
trainers retry metric batches and checkpoint uploads resume from the last byte. A switch
costs about 1 s of downtime, and the Dockerfile runs EndlexWDB's whole test suite as a
build gate. Rollback starts the previous image on the same data.

**Rehearse on `octopus-staging` first.** It is the same image built from the same branch,
with its own data, at staging.endlex.ai.

---

## Upgrading the pieces EndlexAPI does not deploy

EndlexAPI never deploys itself, Caddy or cloudflared (`design.md`, "Bootstrap
discipline").

**EndlexAPI.** This never interrupts a site: the containers belong to Docker.

```bash
cd ~/EndlexAPI && make test && make install
sudo systemctl restart endlexapi    # waits for a running release to finish first
```

**Caddy.** Download a release, check it against the published checksums, replace the
binary and restart. Routes come back from `autosave.json`. Sites behind Caddy (staging)
blink for about 2 s; octo does not go through Caddy.

```bash
V=2.11.9; cd "$(mktemp -d)"
curl -fsSLO https://github.com/caddyserver/caddy/releases/download/v$V/caddy_${V}_linux_amd64.tar.gz
curl -fsSL https://github.com/caddyserver/caddy/releases/download/v$V/caddy_${V}_checksums.txt \
  | grep "caddy_${V}_linux_amd64.tar.gz\$" | sha512sum -c -
tar -xzf caddy_${V}_linux_amd64.tar.gz caddy && install -m 0755 caddy ~/.local/bin/caddy
sudo systemctl restart caddy
```

**cloudflared config.** The source of truth is the **DeployEndlex** repo
(`~/DeployEndlex/config.yml`, a local git repo with no remote). Its `apply.sh` copies
that file over `~/.cloudflared/config.yml`, so a change made only to the live file gets
silently reverted the next time someone runs it. Edit `~/DeployEndlex/config.yml`,
commit, then run `./apply.sh`. The script validates the file, backs up the live copy,
installs it, creates the DNS routes, restarts cloudflared and probes every hostname.

A restart drops **every** site. With `systemctl restart` that is about 37 s, because
cloudflared waits out a 30 s grace period for open connections before it exits.
`apply.sh` kills it instead, and systemd brings it back after `RestartSec=5`, for about
5 to 7 s. Do it at a quiet time.

**The systemd units.** After changing a file in `deploy/`:

```bash
sudo install -m 0644 deploy/caddy.service deploy/endlexapi.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl restart caddy endlexapi
```

---

## When something is wrong

**octo is down.** Check in this order:
1. `docker ps -a --filter name=^/octopus$`. If it is `Exited`, look at `docker logs octopus`, then `docker start octopus`.
2. Is something else holding the port? `ss -ltnp | grep :8090`
3. `journalctl -u endlexapi | grep watchdog` shows when the public and local probes began to fail.
4. `curl localhost:8090/health`. Answers locally but not at https://octo.endlex.ai means the tunnel is the problem: `systemctl status cloudflared`.

**A release went wrong.** Use rollback on the console. It drains, snapshots, then starts
the previous image. It does not undo data changes, so migrations must be backward
compatible (`design.md`). The console offers a snapshot restore separately, and shows
which writes it would lose.

**Back to the pre-container Octopus** (the escape hatch from the 2026-11-27 cutover, while
`octopus-next.service` still exists):

```bash
docker stop octopus && docker rm octopus && sudo systemctl enable --now octopus-next
```

**train is down.** `docker ps -a --filter name=^/endlexwdb$`, then `docker logs endlexwdb`
and `curl localhost:8081/health` (503 means it cannot read `~/endlex-data`). Back to the
pre-container EndlexWDB (while its venv still works):

```bash
docker stop endlexwdb && docker rm endlexwdb && sudo systemctl enable --now endlex
```

**Caddy lost its routes** (autosave deleted, say). Restart EndlexAPI: it writes every
missing route on start (`Reconcile`).

**The watchdog gave up** ("still unhealthy after 3 restarts"). It will not touch that
container again until the container recovers. Read `docker logs`, then fix and redeploy,
or roll back.

---

## Lessons from the rehearsals

These are recorded so nobody relearns them:

- `docker kill` / `docker stop` is not a crash test. Docker will not restart the container.
  Kill the process instead: `kill -9` the `python3 … octopus serve` pid from
  `docker top octopus`.
- `docker pause` is not a hang test either. The container's state becomes `paused` and
  the watchdog skips it. `kill -STOP` the server process instead, and target the Python
  process: `docker-init`, PID 1, carries the same command line.
- `docker top`'s first match for "octopus serve" is `docker-init`, not the server.
- `systemctl restart cloudflared` costs about 37 s across every site; `systemctl kill -s KILL` costs 5 to 7 s.
- A chain like `sudo … && …` can fail at sudo without your noticing when it runs inside a
  tool that has no terminal. Put sudo first, so nothing after it runs, and check the
  result (`systemctl is-active …`).
- Windows rotates its temporary IPv6 address daily, and WSL's mirrored networking then
  removes the old one from Linux. Connections bound to it hang with no error until the
  kernel gives up (about 15 minutes). On 2026-12-10 that made EndlexAPI's reused public
  probes fail and undid two good staging switches. `ss -tnpoi` shows it: a growing Send-Q
  on a local address that `ip -6 addr` no longer lists. Probes now always dial afresh.
- Preflight, verify and the mirror stop waiting as soon as a new container exits, so a
  release that cannot start fails in seconds, not at the 90 s health timeout.
