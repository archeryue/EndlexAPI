# EndlexAPI

Personal services running on my workstation.

## Docs

- [EndlexAPI — a local deploy & rollback console](docs/design.md) — design notes for
  the service that publishes, supervises and rolls back the sites hosted here
  (Octopus and ~5 others), all served through Cloudflare. Covers the current deployment,
  why not Kubernetes, the Cloudflare → Caddy → Docker path, the `bluegreen` and `exclusive`
  release modes (and why Octopus is the latter), data and SQLite handling, and the bootstrap
  rules.

## EndlexAPI

The console itself: one Go binary, `endlexapi`. Build with `make build`, test with
`make test`; configuration starts from `deploy/apps.example.yaml`, and `deploy/` has the
systemd units for EndlexAPI and Caddy.
