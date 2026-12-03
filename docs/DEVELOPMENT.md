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

Integration and rehearsal tests pull `postgres:17-alpine`, `caddy:2.11-alpine`,
`traefik/whoami:v1.10`, `restic/restic:0.18.1` and `docker:29-dind` on first run.
On macOS, the file-path part of the backup test runs only on Linux (Docker
Desktop's file sharing breaks restic's `O_NOATIME` reads); CI covers it.

## Run it locally

```sh
make build
# Postgres for the server
docker run -d --name zy-dev-pg -e POSTGRES_USER=zyphron -e POSTGRES_PASSWORD=dev \
  -e POSTGRES_DB=zyphron -p 127.0.0.1:5433:5432 postgres:17-alpine
export ZYPHRON_DB=postgres://zyphron:dev@127.0.0.1:5433/zyphron?sslmode=disable
./bin/zyphron server init          # prints an owner token and an agent token
./bin/zyphron server &             # API on 127.0.0.1:7800

# agent (no system components, no Caddy) with a local state file
echo "<agent token>" > /tmp/agent.token
./bin/zyphron agent --token-file /tmp/agent.token --state /tmp/zy/plan.json \
  --system /tmp/zy/no-system.yaml --caddy-admin "" &

# store a plan
ZYPHRON_TOKEN=<owner token> ./bin/zyphron plan apply -f plan.json
```

A plan is JSON (see `internal/plan/plan.go`):

```json
{"containers": [{"service": "web", "name": "web", "image": "traefik/whoami:v1.10"}]}
```

## Releases

`goreleaser release --snapshot --clean --skip=sign,sbom` builds every platform
locally into `dist/`. Tagging `v*` runs `.github/workflows/release.yml`, which
builds, signs `checksums.txt` with cosign (keyless) and creates a draft release.
`install.sh --dry-run` prints what the installer would do.
