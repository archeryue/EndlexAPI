# Station — a local deploy & rollback console

Design notes, 2026-11-27.

**What it is:** a small service that runs on my workstation and manages the handful of
web services hosted there — Octopus and ~5 other sites. It publishes new versions,
keeps them running, and rolls them back when a release goes wrong.

---

## Requirements

1. **Release pipeline for Octopus, driven from a page that is not Octopus.**
   Octopus must be able to deploy itself, so the control surface cannot live inside it.
2. **Always-on** for Octopus and the other sites.
3. **One-click rollback. Blue-green releases, with one previous version kept warm.**
4. ~5 sites on one machine, all with the same needs.

## Non-goals

- Multi-node scheduling
- Multi-tenancy, untrusted workloads
- Serving anyone but me

---

## Decision: no Kubernetes

K3s was considered and rejected. The reasoning:

| Requirement | docker + Caddy | K3s |
| --- | --- | --- |
| Web release UI | hand-written | hand-written (same work either way) |
| Always-on | `restart: unless-stopped` | `restartPolicy` |
| **Blue-green** | **one PATCH to the Caddy admin API** | **not native** — needs Argo Rollouts, or flipping a Service selector by hand |
| Rollback | old slot still running; PATCH back | `rollout undo`, but that is a rolling update, not blue-green |
| 5 sites | 5 containers | 5 × (Deployment + Service + Ingress) |
| Memory floor | ~0 | **~1.4 GB** for a single-node server |

> **The most specific requirement — blue-green with a warm previous version — is the one
> Kubernetes does not support natively.**

More fundamentally: Kubernetes solves *many machines, many teams, many services*. This is
**one machine, one person, five sites**. Scheduling, declarative multi-tenancy, cross-node
self-healing and large-scale rolling updates — none of them apply. What would remain is the
convenience of the Kubernetes API, bought at 1.4 GB and a great deal of YAML.

### This is separate from Viking

Viking is designed on K3s + Argo, and that stands. Viking is multi-tenant, sandboxes every
run, and executes untrusted code — a genuinely different problem. **A workstation's hosting
layer should be boring.** K3s for Viking development belongs in a VM or on another box, and
must not become a dependency of these five websites.

### What would change the decision

- More than one machine — then scheduling is real
- Dozens of sites, or more than one operator — then declarative config starts paying
- Running other people's code here — but that is Viking's problem, not the workstation's

---

## Architecture

```
host (systemd)
├── caddy        reverse proxy · automatic TLS · host-based routing
├── stationd     this service · bound to 127.0.0.1
└── docker
        │
        ├── octopus-blue  :8001      octopus-green :8002
        ├── site-a        :8010
        └── site-b        :8011
```

**Two dependencies: Caddy and Docker.** Nothing else.

### Why Caddy over nginx

1. **Runtime config API.** Caddy exposes a REST admin API on `localhost:2019`. Tag a handler
   with `@id` and the upstream can be changed with a single `PATCH /id/<name>` — atomic,
   sub-millisecond, no reload, no dropped connections. Open-source nginx has no dynamic
   upstream API; the equivalent is *rewrite the config file and `nginx -s reload`*, which means
   stationd would own a template, a file on disk, and a reload step. That is three pieces of
   state instead of one HTTP call.
2. **`tls internal`.** Sites use local names (`octopus.lan`), and Let's Encrypt cannot issue
   for those. Caddy runs its own local CA and issues/renews automatically. nginx has no
   equivalent — certificates would be generated and tracked by hand.
3. Three lines of config per site, so five sites still fit on one screen.

Performance is irrelevant at this scale; both saturate the network long before the CPU.
Traefik was also considered and rejected: its routing is derived from container labels, so
switching traffic means relabelling and waiting for rediscovery. Automatic discovery is a
virtue when you do not want to think about routing, and a defect when the whole point is
controlling *exactly when* traffic moves.

---

## State model

$$\textbf{Derive state. Do not store it.}$$

stationd has **no database**.

| Question | Source of truth |
| --- | --- |
| Which slot is serving? | current Caddy config |
| What can I roll back to? | `docker images` |
| Is it healthy? | `docker inspect` + the health endpoint |

A management tool with its own database can disagree with reality. Derived state cannot.

Identity is encoded in names:

```
container   octopus-blue / octopus-green
image tag   octopus:2026-11-28-a1b2c3d
```

---

## Release flow

```
1.  git fetch && docker build -t <app>:<sha>
2.  start a container in the idle slot
3.  health check: GET /healthz, retry until timeout
4.  fail  -> remove the container, report; production is untouched
5.  pass  -> wait for the switch (manual, or automatic by policy)
6.  PATCH Caddy; traffic moves to the new slot
7.  the old slot keeps running        <- this is the warm previous version
8.  it is overwritten by the next release
```

**Step 3 is the point.** Verification happens before any traffic moves, so a failed release
has zero effect on what is live. That is worth more than the second saved on rollback.

---

## Per-app modes

Not every site needs two slots.

```yaml
apps:
  - name: octopus
    mode: bluegreen          # two slots resident
    domain: octopus.lan
    ports: [8001, 8002]
    health: /healthz
    compose: ./octopus/docker-compose.yml   # multi-container (app + postgres)

  - name: site-a
    mode: simple             # one container; rollback = re-run the old tag (~30s)
    domain: a.lan
    ports: [8010]
    health: /
```

- `bluegreen` — instant switch, instant rollback, costs 2× containers
- `simple` — ~30 s rollback, half the resources

Static sites and low-traffic tools use `simple`.

Multi-container apps are driven through `docker compose -p <app>-<slot> up -d`;
single-container apps go straight to the Docker API.

---

## stationd API

```
GET  /apps                      list · current version · health
GET  /apps/{name}/versions      image tags available to roll back to
POST /apps/{name}/deploy        {git_ref} -> build, start in idle slot, health check
POST /apps/{name}/switch        move traffic
POST /apps/{name}/rollback      switch back, or re-run the previous tag
GET  /apps/{name}/logs          docker logs --tail
```

Six operations. Anything beyond them is scope creep: this tool exists to work when other
things do not, and every added dependency raises the chance that it is the thing that broke.

---

## Implementation

**Go.** A single static binary with no runtime dependencies.

| Concern | Choice |
| --- | --- |
| Docker | official SDK `github.com/docker/docker/client`, over `/var/run/docker.sock` |
| Caddy | plain `net/http` against `localhost:2019` — no library needed, it is a REST API |
| Config | `gopkg.in/yaml.v3` |
| **Web UI** | `html/template` + `embed`, compiled into the binary |
| Process | systemd unit, `Restart=always` |

### The UI is embedded, not a separate frontend

A React or Next frontend would give this tool **its own build pipeline** — npm, a bundler, a
node toolchain — which is precisely the bootstrap irony the design exists to avoid. The
break-glass console must not be the most fragile thing on the box.

Server-rendered templates compiled in with `embed` mean:

- deploying stationd is copying one file
- there is no build step that can fail independently
- there is nothing to serve separately, and no second process to keep alive

If the interface later needs to feel live, reach for **htmx** before reaching for a framework.
It preserves the single-binary property.

### Privilege

stationd talks to the Docker socket, so it runs as root or as a member of the `docker` group.
Group membership on the Docker socket is effectively root on the host — which is consistent
with this being the highest-privilege process on the machine, and another reason it listens
only on loopback.

> `stationd` is a working name.

---

## Security

$$\textbf{Bind to 127.0.0.1. Reach it over an SSH tunnel.}$$

stationd can redeploy and restart everything on the box, which makes it the
highest-privilege process there. Authentication is delegated to SSH keys — machinery that
already works and is already trusted. **No login page, no session handling, no auth code.**

---

## Bootstrap discipline

$$\textbf{stationd does not deploy stationd.}$$

It is updated by a Makefile or `systemctl restart`, by hand. Otherwise the bootstrap problem
simply moves up one level — onto the component that is supposed to be the last line of
defence.

The same applies to Caddy.

### Rollback of code is not rollback of state

Swapping the image back does not undo what the bad version wrote to Postgres. Database
migrations must therefore be **backward compatible** — expand/contract: add first, remove
only once the new version has proven itself. **Never ship a schema the previous version
cannot read.** This is a discipline in how the apps are written, not something stationd can
provide.

---

## Open questions

- Where do images get built — on this machine, or in CI and pulled? Building locally is
  simpler and avoids registry credentials, but ties releases to the workstation being up.
- Automatic switch after a passing health check, or always manual?
- How many old image tags to keep before pruning.
- Whether `simple` mode is worth having at all, or whether everything should be blue-green
  for uniformity.
