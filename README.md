# EndlexAPI

Personal services running on my workstation.

## Docs

- [Station — a local deploy & rollback console](docs/station-design.md) — design notes for
  the service that publishes, supervises and rolls back the sites hosted here
  (Octopus and ~5 others), all served through Cloudflare. Covers the current deployment,
  why not Kubernetes, the Cloudflare → Caddy → Docker path, the `bluegreen` and `exclusive`
  release modes (and why Octopus is the latter), data and SQLite handling, and the bootstrap
  rules.
