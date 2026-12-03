# Development

## Requirements
- Go 1.27
- Docker (Docker Desktop on macOS, Docker Engine on Linux) for integration tests
- Optional: golangci-lint, shellcheck, goreleaser

## Layout
- `cmd/zyphron` — the single binary
- `internal/cli` — commands (`server`, `agent`, `plan`, `backup`, `version`)
- `internal/plan` — the node plan: the contract between server and agent
- `internal/runtime` — Docker access (only the agent uses it)
- `internal/proxy` — Caddy configuration through its admin API
- `internal/agent` — plan store, reconciler, agent loop
- `internal/server` — API and Postgres store
- `internal/backup` — restic backups and restore tests
- `deploy/` — systemd units, system components, edge handover scripts
- Legacy TypeScript: `backend/`, `cli/`, `landing/`, `helm/` (reference only)

## Tests
| Command | What runs | Needs |
|---|---|---|
| `make test` | unit tests | nothing |
| `make test-integration` | tests tagged `integration` against real Docker, Postgres, Caddy | Docker |
| `make test-rehearsal` | the edge-handover rehearsal in a privileged Docker-in-Docker container | Docker |
