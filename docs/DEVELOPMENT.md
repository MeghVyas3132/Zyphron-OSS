# Development

## Requirements
- Go 1.27
- Docker (Docker Desktop on macOS, Docker Engine on Linux) for integration tests
- Optional: golangci-lint, shellcheck, goreleaser

## Layout
- `cmd/zyphron` — the single binary
- `internal/cli` — commands (`server` (`init`, `token create`), `agent` (`upgrade`), `plan`,
  `backup` (`init`, `run`, `test`, `list`, `restore`, `restore-files`), `projects`, `services` (`set`, `link`, `unlink`), `deploy`, `releases`,
  `promote`/`pause`/`resume`/`abort`/`rollback`, `events`, `run`, `runs`, `logs`,
  `github setup`, `domains`, `dns`, `ballast`, `watch`, `adopt`, `adopted` (`list`, `forget`),
  `import` (`compose`, `archive`), `version`)
- `internal/plan` — the node plan: the contract between server and agent
- `internal/runtime` — Docker access (only the agent uses it)
- `internal/proxy` — Caddy configuration through its admin API
- `internal/agent` — plan store, reconciler, agent loop, event queue, adopted containers, cron jobs
- `internal/agent/metrics` — Caddy access-log tail and per-version request windows
- `internal/agent/resources` — OOM rule, host pressure, ballast
- `internal/release` — release state machine and analysis (runs in the agent)
- `internal/server` — API, Postgres store, plan compiler (`compile`, previews included),
  custom-domain verification (`domains`), silent agent/watcher incidents (`watchdog`)
- `internal/cloudflare` — Cloudflare's IP ranges and its API for the proxy switch
- `internal/upgrade` — agent self-upgrade: download, checksum and signature, swap
- `internal/watch` — the outside-in watcher
- `internal/secret` — AES-256-GCM sealing under the master key
- `internal/testutil` — Postgres, Pebble, Mailpit and BuildKit for integration tests
- `internal/source` — safe checkout of a commit's tarball
- `internal/build` — build detection (`zyphron.yaml`, Dockerfile, framework rules) and BuildKit builds
- `internal/pipeline` — runs: checkout → test (agent jobs) → build → release or preview
- `internal/github` — the GitHub App: auth, webhooks, tarball checkout, Check Runs, Deployments, PR comments
- `internal/registry` — zot client and image retention
- `internal/notify` — email (SMTP, Resend) about release decisions
- `internal/backup` — restic backups, their schedule and retention, restores and restore tests
- `internal/compose` — proposals for moving a running Compose project in, and archiving its directory
- `internal/cron` — five-field cron schedules (the agent runs services' cron jobs)
- `deploy/` — systemd units, system components, edge handover scripts
- `test/e2e`, `test/k6` — end-to-end tests and the k6 cutover check
- The older TypeScript version: the deprecated `legacy-typescript` branch

## CI
Each part is a check of its own on the pull request, with a summary page: what
failed, the slowest tests, coverage by package. A pull request of nothing but
Markdown skips the tests.

| Check | What it proves | Run it yourself |
|---|---|---|
| title and sign-off | a conventional title, and every commit signed off | `scripts/check-commits.sh origin/main HEAD` |
| lint | Go, `go.mod`, workflows, shell scripts, the API description, links between documents | `make check` |
| unit | unit tests on Linux (amd64, arm64) and macOS | `scripts/test-ci.sh unit` |
| core, server, e2e | tests against real Docker, Postgres and Caddy, on amd64 and arm64 | `scripts/test-ci.sh e2e 1/2` |
| coverage | all parts together stay above the floor | `scripts/coverage.sh 57 test-results` |
| install.sh on a fresh server | the archives install with every part, on old and new Ubuntu; an image builds and an app answers | on a throwaway machine: `sudo bash test/rehearsal/install.sh <dir with the archives> install.sh` |
| updates itself and comes back | on that server, under load: a good version, one that does not run, one that cannot change the database, updaters killed in each step; then the last release on this version's database, and real signatures | `test/rehearsal/update-builds.sh u`, then `sudo bash test/rehearsal/update.sh u` |
| edge handover | ports 80 and 443 change hands without a failed request | `make test-rehearsal` |
| release archives | every platform a release ships for builds; checksums match | `goreleaser release --snapshot --clean --skip=sign,sbom` |
| caddy image, server image | they build, work, and have no high vulnerability with a fix | `scripts/scan-image.sh IMAGE` |
| committed pages | `internal/server/web/static` is what `web/` builds | `cd web && npm ci && npm run build` |
| **ci** | all of the above; the one check to require | |
| security | known vulnerabilities, CodeQL, unsafe workflows, new dependencies; also weekly | `make vuln lint-workflows` |

`nightly.yml` installs Zyphron on a fresh machine and migrates a server under
load (`test/rehearsal/migration.sh`), and runs the integration tests three times
to find those that fail sometimes. A scheduled failure opens an issue.

Every push to main that passes `ci` and `security` is signed and put into the
prerelease `main-build` (`main.yml`), for servers that follow main. Its version
is the next patch with the run's number, such as `0.3.1-main.57`.

A `v*` tag on main runs all of `ci` again, then builds the archives and images,
signs them, and attests where they were built. Check a download with
`gh attestation verify FILE --repo MeghVyas3132/Zyphron-OSS`. The release stays
a draft until a maintainer publishes it.

## Tests
| Command | What runs | Needs |
|---|---|---|
| `make test` | unit tests | nothing |
| `make test-integration` | tests tagged `integration` against real Docker, Postgres, Caddy | Docker |
| `make test-rehearsal` | the edge-handover rehearsal in a privileged Docker-in-Docker container | Docker |

`test/rehearsal/migration.sh` rehearses [MIGRATION.md](MIGRATION.md) from
`install.sh` to the last archived project. It changes the host's network and
firewall, so run it only as root on a throwaway Ubuntu VM with Docker (Lima
works). It takes a directory with `install.sh`, a release archive and its
`checksums.txt` (`goreleaser release --snapshot --clean --skip=sign,sbom`), and
`visitor` and `shop` built from `test/rehearsal`; the Caddy image of
`deploy/caddy` must be in the VM's Docker under the tag that version asks for.

`TestCaddyReloadKeepsNewConnections` needs Zyphron's Caddy:
`docker build -t zyphron-caddy:ci deploy/caddy` (published as
`scripts/caddy-tag.sh` says), then
`ZYPHRON_CADDY_IMAGE=zyphron-caddy:ci`.

Integration and rehearsal tests pull `postgres:17-alpine`, `caddy:2.11-alpine`,
`traefik/whoami:v1.10`, `restic/restic:0.18.1`, `axllent/mailpit:v1.27`,
`docker:29-dind`, zot, `moby/buildkit:v0.35.1-rootless` and `golang:1.25-alpine`
on first run. The release end-to-end test
(`test/e2e/release_integration_test.go`) builds a small app image
(`test/e2e/testdata/flaky`) with the local `go` and `docker`; the pipeline
end-to-end test (`test/e2e/pipeline_integration_test.go`) builds the same app
from a local git repository through a fake GitHub, BuildKit and zot. Rootless
BuildKit needs user namespaces: on Ubuntu 24.04 load
`deploy/apparmor/zyphron-buildkit` (`sudo apparmor_parser -r ...`) and set
`ZYPHRON_TEST_APPARMOR=zyphron-buildkit`, as CI does.
The HTTPS end-to-end test (`test/e2e/tls_integration_test.go`) gets
certificates from Pebble (`ghcr.io/letsencrypt/pebble`); the self-deploy one
(`test/e2e/selfdeploy_integration_test.go`) builds Zyphron for the Docker host
and runs it as its own project in `gcr.io/distroless/static-debian12`. Each
end-to-end test labels its containers with its own scope
(`runtime.Docker.Scope`), so their agents do not remove each other's
containers when packages run in parallel.
On macOS, backing up a path on the Mac itself is tested only on Linux (Docker
Desktop's file sharing breaks restic's `O_NOATIME` reads); CI covers it.

## The web pages

Templates are in `internal/server/web/templates`; their CSS and JavaScript in
`web/src`. After changing either, build and commit the assets (Node 20 or later):

```sh
cd web && npm ci && npm run build     # writes internal/server/web/static
```

CI fails when the committed assets are not what `web/` builds. The pages run
under a content security policy without inline styles or scripts. Routes and
service settings of the API are listed in [openapi.yaml](openapi.yaml), which a
test compares with the code.

## Run it locally

```sh
make build
# Postgres for the server
docker run -d --name zy-dev-pg -e POSTGRES_USER=zyphron -e POSTGRES_PASSWORD=dev \
  -e POSTGRES_DB=zyphron -p 127.0.0.1:5433:5432 postgres:17-alpine
export ZYPHRON_DB=postgres://zyphron:dev@127.0.0.1:5433/zyphron?sslmode=disable
./bin/zyphron server init          # prints an owner token and an agent token
./bin/zyphron server &             # http://localhost:7800
./bin/zyphron server passkey       # a link that lets you into the dashboard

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

## Deploy something

With a server, an agent and Caddy running (the installer sets them up), an
image released through a canary looks like this:

```sh
export ZYPHRON_TOKEN=<owner token>
zyphron projects create demo                       # answers at demo.<domain>
zyphron services set demo/web --port 8080 --health-path /healthz --memory 256
zyphron deploy demo/web --image ghcr.io/you/web:1  # first deploy: live once ready
zyphron deploy demo/web --image ghcr.io/you/web:2 --strategy canary
zyphron events --follow                            # 5% → 25% → 50% → 100%, with the numbers
zyphron releases demo/web                          # every release and its outcome
```

The agent moves traffic, compares the new version's 5xx rate and p95 with the
running one, and rolls back by itself on a breach (also while the server is
down). `pause`, `resume`, `promote` and `abort` take over by hand; `rollback
demo/web <release>` releases an earlier image again. Without `--strategy`, a
service with one replica uses blue-green and one with several uses rolling.

## Releases

`goreleaser release --snapshot --clean --skip=sign,sbom` builds every platform
locally into `dist/`. Tagging `v*` runs `.github/workflows/release.yml`, which
builds, signs `checksums.txt` with cosign (keyless) and creates a draft release.
`install.sh --dry-run` prints what the installer would do.
