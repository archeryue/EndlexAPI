# Release checks and an agent CLI

Status: **accepted** (2026-11-30). Octopus's side (step 1) is built and verified on a
branch; the rest is not built yet.

> **Changed since this was accepted** (noted 2026-12-10; the text below is as accepted):
>
> - **Staging's source.** `octopus` and `octopus-staging` have built from GitHub
>   (`git@github.com:archeryue/Octopus.git`) since 2026-12-06, not from a local clone.
>   That part of step 5 is done, over SSH rather than HTTPS.
> - **Agent access.** Octopus's `endlexapi` connector now reaches the console with a
>   Cloudflare Access service token, and Octopus has a person confirm each switch or
>   rollback (`architecture.md`, security model). Whether `endlexapi ctl` and the per-app
>   `agents` policy (step 4) are still wanted is open.

## Why

Octopus agents will soon change Octopus itself and ship what they write. A developer
that is an agent cannot be trusted to have run the regression suite, to have run it
on what ships, or to report a failure as a failure. Today nothing outside the
developer's own discipline makes sure of any of that:

- The build gates (Octopus's Dockerfile `gates` stage) run the hermetic backend
  tests, the frontend unit tests and the type check. They do not run the Playwright
  end-to-end suite or anything that talks to a real model.
- Preflight starts the candidate on a snapshot of production data and requests two
  pages. It shows that the release starts and migrates. It does not show that the
  release works.
- The e2e and real-model suites run by hand on the host, against the sandbox
  checkout, not against the image that is released. On 2026-11-29 the documented
  command did not even start: the helper's shebang picked the system Python.

The release is the one step every change goes through, and the only place that has
the exact image that ships. So that is where the check belongs.

## The split

**The app decides what to test. EndlexAPI makes sure it ran, on the candidate, and
passed.**

This is the pattern the build gates already follow: the tests live in the app's
Dockerfile, and EndlexAPI only requires the build to succeed. Release checks extend
it past the build:

| | owns |
|---|---|
| the app (Octopus) | a `check` image target and the commands in it: which suites, retries, how flaky real-model cases are handled |
| EndlexAPI | building that target from the same commit, running each command in a throwaway container, keeping the log, and tagging `:candidate` only if every required check passed |

EndlexAPI does not learn what Playwright is. A check is a container command, and its
exit code is the result.

## Release flow with checks

```
deploy(ref)
  build runtime target       -> <app>:<date>-<sha7>          (gates run inside, as today)
  build check target         -> <app>-check:<date>-<sha7>    (same commit, same cache)
  preflight                  candidate on a data snapshot, smoke   (as today; seconds)
  checks, in order           each in its own container from the check image
    required failure -> discard both images, run fails, no candidate
    optional failure -> logged as a warning, carried in the run summary
  tag <app>:candidate
switch                       unchanged: only a candidate can go live, so only a
                             release whose required checks passed can go live
```

Preflight goes first because it is cheap and catches the failure most likely to hurt
(a migration that does not apply to production data). The checks then take minutes.

State stays derived, as the hard constraints require. "Passed its required checks"
is not stored anywhere: the `:candidate` tag only exists if they passed. The details
(which checks, how long each took, the output) are in the run log under
`~/.endlexapi/runs/<app>/`, and the page and `GET /apps/{name}/logs?source=run`
already serve it.

### Why a separate check image, built `FROM runtime`

The check needs things the runtime image must not carry: test dependencies, the
specs, `web/node_modules` for the Vite dev servers the e2e suite drives. The check
target is `FROM runtime` plus those layers. So the server code, the venv and the
toolchain the tests exercise are the release image's own layers, byte for byte.
Installing the test extras adds packages on top of the runtime venv; they do not
change the packages the runtime already has.

The check image is never run as a server and never tagged as a release. EndlexAPI
removes it when the run ends (configurable, kept for debugging otherwise; image gc
covers leftovers).

### Where a check runs

One container per check, created from the check image:

- **No data.** No bind mounts from the live data dir, no snapshot. The suites build
  their own state (the e2e backend uses an in-memory database and `/tmp`). A check
  that needs production-shaped data is preflight's job, not this one.
- **No inbound ports.** Everything the suite starts (backend, Vite, browsers) stays
  inside the container's own network namespace. So checks cannot collide with the
  host sandbox's 8765/5174 or with each other.
- **Outbound network** only because real-model checks need it. The container is on
  the default bridge, so it can reach host services bound to `0.0.0.0` through the
  gateway address. Loopback-bound services (EndlexAPI, the Caddy admin API) are out
  of reach. `subtitle-pg` on `0.0.0.0:5432` is reachable, which is one more reason
  to bind it to loopback.
- **Resource limits** (`cpus`, `memory`) so a 15-minute browser run cannot starve the
  live Octopus on the same machine.
- **Secrets only at run time**, from an env file on the host (mode 600), never baked
  into either image. Only the checks that name an env file get it.
- `init: true`, run as the image's user, removed when it exits, killed at `timeout`.

### Configuration

```yaml
apps:
  - name: octopus
    ...
    checks:
      target: check                     # Dockerfile target to build for checks
      cpus: 8                           # 4 failed a timing-sensitive e2e case every run
      memory: 6g
      run:
        - name: e2e
          cmd: [scripts/release-check, e2e]
          timeout: 25m
        - name: real-model
          cmd: [scripts/release-check, real]
          env_file: /home/start-up/.endlexapi/secrets/octopus-check.env
          timeout: 25m
          required: false               # see "Real-model checks" below
```

`required` defaults to true. Checks run in order and stop at the first required
failure. No `checks` block means no checks, as today.

### Real-model checks

These are the `pytest -m real` tier and the Playwright `@llm` specs: 34 + 42 tests,
about ten minutes on 2026-11-29. They are the part most worth having and the part
most likely to fail for reasons that are not the change (a slow model, an outage,
a phrasing the assertion did not expect).

- **Flakiness is the app's problem.** Octopus's rule is that no failure is dismissed
  as flaky: a spec that fails is fixed. Retries happen only where a spec declares
  them itself. EndlexAPI does not retry checks.
- **A skip is a failure.** In the check image a skip can only mean a missing or
  lapsed credential, so `release-check` fails on any skipped test.
- **Start optional, then require.** Run it as `required: false` for the first couple
  of weeks, read the failure rate from the run logs, then flip it to required. A
  gate that cries wolf gets bypassed.
- **Its own credential.** A long-lived token from `claude setup-token`, used only by
  checks, in the env file above. Not `with-claude-token`: that helper decrypts a
  credential out of the production database with the production master key, which
  would make every release depend on production secrets. A dedicated token can be
  revoked without touching anyone's sessions.

## Octopus's side

To be written into Octopus's own `docs/plans/deploy-pipeline.md` when this is
accepted:

1. A `check` stage in the Dockerfile, `FROM runtime`, adding the test extras, the
   specs, `web/` with its `node_modules`, and the WebKit libraries if mobile Safari
   is in scope.
2. `scripts/release-check <tier>`, runnable inside that image with no host paths:
   `e2e` runs the Playwright suite without `@llm`; `real` runs `pytest -m real` and
   the `@llm` specs. The script owns the port ordering and heartbeat lessons that
   live in the sandbox's `e2e` wrapper today.
3. It reads the Claude token from `CLAUDE_CODE_OAUTH_TOKEN` and signs `codex` in
   with `OPENAI_API_KEY` (an API key of its own, not a copy of anyone's ChatGPT
   login, so nothing is refreshed out from under a person's session).

Octopus can test all of this without EndlexAPI:
`docker build --target check -t octopus-check . && docker run --rm --init octopus-check scripts/release-check e2e`.

**Verified 2026-11-30** (Octopus branch `release-check`, on main `cb3ebd4`):

- The check image is 6.8 GB. A plain `docker build` still produces the runtime
  image (same layers and config) and does not build `check`: the Dockerfile's
  last stage is `release`, which is `FROM runtime` with nothing added.
- `release-check e2e`: 80 tests (76 Chromium + 4 mobile Safari) in 1.5 min at 8
  CPUs. It found a real race on its first runs: the pins drag test reloaded before
  the drop's save had reached the server. Fixed in the spec (it now waits for the
  save). With 4 CPUs, a different timing-sensitive case failed on every run.
- Real-model, Claude half: `pytest -m real` without Codex, 24 passed in 2 min;
  `@llm`, 41 of 42 passed in 5.5 min. The one failure is the Codex spec, with no
  `OPENAI_API_KEY` yet. Without the key, `release-check real` stops at once and
  says so.

## The agent CLI

### What it is

`endlexapi ctl`, a subcommand of the existing static binary, so there is one thing
to build and pin. It speaks the six existing operations and nothing else:

```
endlexapi ctl apps
endlexapi ctl deploy <app> [--ref R] [--wait]
endlexapi ctl switch <app> [--wait]
endlexapi ctl rollback <app> [--to TAG] [--restore SNAPSHOT] [--wait]
endlexapi ctl versions <app>
endlexapi ctl logs <app> [--source live|idle|mirror|run] [--tail N] [--follow]
```

`--wait` polls until the run ends, prints the run log as it grows, and exits 0 only
if the run's state is `done`. That exit code is the contract an agent loop needs: it
deploys, reads the failing check's output, fixes, and deploys again. No new API
operations: waiting and following are polling `GET /apps` and
`GET /apps/{name}/logs?source=run` from the client.

It ships in Octopus's toolchain stage like any other pinned tool, so every agent
session has it.

### How it authenticates

An Octopus container cannot reach EndlexAPI on loopback, by design. So the CLI goes
the long way: out to `https://api.endlex.ai`, through Cloudflare Access, down the
tunnel. That gives agents no route that a person does not also have.

- People keep the browser login (and `cloudflared access login` for the CLI).
- Agents use a Cloudflare Access **service token**, sent as the
  `CF-Access-Client-Id` / `CF-Access-Client-Secret` headers. Access then issues the
  same signed JWT EndlexAPI already verifies. The token carries a `common_name` (the
  service token's client ID) instead of an `email`, so EndlexAPI can tell a person
  from an agent. To confirm against a real token when this is built.
- The token is stored in Octopus as a secret and handed to the sessions that may
  release. It can be revoked in the Access dashboard on its own.

### What an agent may do

EndlexAPI gets a small authorization check: today it accepts any verified identity.
Per app, in `apps.yaml`:

```yaml
    agents:
      deploy: any-ref        # octopus-staging: any branch
      switch: true
      rollback: true
---
    agents:
      deploy: main           # octopus: build a candidate from main only
      switch: false          # people only
      rollback: false
```

- **Staging is the agents' to use.** Deploy any ref, switch, roll back, read logs.
- **Production: agents may build a candidate, but only a person switches.** An agent
  can show that main passes every check on the production pipeline. Putting it live
  stays a click on the page. There is a second reason beyond caution: agents run
  inside the live Octopus. A switch drains and restarts that Octopus, so an agent
  that switched production would be shutting down its own session.
- An app with no `agents` block refuses service tokens entirely. EndlexWDB stays
  people-only until someone decides otherwise.

The source of an agent's branch: `octopus-staging` builds from the local clone today.
Agents push branches to GitHub, so staging's `source.repo` becomes the public GitHub
URL (fetched over HTTPS, no credentials needed). Production keeps building `main`.
(Decided 2026-11-30.)

### What this lets an agent do to the machine

Deploying a ref builds it, and building runs that ref's Dockerfile on the host's
Docker. With checks, it also runs that ref's test commands with the check token in
the environment. That is arbitrary code from whoever can push a branch, inside
containers with no host mounts and no loopback access. The check token is exposed to
it, which is why it is a dedicated, revocable token and not anyone's login. The
agents already run with a Claude credential, so this does not widen what an agent can
reach. It does mean the service token must not be handed to anything that runs code
nobody reviewed.

Out of reach for any agent: production traffic, the EndlexAPI/Caddy/cloudflared
units, the Docker socket (still never mounted into Octopus), production data.

## Order of work

1. **Octopus:** `check` stage and `scripts/release-check`; proven with a plain
   `docker run` on the host. No EndlexAPI change yet.
2. **EndlexAPI:** `checks` in the config, building the check target, running checks
   in deploy, results in the run log and on the page. Tests with the fake Docker,
   like the rest of the engine.
3. **Turn it on:** `octopus-staging` first, then `octopus`. Real-model checks
   optional; read their failure rate for two weeks, then make them required.
4. **EndlexAPI:** `endlexapi ctl`, the service-token identity, the per-app `agents`
   policy.
5. **Octopus:** the CLI in the toolchain image, the service token as a secret,
   staging's source moved to GitHub. Then an agent's first end-to-end loop on staging.
6. `operations.md` and `architecture.md` updated in the same commits, as always.

Steps 1–3 make every release regression-tested whoever the developer is. Steps 4–5
are what agents need to drive it.

## Costs

- A deploy goes from about a minute (with a warm cache) to about 20 minutes. The
  switch, and so the outage, does not change. The app is locked for the whole deploy,
  so one deploy at a time per app, as today.
- A real-model check spends model usage on every deploy, about the size of one
  evening's manual run.
- One staging slot is shared by every agent. If several agents iterate at once, that
  is the bottleneck. Short-lived preview apps would remove it, and are not proposed
  here.

## Decided against

- **Leaving tests to the developer.** Fine for one careful person. Not for agents,
  and not when the person tested a different tree from the one that shipped.
- **Running the checks inside the Dockerfile build.** The build cannot be given a
  secret without it ending up in the cache or a layer, and a long browser run inside
  `docker build` is hard to time out or read the output of.
- **EndlexAPI running Playwright itself.** It would then have to know every app's
  test stack. A container and an exit code is enough.
- **A new API operation for checks.** Checks are part of deploy. The six operations
  stay six.
