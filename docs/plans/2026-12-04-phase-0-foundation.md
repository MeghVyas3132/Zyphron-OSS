# Phase 0 — Foundation Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A Go `zyphron` binary whose agent reconciles Docker containers and Caddy routes to a versioned plan served by `zyphron server`, keeps enforcing the last plan when the server is down, backs up and restores Zyphron's state with restic, and a rehearsed zero-downtime edge handover — all tested locally, nothing touching the production server.

**Architecture:** One Go module at the repo root. `internal/plan` defines the node plan (the contract between server and agent). The server stores plan revisions in Postgres and serves them over HTTP with long-polling; the agent fetches, persists atomically, and reconciles through narrow `Runtime` (Docker) and `Proxy` (Caddy admin API) interfaces. Unit tests use fakes; integration tests (build tag `integration`) use the local Docker daemon.

**Tech Stack:** Go 1.27, cobra (CLI), log/slog, moby Docker client, pgx/v5, embedded SQL migrations, testify, Caddy 2.11 admin API (JSON config), restic (container image), GoReleaser, GitHub Actions (ubuntu-24.04 and ubuntu-24.04-arm).

**Spec:** [docs/design/2026-12-04-zyphron-design.md](../design/2026-12-04-zyphron-design.md) (§7.1–7.3, §7.14, §7.15, §7.18, §8 step 1, §9 Phase 0).

## Global Constraints

- Module path `github.com/MeghVyas3132/Zyphron-OSS`; binary `zyphron`; Go `1.27`.
- Every binary builds for linux/amd64 and linux/arm64; CLI also darwin and windows.
- Container labels: `art.zyphron.managed=true`, `art.zyphron.service=<service id>`, `art.zyphron.spec=<spec hash>`; the agent never stops, removes or recreates a container without `art.zyphron.managed=true`.
- Agent state file: `/var/lib/zyphron/agent/plan.json` (configurable); written atomically (temp file + fsync + rename).
- Server listens on `127.0.0.1:7800` by default; agent API calls carry `Authorization: Bearer <agent token>`.
- No telemetry, no phoning home. No AI-tool attribution in commits, code or docs.
- Commits signed off (`git commit -s`, DCO) from Task 1 on.
- Nothing in this plan connects to the production server.

## Review Focus

1. **Corrupt or partial plan file after a crash** → agent starts with the last *valid* plan (or none), never applies garbage. Test in Task 4.
2. **Server unreachable, slow or returning invalid JSON / lower revision** → agent keeps enforcing the last plan and logs; never downgrades. Test in Task 8.
3. **Foreign containers on the host** (existing Compose apps) → untouched by reconcile even if their names collide with plan names. Test in Task 5.
4. **Image pull or container start fails mid-reconcile** → the old container for that service keeps running; other services still reconcile; error reported in status. Test in Task 5.
5. **Caddy admin API down or rejecting config** → agent keeps the running Caddy config, retries with backoff, reports the error; never sends a partially built config. Test in Task 6.

---

### Task 1: Project hygiene, Go module, CLI skeleton, CI

**Files:**
- Create: `go.mod`, `cmd/zyphron/main.go`, `internal/cli/root.go`, `internal/cli/version.go`, `internal/version/version.go`, `internal/cli/root_test.go`
- Create: `Makefile`, `.golangci.yml`, `.github/workflows/ci.yml`, `.gitignore` additions
- Create: `MAINTAINERS.md`, `CODE_OF_CONDUCT.md` (CNCF code of conduct, linked), `SECURITY.md`, `CONTRIBUTING.md` (DCO, how to build/test), `docs/DEVELOPMENT.md`

**Interfaces:**
- Produces: `cli.NewRoot() *cobra.Command` with subcommands registered by later tasks via `root.AddCommand`; `version.Version, version.Commit string` (set by `-ldflags`).

- [ ] **Step 1: Failing test** `TestVersionCommandPrintsVersion`: executing root with args `["version"]` writes a line containing `zyphron` and `version.Version`.
- [ ] **Step 2:** `go test ./internal/cli/...` → FAIL (package missing).
- [ ] **Step 3:** Implement root + version command; `main.go` calls `cli.NewRoot().Execute()` and exits 1 on error.
- [ ] **Step 4:** `go test ./... && go vet ./...` → PASS. `make build` produces `bin/zyphron`; `bin/zyphron version` prints version.
- [ ] **Step 5:** CI workflow: matrix `runs-on: [ubuntu-24.04, ubuntu-24.04-arm]`; steps checkout, setup-go (go-version-file), `go vet`, `golangci-lint`, `go test -race ./...`, integration job `go test -tags integration ./...` (Docker available on hosted runners).
- [ ] **Step 6:** Commit `feat: go module, CLI skeleton, CI and project hygiene`.

### Task 2: Node plan types and validation

**Files:**
- Create: `internal/plan/plan.go`, `internal/plan/validate.go`, `internal/plan/hash.go`, `internal/plan/plan_test.go`

**Interfaces:**
- Produces:
  - `type Plan struct { Revision int64; Containers []Container; Routes []Route; Networks []string }`
  - `type Container struct { Service string; Name string; Image string; Env map[string]string; Command []string; Networks []string; Volumes []Mount; Ports []Port; MemoryMB int; CPUs float64; Health *HealthCheck; Restart string }`
  - `type Mount struct { Source, Target string; ReadOnly bool }`, `type Port struct { HostIP string; Host, Container int; Proto string }`
  - `type HealthCheck struct { Cmd []string; IntervalS, TimeoutS, Retries int }`
  - `type Route struct { Hosts []string; Upstreams []Upstream; HealthPath string; TLS bool }`, `type Upstream struct { Service string; Port int; Weight int }`
  - `func (p Plan) Validate() error`; `func (c Container) SpecHash() string` (hex sha256 of canonical JSON of the container with map keys sorted; excludes nothing).
- [ ] **Step 1: Failing tests:** `TestValidateRejects` table: duplicate `Service`; empty `Image`; route upstream naming an unknown service; weights all zero; negative weight; host with uppercase or wildcard deeper than one label (`*.a.b` allowed only as leading single `*`); `Restart` not in {"", "no", "unless-stopped", "always", "on-failure"}. `TestValidateAcceptsMinimal` (one container, one route weight 100). `TestSpecHashStable`: same container with env map built in different insertion orders → equal hash; changing `Image` → different hash.
- [ ] **Step 2:** run → FAIL. **Step 3:** implement. **Step 4:** run → PASS. **Step 5:** commit `feat(plan): node plan types, validation and spec hash`.

### Task 3: Docker runtime interface and adapter

**Files:**
- Create: `internal/runtime/runtime.go` (interface + types), `internal/runtime/docker.go` (moby client adapter), `internal/runtime/fake.go` (in-memory fake for other packages' tests), `internal/runtime/docker_integration_test.go` (`//go:build integration`)

**Interfaces:**
- Produces:
  - `type Runtime interface { List(ctx) ([]Observed, error); Pull(ctx, image string) error; Create(ctx, c plan.Container, labels map[string]string) (id string, err error); Start(ctx, id string) error; Stop(ctx, id string, timeout time.Duration) error; Remove(ctx, id string) error; EnsureNetwork(ctx, name string) error; Healthy(ctx, id string) (bool, error) }`
  - `type Observed struct { ID, Name, Image string; Labels map[string]string; Running bool }`
  - `List` returns **all** containers; filtering by label is the reconciler's job (so Task 5 can prove foreign containers are ignored).
  - `runtime.NewFake() *Fake` with the same methods plus `Fake.FailPull(image)`, `Fake.FailStart(name)`.
- [ ] **Step 1: Integration test** `TestDockerLifecycle`: EnsureNetwork `zyphron-it`; Pull `caddy:2.11-alpine`; Create a container with labels; Start; List contains it Running with labels; Stop; Remove; List no longer contains it. Cleanup with `t.Cleanup`.
- [ ] **Step 2:** `go test -tags integration ./internal/runtime/...` → FAIL. **Step 3:** implement adapter (moby client from env, API version negotiation; `Create` maps MemoryMB→Memory bytes, CPUs→NanoCPUs, Restart→RestartPolicy, Health→Healthcheck). **Step 4:** PASS. **Step 5:** commit `feat(runtime): docker runtime interface, adapter and fake`.

### Task 4: Agent plan store (atomic persistence)

**Files:**
- Create: `internal/agent/store.go`, `internal/agent/store_test.go`

**Interfaces:**
- Produces: `type Store struct{ Path string }`; `func (s Store) Save(p plan.Plan) error`; `func (s Store) Load() (plan.Plan, bool, error)` (false when no file).
- [ ] **Step 1: Failing tests:** `TestSaveLoadRoundTrip`; `TestLoadMissingReturnsFalse`; `TestLoadCorruptKeepsNothingApplied` — write `{"revision": 3, "contain` to the path → `Load` returns error and `ok=false` (caller keeps in-memory plan); `TestSaveIsAtomic` — Save rev 1, then Save with a plan that fails `Validate()` → returns error and file still holds rev 1; `TestSaveRejectsLowerRevision` — saving rev 2 after rev 5 errors.
- [ ] **Steps 2–5:** run FAIL → implement (temp file in same dir, fsync file and dir, rename) → PASS → commit `feat(agent): atomic plan store`.

### Task 5: Reconciler

**Files:**
- Create: `internal/agent/reconcile.go`, `internal/agent/reconcile_test.go`

**Interfaces:**
- Consumes: `plan.Plan`, `runtime.Runtime`.
- Produces: `type Result struct { Started, Replaced, Removed []string; Errors map[string]error }`; `func Reconcile(ctx, rt runtime.Runtime, p plan.Plan) Result`.
- Algorithm (decided): consider only observed containers with `art.zyphron.managed=true`. For each plan container: if a managed container for the service exists with the same `art.zyphron.spec` and is running → nothing; if stopped → start; if spec differs → **start-before-stop**: pull, create `<name>-<short hash>`, start, wait `Healthy` (or 10 s running when no health check), then stop+remove the old one; on any failure remove the new one and keep the old. Managed containers whose service is not in the plan → stop+remove. Networks ensured first.
- [ ] **Step 1: Failing tests (fake runtime):** `TestStartsMissing`; `TestNoopWhenInSync` (second call → empty Result); `TestReplaceStartsNewBeforeStoppingOld` (fake records call order); `TestFailedPullKeepsOldRunning` (Errors has the service, old still running, other services reconciled); `TestFailedStartRemovesNewKeepsOld`; `TestRemovesManagedNotInPlan`; `TestIgnoresForeignContainers` — a running unlabeled container named exactly like a plan container is neither stopped nor removed, and the plan container is created with a non-colliding name.
- [ ] **Steps 2–5:** FAIL → implement → PASS → commit `feat(agent): reconcile containers to plan`.

### Task 6: Caddy config builder and admin client

**Files:**
- Create: `internal/proxy/caddy_config.go`, `internal/proxy/caddy_client.go`, `internal/proxy/caddy_config_test.go`, `internal/proxy/testdata/basic.golden.json`, `internal/proxy/caddy_integration_test.go` (`//go:build integration`)

**Interfaces:**
- Consumes: `plan.Route`, mapping service → container DNS name (`func(service string) string`).
- Produces: `func BuildConfig(routes []plan.Route, upstreamAddr func(service string, port int) string, opts Options) ([]byte, error)`; `type Options struct { AdminListen string; HTTPPort, HTTPSPort int; AutoHTTPS bool; AccessLog bool }`; `type Client struct{ Admin string }`; `func (c Client) Load(ctx, cfg []byte) error` (POST `/load`); `func (c Client) Current(ctx) ([]byte, error)`.
  - `type Applier struct { Client Client; UpstreamAddr func(service string, port int) string; Options Options }` with `func (a Applier) Apply(ctx, routes []plan.Route) error` (build → `ApplyWithRetry`); Task 8's `ProxyApplier` is the interface `{ Apply(ctx, []plan.Route) error }` that `Applier` satisfies.
- Config decided: one server per HTTP/HTTPS; per route a `reverse_proxy` handler with `load_balancing.selection_policy = {"policy":"weighted_round_robin","weights":[...]}` in upstream order, `health_checks.active.uri = HealthPath` (default `/`) every 5 s, `passive.fail_duration = 10s`; access log JSON enabled when `AccessLog`, with a `log_append` handler adding `upstream = {http.reverse_proxy.upstream.hostport}` and `release` fields.
- [ ] **Step 1: Failing tests:** `TestBuildConfigGolden` (routes with two weighted upstreams → matches golden); `TestBuildConfigRejectsZeroUpstreams`; `TestClientKeepsRunningConfigOnReject` — httptest server returning 400 to `/load` → `Load` returns error containing Caddy's message, and the reconciler-facing wrapper `ApplyWithRetry(ctx, c, cfg, attempts)` stops after `attempts` with the error and never sends an empty body.
- [ ] **Step 2: Integration test** `TestCaddyWeightedSplit`: run `caddy:2.11-alpine` (admin on 0.0.0.0:2019 inside an isolated network, published to 127.0.0.1 random port) plus two `traefik/whoami` upstreams; Load config with weights 90/10; 1000 requests → share of upstream B between 5% and 15%; then weights 0/100 → 100% B.
- [ ] **Steps 3–5:** implement → PASS → commit `feat(proxy): caddy config builder and admin client`.

### Task 7: Server: Postgres store, migrations, plan revisions, tokens

**Files:**
- Create: `internal/server/db/migrate.go`, `internal/server/db/migrations/0001_init.sql`, `internal/server/db/plans.go`, `internal/server/db/tokens.go`, `internal/server/db/db_integration_test.go` (`//go:build integration`, starts `postgres:17-alpine` via the runtime adapter)

**Interfaces:**
- Produces: `func Open(ctx, url string) (*DB, error)`; `func (d *DB) Migrate(ctx) error` (embedded files, table `schema_migrations(version int primary key, applied_at timestamptz)`, each file in a transaction, idempotent); `func (d *DB) PutPlan(ctx, p plan.Plan) (int64, error)` (assigns next revision; validates); `func (d *DB) LatestPlan(ctx) (plan.Plan, error)`; `func (d *DB) WaitForPlanAfter(ctx, rev int64) (plan.Plan, bool, error)` (LISTEN/NOTIFY `zyphron_plan`); `func (d *DB) CreateToken(ctx, kind string) (plain string, err error)` (stores sha256 only; kind ∈ {owner, agent}); `func (d *DB) CheckToken(ctx, plain, kind string) (bool, error)`; `func (d *DB) RecordAgentStatus(ctx, s AgentStatus) error`; `func (d *DB) Audit(ctx, actor, action string, detail any) error`.
- Schema `0001_init.sql`: `plan_revisions(revision bigserial pk, body jsonb not null, created_at)`, `tokens(id, kind, hash bytea unique, created_at, revoked_at)`, `agent_status(id pk default 1, revision bigint, body jsonb, reported_at)`, `audit_log(id, at, actor, action, detail jsonb)`.
- [ ] **Step 1: Failing integration tests:** `TestMigrateIdempotent` (twice → no error, version 1 once); `TestPutPlanAssignsIncreasingRevisions`; `TestPutPlanRejectsInvalid`; `TestWaitForPlanAfterWakesOnPut` (waiter returns within 1 s of a put); `TestTokensHashedAndChecked` (raw token not present in table; wrong kind → false; revoked → false).
- [ ] **Steps 2–5:** FAIL → implement → PASS → commit `feat(server): postgres store, migrations, plans and tokens`.

### Task 8: Server API and agent loop

**Files:**
- Create: `internal/server/api/api.go`, `internal/server/api/api_test.go`, `internal/agent/client.go`, `internal/agent/agent.go`, `internal/agent/agent_test.go`, `internal/cli/server.go`, `internal/cli/agent.go`, `internal/cli/plan.go`

**Interfaces:**
- Consumes: Tasks 2–7.
- Produces (HTTP, JSON):
  - `GET /healthz` → 200 `{"ok":true}`.
  - `GET /v1/agent/plan?after=<rev>&wait=<seconds≤60>` (agent token) → 200 plan with revision > after, or 204 after wait.
  - `POST /v1/agent/status` (agent token) body `{revision, result:{started,replaced,removed,errors}, observed_at}` → 204.
  - `PUT /v1/plan` (owner token) body plan → 201 `{"revision":N}`; 400 with validation error.
  - Errors: 401 missing/bad token (constant-time compare via hash lookup), 413 body > 1 MiB.
- Agent: `func Run(ctx, cfg Config) error` where `Config{ ServerURL, TokenFile, StatePath, Interval time.Duration, Runtime runtime.Runtime, Proxy ProxyApplier }`: on start load store; loop: long-poll server; on new valid plan with higher revision → save then apply; every `Interval` (default 15 s) reconcile last plan regardless of server state; report status best-effort.
- CLI: `zyphron server --db <url> --listen 127.0.0.1:7800`; `zyphron server init --db <url>` prints owner and agent tokens once; `zyphron agent --server http://127.0.0.1:7800 --token-file … --state …`; `zyphron plan apply -f plan.json --server … --token …`.
- [ ] **Step 1: Failing tests:** API (httptest + fake DB interface): `TestPlanRequiresAgentToken`, `TestPutPlanValidation400`, `TestLongPoll204AfterWait`, `TestBodyTooLarge413`. Agent (fakes): `TestAgentKeepsLastPlanWhenServerDown` (server returns errors → reconcile still runs on Interval with stored plan; a container removed from the fake runtime is recreated); `TestAgentIgnoresLowerRevision`; `TestAgentIgnoresInvalidPlanFromServer`.
- [ ] **Steps 2–4:** FAIL → implement → PASS.
- [ ] **Step 5: End-to-end integration test** `TestE2EPlanToContainers` (`//go:build integration`): Postgres container → server in-process → agent in-process against real Docker → `PUT /v1/plan` with one `traefik/whoami` container and a Caddy route → container running and reachable through Caddy within 30 s → stop the server → `docker rm -f` the whoami container → agent recreates it within 2 intervals.
- [ ] **Step 6:** commit `feat: server API, agent loop and CLI wiring`.

### Task 9: Backups with restic and the restore test

**Files:**
- Create: `internal/backup/restic.go`, `internal/backup/backup.go`, `internal/backup/backup_integration_test.go` (`//go:build integration`), `internal/cli/backup.go`

**Interfaces:**
- Produces: `type Target struct { Repo string; PasswordFile string; Env map[string]string }` (any restic repo URL: local path, `s3:…`, `sftp:…`); `func Run(ctx, rt runtime.Runtime, t Target, src Sources) (snapshotID string, err error)` where `Sources{ PostgresContainer, DBName, DBUser string; Paths []string }`: `pg_dump` via `docker exec` streamed into `restic backup --stdin --stdin-filename zyphron.sql` plus the paths, run in `restic/restic:0.18.1`; `func RestoreTest(ctx, rt, t Target) error`: `restic dump latest zyphron.sql` into a throwaway `postgres:17-alpine`, then `select count(*) from schema_migrations` ≥ 1, then remove it.
- CLI: `zyphron backup run|test|init` reading `/etc/zyphron/backup.yaml`.
- [ ] **Step 1: Failing integration tests:** `TestBackupAndRestoreTest` with a local repo in `t.TempDir()`; `TestRestoreTestFailsOnEmptyRepo`; `TestBackupFailsWithWrongPassword` (error mentions restic, no snapshot).
- [ ] **Steps 2–5:** FAIL → implement → PASS → commit `feat(backup): restic backups and automated restore test`.

### Task 10: Edge handover rehearsal

**Files:**
- Create: `deploy/edge-handover/handover.sh`, `deploy/edge-handover/rollback.sh`, `deploy/edge-handover/README.md`, `test/rehearsal/edge_handover_test.go` (`//go:build rehearsal`)

**Interfaces:**
- `handover.sh <new_http_port> <new_https_port>`: verifies the new Caddy answers on the alternate ports locally, inserts `iptables -t nat -I PREROUTING 1 -p tcp --dport 80 -j REDIRECT --to-ports <new_http_port>` (and 443), verifies through the public port, prints the rollback command. `rollback.sh` deletes exactly those rules. Both idempotent, `set -euo pipefail`, shellcheck clean.
- [ ] **Step 1: Rehearsal test:** start privileged `docker:29-dind` publishing a random host port to its :80; inside it run an "old" Caddy publishing :80 and a "new" Caddy on host network :8081, both answering with their identity; from the test process send continuous keep-alive requests (Go client, 50 rps) to the published port; run `handover.sh 8081 8444` inside dind; then `caddy stop` the old one (graceful); continue 10 s. **Assert: zero failed requests; responses switch from old to new identity.** Then run `rollback.sh` with the old Caddy restarted and assert again zero failures.
- [ ] **Steps 2–4:** run `go test -tags rehearsal ./test/rehearsal/...` → FAIL → implement scripts → PASS.
- [ ] **Step 5:** commit `feat(deploy): rehearsed zero-downtime edge handover`.

### Task 11: System components, release pipeline and installer skeleton

**Files:**
- Create: `deploy/system.yaml` (Postgres 17 and Caddy as plan containers with `art.zyphron.system=true`), `internal/agent/system.go` + test (agent merges system containers from `/etc/zyphron/system.yaml` with the server plan; system containers are reconciled even when no server plan exists), `deploy/systemd/zyphron-agent.service`, `.goreleaser.yaml`, `install.sh`, `.github/workflows/release.yml`
- [ ] **Step 1: Failing test** `TestSystemContainersAppliedWithoutServerPlan` and `TestPlanCannotOverrideSystemService` (a server plan container with the same `Service` as a system one is rejected with an error in Result).
- [ ] **Step 2–4:** FAIL → implement → PASS.
- [ ] **Step 5:** `goreleaser release --snapshot --clean` builds linux amd64/arm64, darwin amd64/arm64, windows amd64; `shellcheck install.sh`; `install.sh --dry-run` on the Mac prints the steps (detect OS/arch, download, verify checksum, install binary, install systemd unit, write `/etc/zyphron`) without executing.
- [ ] **Step 6:** commit `feat: system components, release pipeline and installer skeleton`.

### Task 12: Phase 0 verification

- [ ] `go test -race ./...` and `go test -tags integration ./...` pass locally; CI green on amd64 and arm64.
- [ ] Rehearsal test passes.
- [ ] `docs/DEVELOPMENT.md` documents how to run everything; `docs/ROADMAP.md` marks Phase 0 done; `docs/PROGRESS.md` updated.

## Deviations from the design (decided here)

- **Owner passkey login moves to Phase 1**, with the dashboard. Phase 0 has no UI;
  `zyphron server init` issues an owner API token instead.
- **The local replica is Docker-based** (integration tests + a dind rehearsal), not
  an Ubuntu VM. A VM rehearsal on Ubuntu 22.04 arm64 is added to the Phase 2 plan,
  before anything touches the production server.
