# Phase 1b — Registry, Builds, Pipelines and GitHub Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A push to a repo's deploy branch runs a pipeline on the server: checkout → test → build → push to the local registry → release (Phase 1a engine). A pull request gets a preview at `pr-<n>-<project>.<domain>`, and GitHub shows Check Runs, Deployments and the preview link. A broken push is rolled back automatically, and the email says why.

**Architecture:**
- The server owns pipelines (runs, steps, logs) and talks to GitHub as a GitHub App (JWT, then installation tokens).
- It fetches a commit's source as a tarball into `/var/lib/zyphron/builds/<run>/src` and decides how to build it: `zyphron.yaml`, then Dockerfile, then the framework detector, then Railpack.
- Builds go to a rootless BuildKit daemon (a system component) over its Unix socket, and the image is pushed to zot (a system component on loopback).
- Test steps are jobs: the server queues them, and the agent (the only process touching Docker, §7.15) runs them in capped containers with no Docker socket, streaming their logs back.
- Release reuses `CreateRelease` and the plan compiler from 1a.

**Tech Stack:**
- Go 1.27 and the existing packages.
- `github.com/moby/buildkit/client` (llb and Dockerfile frontend through the gateway).
- zot (`ghcr.io/project-zot/zot-linux-<arch>`) and `moby/buildkit:<v>-rootless`.
- Railpack, as a BuildKit frontend image.
- `github.com/golang-jwt/jwt/v5` for App JWTs.
- Plain `net/http` for the GitHub REST API, with tests against httptest.

**Spec:** [docs/design/2026-12-04-zyphron-design.md](../design/2026-12-04-zyphron-design.md): §7.5, §7.6, §7.15, §7.16, §7.4 (retention: keep 5), §9 Phase 1.

## Global Constraints

- Everything in the Phase 0 and 1a Global Constraints still holds.
- **No Docker socket** anywhere but the agent. Both the server and the BuildKit daemon run without one, and so do test jobs.
- **Jobs and builds are capped:**
  - jobs default to 1 CPU, 2 GB memory and a 20-minute timeout, and run below live apps (cgroup `cpu.weight` 50);
  - builds default to a 30-minute timeout.
- **Concurrency is 1 by default.** A new push on a branch cancels that branch's superseded run.
- **Credentials are encrypted at rest**, with AES-256-GCM under a key file (`/etc/zyphron/secrets/master.key`, mode 0600, made by `server init`). This covers the GitHub App private key, the webhook secret and env secrets. Nothing secret goes in argv, logs or the plan except app env, which is the app's own.
- **Webhooks:**
  - HMAC-SHA256 verified with a constant-time compare;
  - deduplicated by `X-GitHub-Delivery`;
  - bodies capped at 25 MB;
  - only `push`, `pull_request`, `installation` and `installation_repositories` are acted on.
- **Images are named `127.0.0.1:5000/<project>/<service>:<short sha>`.** zot listens on loopback only.
- **Retention:** keep the 5 newest promoted releases per service, plus any running ones. Older tags are deleted, then zot's GC runs.
- **Builds target the host's architecture.** A base image without a variant for it fails early, naming the image.
- **Previews:**
  - at most 3 per project, by default;
  - 256 MB memory each, by default;
  - host `pr-<n>-<project>.<domain>`, one label deep;
  - torn down when the PR is closed;
  - never promoted to production.
- **Owner gates (never automated):**
  - creating the GitHub App (manifest flow: the owner clicks through on GitHub);
  - installing it on repos;
  - public DNS for the webhook URL.
- **Tests never call GitHub:** they use an httptest fake of the API endpoints used.

## Review Focus

1. **Hostile source trees**: a tarball with `../` paths, absolute paths, symlinks out of the tree, device files or 10 GB of zeros is refused, and nothing is written outside the run directory. Tested in Task 3.
2. **Webhook replay and forgery**: a bad signature gets 401, and a replayed delivery ID gets 200 and does nothing. A push to a non-deploy branch or an unlinked repo does nothing, and a ping is answered. Tested in Task 8.
3. **A superseded run is cancelled mid-step**: its test container and BuildKit solve are stopped. It never releases, and its partial image is never tagged as a release. Tested in Task 7.
4. **The server restarts mid-pipeline**: runs that were in progress are marked `interrupted` (never resumed half-way), and GitHub statuses are set to failure with the reason. Tested in Task 7.
5. **The registry is full or GC races a pull**: retention never deletes an image that a running version or the previous stable uses. Tested in Task 2.

---

### Task 1: Secrets at rest

**Files:** `internal/secret/secret.go` (+ test), `internal/server/db/migrations/0005_secrets.sql`, `internal/server/db/secrets.go`, `internal/cli/server.go` (init writes the master key)

**Interfaces:**
- `secret.Box`:
  - `Load(path string) (*Box, error)`;
  - `Seal(plain []byte) ([]byte, error)`;
  - `Open(sealed []byte) ([]byte, error)`.
  The format is version byte, nonce, then AES-256-GCM ciphertext, with the key id as additional data.
- `DB.PutSecret(ctx, name string, sealed []byte)`, `DB.Secret(ctx, name)`.

- [x] Failing tests: `TestSealOpenRoundTrip`, `TestOpenRejectsTamperedOrWrongKey`, `TestLoadRefusesWorldReadableKey`, `TestInitWritesMasterKeyOnce`.
- [x] Implement; commit `feat(secret): encrypted secrets at rest`.

### Task 2: zot registry and retention

**Files:** `deploy/system.yaml` (zot), `internal/registry/registry.go` (+ tests, integration test), server wiring

**Interfaces:**
- `registry.Client{Base string}`:
  - `Tags(ctx, repo) ([]string, error)`;
  - `Delete(ctx, repo, tag) error` (resolves the digest, then `DELETE /v2/<repo>/manifests/<digest>`).
- `Retain(ctx, c, keep map[string][]string)`: deletes every other tag. `keep` holds the tags of the 5 newest promoted releases plus running and candidate ones.
- zot's config enables `storage.gc` and `delete`, and listens on `127.0.0.1:5000`.

- [x] Failing tests: `TestRetainKeepsNewestFiveAndRunning`, `TestRetainNeverDeletesPreviousStable`, and integration `TestZotPushDeleteGC` (real zot; push with `crane`-style HTTP from the test).
- [x] Implement; the release outcome hook runs retention after each promotion. Commit `feat(registry): zot and image retention`.

### Task 3: Source checkout

**Files:** `internal/source/source.go` (+ tests)

**Interfaces:**
- `Fetch(ctx, r io.Reader, dir string, limits Limits) error`. It extracts a gzip tarball (GitHub's `tarball` format: one top-level directory, stripped).
- `Limits{MaxBytes: 2 GiB, MaxFiles: 200k}`.
- It refuses absolute paths, `..`, links pointing outside `dir`, and devices or FIFOs.
- `LocalGit(ctx, repoPath, ref, dir)` exists for tests and self-hosted repos without GitHub (it runs `git archive`).

- [x] Failing tests: `TestFetchStripsTopDirectory`, `TestFetchRefusesTraversal`, `TestFetchRefusesEscapingSymlink`, `TestFetchStopsAtSizeLimit`, `TestFetchRefusesDevices`.
- [x] Implement; commit `feat(source): safe checkout of a commit's tarball`.

### Task 4: Build detection and `zyphron.yaml`

**Files:** `internal/build/detect.go`, `internal/build/zyphronyaml.go`, `internal/build/testdata/<stack>/…` (+ tests)

**Interfaces:**
- `Detect(dir string) (Spec, error)`. The order is `zyphron.yaml` build section → `Dockerfile` → framework rules → Railpack.
- `Spec{Kind: "dockerfile"|"generated"|"railpack", Dockerfile []byte, Context string, Port int, Tests [][]string, TestImage string}`.
- The framework rules port the legacy detector (`backend/src/services/detector/index.ts`):
  - JavaScript: Next.js, Nuxt, SvelteKit, Vite/static, Express, Fastify, NestJS, Bun;
  - Python: Django, Flask, FastAPI;
  - Go;
  - with npm, pnpm, yarn and bun lockfiles.
  Each produces a generated multi-stage Dockerfile with pinned base images.
- Default tests per stack: `npm test` (if a test script exists), `go test ./...`, `pytest` (if tests exist).
- `zyphron.yaml`:
  - schema: name, services (build, port, health, replicas, resources, strategy, canary steps, release command), test steps, env refs, preview settings;
  - unknown keys are an error with the line number.
- Compose import is deferred to Phase 2 (adoption needs it there); ledger it.

- [x] Failing tests: one `TestDetect<Stack>` per stack over the testdata trees; also `TestZyphronYamlOverridesDetection`, `TestZyphronYamlUnknownKeyNamesLine`, `TestNoTestsWarns`.
- [x] Implement; commit `feat(build): detect how to build a repo`.

### Task 5: BuildKit builder

**Files:** `deploy/system.yaml` (rootless buildkitd, cache volume, socket in `/run/zyphron/buildkit`), `internal/build/buildkit.go` (+ integration test)

**Interfaces:**
- `Builder{Addr string}.Build(ctx, spec Spec, srcDir, image string, logs io.Writer) (digest string, err error)`:
  - solves with the Dockerfile frontend (or the Railpack frontend image);
  - pushes to zot;
  - streams vertex logs as lines;
  - cancels the solve on ctx;
  - times out at 30 minutes.
- `CheckArch(ctx, spec)` reads the base images' manifests and fails with `base image X has no linux/<arch> variant`.

- [x] Failing tests:
  - integration `TestBuildPushesToZot`, with real buildkitd and zot, and the app from `test/e2e/testdata/flaky` given a Dockerfile;
  - `TestBuildCancelStopsSolve`;
  - `TestCheckArchRefusesMissingVariant`, with an httptest registry.
- [x] Implement; commit `feat(build): rootless BuildKit builds pushed to zot`.

### Task 6: Agent jobs (tests run here)

**Files:** `internal/server/db/migrations/0006_jobs.sql`, `internal/server/db/jobs.go`, `internal/server/api/jobs.go`, `internal/agent/jobs.go` (+ tests)

**Interfaces:**
- **Server:**
  - `GET /v1/agent/jobs?wait=` (long poll; claims one job);
  - `POST /v1/agent/jobs/{id}/logs` (append chunks);
  - `POST /v1/agent/jobs/{id}/result {exit_code, error}`;
  - `POST /v1/jobs/{id}/cancel` (owner; the agent sees `cancelled` on its next log post and stops the container).
- **Job:** `{id, image, cmd, workdir, source_dir (bind, read-write copy), env, cpus, memory_mb, timeout}`.
- **Agent:**
  - runs the job with `runtime.RunJob`, extended with mounts, limits and a cgroup weight;
  - never mounts the Docker socket;
  - removes the container afterwards.

- [x] Failing tests: `TestAgentRunsJobAndStreamsLogs`, `TestJobTimeoutKillsContainer`, `TestCancelledJobStops`, `TestJobHasNoDockerSocket` (integration: the job runs `test ! -e /var/run/docker.sock`), `TestOnlyOneAgentClaimsAJob`.
- [x] Implement; commit `feat: test jobs run by the agent`.

### Task 7: Pipelines

**Files:** `internal/server/db/migrations/0007_pipelines.sql`, `internal/pipeline/pipeline.go` (+ tests), `internal/server/api/pipelines.go`, `internal/cli/runs.go`

**Interfaces:**
- **Tables:**
  - `runs(id, project, service, trigger, ref, sha, branch, pr, status, created_at, finished_at)`;
  - `steps(run_id, name, status, started_at, finished_at, log_ref)`;
  - `run_logs(run_id, step, seq, chunk)`.
- **Runner:**
  - `checkout → test (each test step a job) → build → release` (`CreateRelease` with the pushed image);
  - steps are `queued | running | passed | failed | skipped | cancelled | interrupted`;
  - "require passing tests" is a per-service setting; without tests the run warns and continues;
  - a new run on the same project and branch cancels the older one;
  - at server start, runs still `running` become `interrupted`.
- **API:**
  - `POST /v1/projects/{p}/services/{s}/runs {ref}` (manual, from a linked repo or a local path when allowed);
  - `GET /v1/runs?project=`;
  - `GET /v1/runs/{id}`;
  - `GET /v1/runs/{id}/logs?after=` (follow).
- **CLI:** `zyphron runs`, `zyphron logs <run> --follow`, `zyphron run <project>/<service> --ref`.

- [x] Failing tests: `TestPipelineRunsStepsInOrder` (fakes for source, jobs, builder and releaser), `TestFailingTestBlocksBuildAndDeploy`, `TestNoTestsWarnsAndContinues`, `TestNewPushCancelsSupersededRun`, `TestRestartMarksRunsInterrupted`, `TestCancelledRunNeverReleases`.
- [x] Implement; commit `feat(pipeline): checkout, test, build, release`.

### Task 8: GitHub App and webhooks

**Files:** `internal/github/app.go`, `internal/github/webhook.go`, `internal/github/client.go` (+ tests, httptest fake GitHub), `internal/server/api/github.go`, `internal/cli/github.go`

**Interfaces:**
- **Manifest flow:**
  - `GET /v1/github/manifest` returns the manifest: permissions `contents:read`, `checks:write`, `deployments:write`, `pull_requests:write`, `metadata:read`; events `push`, `pull_request`, `installation`, `installation_repositories`;
  - `GET /api/github/callback?code=` exchanges the code (`POST /app-manifests/{code}/conversions`) and stores the app id, the sealed private key and the sealed webhook secret.
  - `zyphron github setup` prints the URL the owner opens. Creating the app is an owner gate.
- **App auth:** RS256 JWT (10-minute expiry, `iat` minus 60 s). Installation tokens are cached until 5 minutes before they expire.
- **Webhook:** `POST /api/github/webhook`:
  - HMAC check, delivery dedup table, 25 MB cap;
  - `push` to the deploy branch of a linked repo → run;
  - `pull_request` opened/synchronize/reopened → preview run; closed → teardown.
- **Linking:** `PUT /v1/projects/{p}/services/{s}/repo {repo, branch}`, and `zyphron services link`.
- **Fetch:** `GET /repos/{o}/{r}/tarball/{sha}`, with redirects followed (headers dropped across hosts) and streamed into `source.Fetch`.

- [x] Failing tests: `TestWebhookRejectsBadSignature`, `TestWebhookDeduplicatesDelivery`, `TestPushToDeployBranchStartsRun`, `TestPushToOtherBranchIgnored`, `TestManifestConversionStoresSealedKey`, `TestInstallationTokenCached`, `TestJWTClaims`.
- [x] Implement; commit `feat(github): app, webhooks and checkout`.

### Task 9: GitHub status: Check Runs, Deployments, PR comment

**Files:** `internal/github/status.go` (+ tests), pipeline hooks

**Interfaces:**
- One Check Run each for `zyphron/test` and `zyphron/build`: created `in_progress`, completed with a conclusion, a summary (failing step, last 50 log lines) and a `details_url` to the run logs.
- A Deployment per release (`environment: production` or `pr-<n>`). Its statuses follow the release outcome (`in_progress` → `success`/`failure`, with the event message as the description).
- One preview comment per PR, edited in place: `Preview: https://pr-<n>-<project>.<domain>`.
- Failures to report are retried and recorded in the feed. They never fail the run.

- [ ] Failing tests: `TestCheckRunLifecycle`, `TestDeploymentStatusFollowsRollback`, `TestPreviewCommentEditedNotDuplicated`, `TestStatusFailureDoesNotFailRun`.
- [ ] Implement; commit `feat(github): check runs, deployments and preview links`.

### Task 10: Preview environments

**Files:** `internal/server/compile` (preview services), `internal/server/db/migrations/0008_previews.sql`, pipeline hooks (+ tests)

**Interfaces:**
- A preview is a service instance with the identity `<project>-pr<n>-<service>` and the host `pr-<n>-<project>.<domain>`.
- It uses the `recreate` strategy (unrouted while it starts), its own env overrides from `zyphron.yaml` preview settings, and 256 MB.
- At most 3 per project: the oldest is torn down, with a feed event. Teardown removes its containers, route and tags.

- [ ] Failing tests: `TestPreviewHostOneLabelDeep`, `TestPreviewLimitEvictsOldest`, `TestPRClosedTearsDown`, `TestPreviewNeverTouchesProduction`.
- [ ] Implement; commit `feat: pull request previews`.

### Task 11: Phase 1b end-to-end

**Files:** `test/e2e/pipeline_integration_test.go`

- [ ] `TestE2EPushDeploysThroughCanary` (`integration`). It runs Postgres, server, agent, Caddy, zot, buildkitd, Mailpit and a fake GitHub (httptest, serving tarballs from a local git repo, recording check runs and deployments).
  - Signed push webhook for commit 1 → tests pass → built → v1 serves.
  - Push 2 → canary → promoted.
  - Push 3 has a failing handler at 30%: its tests pass (it is broken only under load), the canary breaches, it rolls back and an email shows why. The fake GitHub has the deployment status `failure` with the 5xx rate.
- [ ] `TestE2EPullRequestPreview`: a PR webhook → preview at `pr-7-demo.e2e.test` → a comment with the URL → PR closed → preview gone.
- [ ] Update `docs/PROGRESS.md`, `docs/DEVELOPMENT.md`, `docs/ROADMAP.md`, `docs/INSTALL.md` (GitHub App setup steps for the owner). Commit `test: phase 1b end-to-end pipelines`.

---

## Deviations from the design (decided here)

- **Test jobs run in the agent, not a separate CI worker.** §7.15 keeps Docker access in the agent alone, and the agent already has `RunJob`.
- **Compose import moves to Phase 2.** Adopting the existing Compose projects (§7.17) is where it is needed, and its rules come from those real files.
- **Image-watch (polling a registry for new tags)** moves to 1c with the self-deploy keeper, which needs the same mechanism.
