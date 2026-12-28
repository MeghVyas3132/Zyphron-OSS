# Phase 1a — Projects, Release Engine and Notifications Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [x]`) syntax for tracking.

**Goal:** The owner deploys an image to a project from the CLI. The agent releases it blue-green, by canary or rolling. Each step is judged against the stable version using per-version error rate and p95 latency from Caddy's access logs, with an automatic rollback on a breach. Every decision is emailed and recorded in an activity feed, with the numbers that caused it.

**Architecture:** The server stores projects, services and releases, and compiles them into the node plan. A plan service with a release carries both versions, the strategy and the thresholds. The agent runs the release as a persisted state machine, so a release continues while the server is down and survives an agent restart. Each version gets its own containers and upstream addresses. The agent sets the route weights in Caddy for every step, tails Caddy's JSON access log for per-version RED metrics, and reports events. The server turns events into feed entries and emails.

**Tech Stack:** Go 1.27, existing packages (`plan`, `agent`, `proxy`, `runtime`, `server/db`, `server/api`, `cli`), Caddy 2.11 access log to a file, net/smtp and the Resend HTTP API for email, mailpit (`axllent/mailpit`) for email tests.

**Spec:** [docs/design/2026-12-04-zyphron-design.md](../design/2026-12-04-zyphron-design.md) — §7.2, §7.3, §7.4 (all of it), §7.11 (email + feed), §7.12 (limits and admission only), §7.15, §9 Phase 1.

**Phase 1 is split into three plans** (each produces working software):
- **1a (this plan):** projects, releases, analysis, rollback, notifications, CLI.
- **1b:** zot registry with retention, BuildKit builds, framework detector, Railpack fallback, GitHub App and webhooks, pipelines (test → build → release), PR previews, Check Runs and Deployments.
- **1c:** domains and TLS (wildcard DNS-01, custom domains, on-demand `ask`), dashboard core and passkey login (design with the owner first), self-deploy and keeper, resource rules (OOM), minimal outside-in check, profiles and first-run wizard, the staging site file on the production server (owner gate).

## Global Constraints

- Everything from the Phase 0 plan's Global Constraints still holds (labels, managed-only, atomic state, DCO, no attribution, nothing touches the production server).
- Strategies: `blue-green` (default for 1 replica), `rolling` (default for >1 replica), `canary`, `recreate` (refused for a service with a route).
- Defaults (spec §7.4):
  - readiness: health passes 3 times in a row
  - blue-green: hold the old version 15 min
  - canary: steps 5 → 25 → 50 → 100, each held ≥ 2 min and ≥ 100 requests
  - abort when the new version's 5xx share is > max(1 %, 2 × stable), or its p95 is > 1.5 × stable p95 + 100 ms, over the step window
  - minimum 50 samples, otherwise wait up to 10 min, then promote on health alone and say so
  - post-release watch 10 min
  - keep 5 releases per service
- All durations and thresholds live in the plan, so tests use milliseconds.
- Each version's containers are named `<project>-<service>-<release id>-<n>`. Upstream dial addresses use the container name, never the shared service alias.
- Events are idempotent (`id` = release id + sequence number). The agent queues them on disk while the server is unreachable.
- Email: SMTP (STARTTLS or implicit TLS) or Resend API key, configured by the owner. No credentials in the repo, and tests use mailpit and httptest. Creating a Resend account is an owner gate.

## Review Focus

1. **Agent restarts mid-release** → it resumes from the persisted release state at the same step with the same weights; it never restarts at 0 % or jumps to 100 %. Test in Task 5.
2. **Server unreachable mid-release** → the release continues and rolls back on its own if needed; events are delivered when the server returns, exactly once. Test in Task 6.
3. **Access log lines without upstream/duration** (client aborted) or with unknown upstreams → skipped, never counted as errors, never crash the tailer; log rotation doesn't lose position. Test in Task 3.
4. **Too little traffic** → the step waits up to its limit, then promotes on health alone and the event says so. Test in Task 4.
5. **The stable version's container dies during a canary** → the release doesn't route 100 % to an unproven candidate silently: it records an incident event, keeps serving from whichever version is healthy, and rolls back to stable as soon as stable is healthy again if the candidate breached. Test in Task 5.

---

### Task 1: Plan format for services, versions and releases

**Files:**
- Modify: `internal/plan/plan.go`, `internal/plan/validate.go`, `internal/plan/plan_test.go`
- Create: `internal/plan/release.go`, `internal/plan/release_test.go`

**Interfaces:**
- Produces:
  ```go
  type Service struct {
      Project, Name string             // id = Project + "-" + Name
      Port       int                    // container port Caddy routes to
      Replicas   int                    // default 1
      Strategy   string                 // blue-green | canary | rolling | recreate
      Stable     *Version               // nil on first deploy
      Candidate  *Version               // nil when no release is in progress
      Release    *ReleasePolicy         // thresholds and timings
      Action     string                 // "" | promote | pause | resume | abort (manual controls, by revision)
  }
  type Version struct { ReleaseID string; Container Container; ReleaseCommand []string }
  type ReleasePolicy struct {
      CanarySteps []int; StepHold, BlueGreenHold, Watch, LowTrafficWait Duration
      MinRequests, MinSamples, ReadyPasses int
      MaxErrorRate, ErrorRateFactor, P95Factor float64; P95SlackMS int
  }
  func DefaultReleasePolicy() ReleasePolicy   // the Global Constraints values
  ```
  `Plan.Services []Service`. `Route.Upstreams[].Service` can name a plan `Service` id, and the agent expands it to version containers. `Duration` is a JSON string (`"2m"`).
- [x] **Step 1: Failing tests:**
  - `TestDefaultReleasePolicyMatchesSpec`: every Global Constraints value.
  - `TestValidateServices`: unique ids, port 1–65535, strategy enum, `recreate` refused for a routed service, canary steps strictly increasing and ending at 100, `Candidate` requires `Release`, the version container image is required.
  - `TestRouteMayReferenceService`.
  - `TestDurationJSONRoundTrip`.
- [x] **Steps 2–4:** FAIL → implement → PASS (`go test ./internal/plan/...`).
- [x] **Step 5:** commit `feat(plan): services, versions and release policies`.

### Task 2: Version containers with their own addresses

**Files:**
- Modify: `internal/runtime/docker.go` (aliases), `internal/agent/reconcile.go`
- Create: `internal/agent/versions.go`, `internal/agent/versions_test.go`

**Interfaces:**
- Produces:
  - `func versionContainers(s plan.Service, v plan.Version) []plan.Container`: replicas named `<project>-<service>-<release>-<n>`, service label `<project>-<service>`, plus label `art.zyphron.release=<release id>`.
  - `func (a *Agent) upstreams(route plan.Route, weights map[string]map[string]int) []plan.Upstream`: expands a service reference into one upstream per running version container, dialled by container name. `weights` is service id → release id → weight, split evenly across replicas.
  - The Docker network alias is the container name only. The shared service alias is removed, so two versions never share a DNS name.
- [x] **Step 1: Failing tests:**
  - `TestVersionContainerNamesAreUnique`.
  - `TestUpstreamsSplitWeightAcrossReplicas`: 90/10 over 2 and 1 replicas gives 45, 45, 10.
  - `TestUpstreamsSkipStoppedContainers`.
  - `TestPlainContainersStillReconcile`: Phase 0 behaviour is unchanged for `Containers`.
- [x] **Steps 2–4**, commit `feat(agent): per-version containers and upstreams`.

### Task 3: Access-log tailer and per-version RED windows

**Files:**
- Create: `internal/agent/metrics/tail.go`, `internal/agent/metrics/window.go`, tests for both.
- Modify: `internal/proxy/caddy_config.go` (`Options.AccessLogFile`: Caddy `logging.logs.zyphron_access.writer = {output: file, filename, roll_size_mb: 20, roll_keep: 3}`).

**Interfaces:**
- Produces:
  - `type Sample struct { Upstream string; Status int; Duration time.Duration; At time.Time }`.
  - `func Tail(ctx, path string, out chan<- Sample) error`. It follows the file across rotation (reopens when the inode changes or the size shrinks) and starts at the end of the file.
  - `type Window` (ring of samples per upstream with a max age) with `func (w *Window) Stats(upstreams []string, since time.Time) Stats`.
  - `type Stats struct { Requests, Errors5xx int; ErrorRate float64; P95 time.Duration }`.
- [x] **Step 1: Failing tests:**
  - `TestParseCaddyLine`: a real Caddy 2.11 access line captured in `testdata/`.
  - `TestSkipsLinesWithoutUpstream`.
  - `TestSkipsMalformedJSON`.
  - `TestTailFollowsRotation`: write, rename, create a new file, write; every new line is seen once.
  - `TestWindowP95`: known distribution gives the known p95.
  - `TestStatsAggregateReplicas`.
- [x] **Step 2: Integration** `TestCaddyAccessLogHasUpstream` (`integration`): real Caddy with `AccessLogFile` in a bind-mounted temp dir, a request through it, and the tailer sees the upstream `name:port`.
- [x] **Steps 3–5**, commit `feat(agent): caddy access log tailer and RED windows`.

### Task 4: Analysis rules

**Files:**
- Create: `internal/release/analysis.go`, `internal/release/analysis_test.go`

**Interfaces:**
- Produces: `func Judge(p plan.ReleasePolicy, stable, candidate metrics.Stats, waited time.Duration) Verdict`. `type Verdict struct { Decision string /* continue | wait | breach | promote-on-health */; Reason string }`. The reason contains the numbers ("candidate 5xx 4.2% > max(1%, 2×0.3%)").
- [x] **Step 1: Failing table test** `TestJudge`:
  - healthy → continue
  - 5xx above both the absolute and the relative limit → breach
  - 5xx 0.8 % with stable 0.1 % (relative ×8 but below the 1 % floor) → continue
  - p95 1.6 × stable + 150 ms → breach
  - p95 1.4 × → continue
  - samples < MinSamples and waited < LowTrafficWait → wait
  - samples < MinSamples and waited ≥ LowTrafficWait → promote-on-health
  - stable with 0 requests → compare against the absolute thresholds only (5xx ≤ 1 %, no latency rule)
- [x] **Steps 2–4**, commit `feat(release): analysis rules`.

### Task 5: Release state machine in the agent

**Files:**
- Create: `internal/release/machine.go`, `internal/release/state.go` (persisted at `/var/lib/zyphron/agent/releases/<service>.json`, atomic), `internal/release/machine_test.go`
- Modify: `internal/agent/agent.go` (calls the machine on every tick for services with a `Candidate`)

**Interfaces:**
- Consumes: `runtime.Runtime`, `runtime.Execer` (release command), `metrics.Window`, `Judge`, an injected `Clock`.
- Produces:
  - `type Machine struct{ ... }` with `func (m *Machine) Step(ctx, s plan.Service) (Weights map[string]int, events []Event, err error)`. It is called repeatedly, with no blocking waits.
  - Phases: `starting → ready → releasing(step i) → watching → promoted | rolled-back | aborted | paused`.
  - `type Event struct { ID, Service, Release, Kind, Message string; Numbers map[string]float64; At time.Time }`.
  - Kinds: `release.started`, `release.step`, `release.promoted`, `release.rolled_back`, `release.failed`, `release.paused`, `release.low_traffic`, `incident.stable_unhealthy`.
- Strategy behaviour per spec §7.4:
  - blue-green: one step to 100, old version kept for `BlueGreenHold`, then stopped (not removed).
  - canary: `CanarySteps`.
  - rolling: replicas one at a time, each passing readiness.
  - recreate: stop old, start new.
  - On the first deploy (no stable): readiness only, then 100.
- The release command runs as a one-off job from the candidate image before any traffic shifts; a non-zero exit fails the release and the stable version keeps 100 %.
- Manual actions from the plan apply once per revision: promote now, pause, resume, abort (back to stable).
- [x] **Step 1: Failing tests** (fake runtime, fake clock, fake window):
  - `TestBlueGreenHappyPath`
  - `TestCanaryWalksStepsAndHolds` (no step advances before `StepHold` and `MinRequests`)
  - `TestCanaryBreachRollsBack` (weights back to stable 100 within one Step; candidate containers stopped; event carries the numbers)
  - `TestPostReleaseWatchRollsBack`
  - `TestReleaseCommandFailureKeepsStable`
  - `TestCandidateNeverReadyFails`
  - `TestResumeAfterRestart` (persist mid-step, new Machine, same step and weights; Review Focus 1)
  - `TestManualPromotePauseAbort`
  - `TestRollingReplacesOneAtATime`
  - `TestRecreateRefusedForRoutedService`
  - `TestStableDiesDuringCanary` (Review Focus 5)
  - `TestFirstDeployHasNoAnalysis`
- [x] **Steps 2–4**, commit `feat(release): release state machine`.

### Task 6: Agent wiring: weights to Caddy, events to the server

**Files:**
- Modify: `internal/agent/agent.go`, `internal/agent/client.go`
- Create: `internal/agent/events.go` (disk queue `/var/lib/zyphron/agent/events/*.json`, delete on 2xx), `internal/agent/events_test.go`

**Interfaces:**
- Produces: `POST /v1/agent/events` with `[]release.Event`. The server answers 204 and ignores duplicate ids.
- The agent loop ticks releases every `Interval/5` (1 s minimum in production, any value in tests). It applies Caddy only when the computed config changes.
- [x] **Step 1: Failing tests:**
  - `TestEventsQueuedWhileServerDown` (server 500 → files on disk → server back → delivered once, files gone)
  - `TestWeightsReachProxy` (recording proxy sees 95/5 then 75/25 …)
  - `TestReleaseContinuesWithServerDown` (Review Focus 2)
- [x] **Steps 2–4**, commit `feat(agent): run releases, push weights, queue events`.

### Task 7: Server model and plan compiler

**Files:**
- Create: `internal/server/db/migrations/0002_projects.sql`, `internal/server/db/projects.go`, `internal/server/compile/compile.go`, `internal/server/compile/compile_test.go`, `internal/server/db/projects_integration_test.go`

**Interfaces:**
- Tables:
  - `projects(id, name unique, created_at)`
  - `services(id, project_id, name, port, replicas, strategy, policy jsonb, env jsonb, memory_mb, cpus, health jsonb)`
  - `releases(id text, service_id, image, status, created_at, finished_at, summary jsonb)`
  - `events(id text primary key, service_id, release_id, kind, message, numbers jsonb, at)`
  - `routes(service_id, host)`
- `func Compile(snapshot Snapshot, base Base) plan.Plan` (pure): base system networks, one `plan.Service` per service, stable = last promoted release, candidate = the release in progress, a route `<project>.<base domain>` for each service with a port (the first web service of a project gets the bare project name, the others `<service>-<project>`; names stay one label deep, spec §7.7).
- Admission (§7.12): `func Admit(snapshot, newService) error` refuses when the sum of memory limits would exceed the configured allocatable memory.
- [x] **Step 1: Failing tests:**
  - `TestCompileFirstDeploy`
  - `TestCompileReleaseInProgress`
  - `TestCompileHostnamesOneLabelDeep`
  - `TestAdmitRefusesOverMemory`
  - integration `TestProjectsCRUDAndEventsIdempotent`
- [x] **Steps 2–4**, commit `feat(server): projects, services, releases and plan compiler`.

### Task 8: API and CLI for deploys and manual controls

**Files:**
- Modify: `internal/server/api/api.go` (+ tests), `internal/cli/`
- Create: `internal/cli/deploy.go`, `internal/cli/releases.go`

**Interfaces:**
- API (owner token):
  - `POST /v1/projects`
  - `PUT /v1/projects/{p}/services/{s}`
  - `POST /v1/projects/{p}/services/{s}/deploy {image, strategy?}`, which creates a release and recompiles the plan
  - `GET /v1/projects/{p}/services/{s}/releases`
  - `POST /v1/projects/{p}/services/{s}/{promote|pause|resume|abort|rollback}` (rollback `{release}` redeploys a retained release)
  - `GET /v1/events?after=`
- Agent events update release status. Every state change recompiles the plan.
- CLI:
  - `zyphron deploy <project>/<service> --image …`
  - `zyphron releases <project>/<service>`
  - `zyphron promote|pause|resume|abort|rollback …`
  - `zyphron events --follow`
- [x] **Step 1: Failing tests:**
  - API: `TestDeployCreatesReleaseAndPlan`, `TestSecondDeployWhileReleasingIsRefused` (409 with the release in progress), `TestManualActionsBumpRevision`
  - CLI: `TestDeployCommand` (httptest)
- [x] **Steps 2–4**, commit `feat: deploy, releases and manual controls`.

### Task 9: Notifications: email and activity feed

**Files:**
- Create: `internal/notify/notify.go`, `internal/notify/smtp.go`, `internal/notify/resend.go`, `internal/notify/notify_test.go`, `internal/notify/smtp_integration_test.go`
- Modify: server wiring (events → notifier), `zyphron server` flags/env for mail settings (`ZYPHRON_SMTP_URL`, `ZYPHRON_RESEND_KEY_FILE`, `ZYPHRON_MAIL_FROM`, `ZYPHRON_MAIL_TO`)

**Interfaces:**
- `type Mailer interface { Send(ctx, Message) error }` with SMTP and Resend implementations. `func Render(e release.Event) Message`: the subject names the project, service and decision; the body lists the numbers and the timeline.
- Which events email by default (§7.11): `rolled_back`, `failed`, `incident.*`, and `promoted` (configurable). Every event goes into the feed.
- Delivery is retried with backoff, and failures are recorded in the feed. One email per release state change, never one per step.
- [x] **Step 1: Failing tests:**
  - `TestRenderRollbackShowsNumbers`
  - `TestResendRequest` (httptest checks the JSON body and the Bearer header from the key file)
  - `TestOnlyStateChangesEmail`
  - integration `TestSMTPDeliversToMailpit` (`axllent/mailpit`, read back through its API)
- [x] **Steps 2–4**, commit `feat(notify): email and activity feed`.

### Task 10: Phase 1a end-to-end

**Files:**
- Create: `test/e2e/release_integration_test.go`, `test/e2e/testdata/flaky/` (a tiny Go HTTP server image built in the test. `FAIL_RATE` env makes it return 500 at that rate; `VERSION` env is echoed)

**Steps:**
- [x] `TestE2ECanaryPromotes` (`integration`): Postgres, server, agent and Caddy as in Phase 0.
  - `zyphron deploy demo/web --image flaky:v1` → serves v1.
  - `deploy … flaky:v2 --strategy canary` with a 50 rps load generator and test timings (step hold 3 s, watch 3 s) → weights 5/25/50/100 observed → v2 serves 100 %.
  - Zero failed requests from the load generator other than the app's own 500s.
- [x] `TestE2EBrokenCanaryRollsBackAndEmails`:
  - `deploy … flaky:v3` with `FAIL_RATE=0.3` → breach at the first step → traffic back to v2 within one tick.
  - The mailpit inbox has one email whose body contains the candidate's 5xx rate and the threshold.
  - `zyphron releases` shows `rolled_back`.
- [x] Update `docs/PROGRESS.md`, `docs/DEVELOPMENT.md` (deploy walkthrough), `docs/ROADMAP.md`. Commit `test: phase 1a end-to-end canary and rollback`.

---

## Deviations from the design (decided here)

- **Analysis runs in the agent, not the server.** The spec already says the agent executes releases. Computing the metrics there too means a rollback never depends on the server being up.
- **Email is sent by the server.** While the server is down, events wait in the agent's queue, and the outside-in check (1c) covers a whole-server outage. Emailing from the agent would need mail credentials on every node.
- **Image retention (keep 5)** moves to 1b with zot. Until then the agent never deletes images, so there is no prune.
