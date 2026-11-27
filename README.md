# EndlexAPI

Personal services running on my workstation.

## Docs

- [Station — a local deploy & rollback console](docs/station-design.md) — design notes for
  the service that publishes, supervises and rolls back the sites hosted here
  (Octopus and ~5 others). Covers why not Kubernetes, why Caddy over nginx, the blue-green
  mechanism, and the bootstrap rules.
