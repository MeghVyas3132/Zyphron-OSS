# Zyphron — Design

Date: 2026-12-04
Status: product locked by the owner; design under review
Repo: `Zyphron-OSS` (this repo). Domain: `zyphron.art`.

Marks used below: **(owner)** = decided by the owner. **(call)** = decided while
designing, may be overridden. **(builder)** = left to whoever builds it.

---

## 1. Intent

Zyphron is the owner's personal cloud: a self-hosted platform, written in Go,
that turns one (later two) Linux servers into something like Vercel + AWS with
an SRE team built in. It is the **single source of truth** for everything that
runs on the owner's Oracle Cloud server. **(owner)**

Why:
- Run the owner's live, paying projects reliably without hand-edited Compose
  files, Caddy files and crontabs. **(owner)**
- A portfolio piece that shows real infrastructure and SRE engineering, positioned
  as a "final boss" Coolify/Dokploy: their ease of deploying, plus automatic,
  rule-based production operations they do not have. **(owner)**

Pitch line: *Your own cloud, on your own server, with an SRE team built in.*

## 2. Who and where

- **One user: the owner.** No sign-ups, no other people's code. **(owner)**
- **Target server**: Oracle Cloud Always Free A1, Ubuntu 22.04, **aarch64**,
  2 OCPU, 11 GB RAM, a small root disk plus a large data disk (Docker's data root
  is already on the data disk), Docker 29.x, host firewall allowing only 22/80/443.
  The exact inventory (IP, containers, cron jobs, DNS) is kept privately by the
  owner, not in this public repo.
- **It already serves live production traffic with paying users.** Today it runs
  several hand-managed Docker Compose projects behind a Caddy 2 edge container
  that owns :80/:443:
  - a Next.js app with its own Postgres 17 and several cron jobs (the paying app),
  - two smaller web/API services (one image built by GitHub Actions and pulled by a cron job),
  - an S3-compatible object store,
  - a Prometheus + Grafana + node-exporter + cAdvisor monitoring stack,
  - a memory "ballast" container that keeps the instance from being reclaimed as idle.

  Their public hostnames live on `aexiz.in` and `shriemlabs.com` and must not change.
  Host cron jobs include a weekly `docker system prune -af`, which would break
  image-based rollback once Zyphron manages releases.
- **DNS**: `megh.tech` stays on its current provider, untouched. `aexiz.in` and
  `shriemlabs.com` are on Cloudflare (proxied). `zyphron.art` (bought 2026-12-04)
  is moving to Cloudflare. **(owner)**
- **Development machine:** owner's Mac, arm64 — same CPU architecture as the server.

## 3. Goals, non-goals, anti-goals

### Goals
1. **Deploy anything**: any language/framework, any Dockerfile, any Compose stack,
   monolith or microservices, pre-built images, static sites. **(owner)**
2. **Zyphron-run CI/CD**: a GitHub push or PR merge reaches Zyphron, which runs
   the tests, builds, deploys and reports back to GitHub. The owner writes no
   workflow files. **(owner)**
3. **Rule-based release safety**: blue-green, canary, rolling, load balancing,
   automatic rollback on health / error-rate / latency. No AI. **(owner)**
4. **Domains**: every project at `<project>.zyphron.art` by default; any number of
   extra domains on any domain the owner holds (megh.tech, aexiz.in,
   shriemlabs.com, …), owner adds the DNS record, Zyphron verifies and issues
   HTTPS. Existing apps keep their exact hostnames. **(owner)**
5. **Never leave the dashboard** (`zyphron.art`): deploys, domains, logs, metrics,
   rollbacks, tests. Server-level events and every automatic decision are
   **emailed and shown in the dashboard**. **(owner)**
6. **Zero downtime for everything Zyphron does**: deploys, rollbacks, config and
   domain changes, scaling, migrating the existing apps in. **(owner + call on wording, see §4)**
7. **"Own AWS"**: managed databases, S3-compatible buckets, scale-to-zero
   functions, queues, cache, cron, secrets, registry, logs/metrics/traces. **(owner)**
8. **SRE layer**: incidents, uptime and SLOs, status page, outside-in monitoring,
   stress testing with generated traffic, chaos testing. **(owner)**
9. **Resilience**: off-server encrypted backups with automated restore tests;
   rebuild the whole server from backups with one command; second free node later. **(owner accepted proposals)**
10. **Zyphron deploys Zyphron**, reachable at `zyphron.zyphron.art`. **(owner)**
11. **Everything in Go**, one binary. **(owner)**

### Non-goals
- Multi-tenancy, sign-ups, running other people's code. **(owner)**
- AI making operational decisions. **(owner)**
- Kubernetes, Swarm or Nomad. **(owner accepted)**
- Competing on the size of a one-click app catalog. Any Dockerfile/Compose app is
  the catalog. **(call)**
- Git providers other than GitHub in v1. **(call)**
- Depending on Cloudflare for anything beyond DNS records and certificates. **(owner)**

### Anti-goals (fails even if it "works")
- Zyphron causing an outage of a live app, at any point, including migration.
- Traffic depending on the Zyphron API/dashboard being up.
- A rollback that can't happen because the old image was deleted.
- Backups that exist but have never been restored.
- An automatic action the owner is not told about.
- Claiming 100% uptime. A single server cannot promise it; Zyphron measures and
  reports real uptime instead.

## 4. Constraints

- **Hardware**: 2 OCPU / 11 GB / ARM. Every component must have an arm64 image
  and a small footprint. Builds and CI must never starve live apps.
- **Always Free idle reclamation**: Oracle may reclaim A1 instances whose CPU,
  network and memory utilisation stay low over 7 days. Today a 2.6 GB memory ballast
  container handles this. Zyphron must keep the instance above the threshold
  (see §7.12).
- **Live paying traffic**: all migration steps are reversible and rehearsed on a
  local replica first. Nothing touches the server until Phase 0 is done and tested.
- **Uptime honesty**: "zero downtime" applies to changes Zyphron makes to
  stateless serving paths. Two things are explicitly *not* zero-downtime on a
  single node and must be scheduled and announced instead of hidden:
  (a) host reboots / Oracle maintenance; (b) restarting a single-instance stateful
  service (e.g. upgrading the paying app's Postgres). The second node (Phase 5) is the
  path beyond this.
- **No Cloudflare dependency**: Cloudflare is used only via a token scoped to
  `zyphron.art` Zone:DNS:Edit, for the wildcard certificate (DNS-01) and the
  optional per-project proxy switch.
- **Owner's attribution rule**: nothing Zyphron generates (commits, PR comments,
  check runs, docs) carries AI-tool attribution.

## 5. Approaches considered

| | Approach | Trade-off | Verdict |
|---|---|---|---|
| A | Keep everything TypeScript; API drives Docker/Caddy | fastest; API holds root via Docker socket; no one finishes a rollback if the API crashes; remote Docker for node 2 | rejected |
| B | TypeScript control plane + Go node agent | keeps dashboard/detector/builder; two languages | recommended at the time, not chosen |
| **C** | **Rewrite everything in Go** | one language, smallest RAM, strongest infra signal, matches owner's OTel/Go work; discards existing TS code; longer to first deploy | **chosen by the owner** |
| — | k3s + Argo Rollouts | ~1 GB RAM overhead; Zyphron becomes glue; riskier migration | ruled out |
| — | Docker Swarm (Dokploy's base) | no weighted traffic split, so no real canary | ruled out |
| — | Nomad | BSL licence since 2023 | ruled out |

C keeps B's key structural idea: a **control plane** that stores desired state and
a **node agent** that is the only thing touching Docker and Caddy. **(call)**

## 6. Product, as locked

Deploy · Zyphron CI/CD · Releases (blue-green / canary / rolling / auto-rollback /
load balancing) · Domains + HTTPS · Dashboard + CLI · Email + dashboard
notifications · Managed services (Postgres, MySQL/MariaDB, MongoDB, Valkey,
S3 buckets, functions, queues, cron, secrets, registry) · Observability (metrics,
logs, traces) · SRE (incidents, SLOs, status page, outside-in checks, stress,
chaos) · Backups + rebuild-from-scratch · Self-deploy · Second node.

## 7. Design

### 7.1 One binary, three roles **(call)**

`zyphron` (Go, single static binary, linux/arm64 + darwin/arm64 for the CLI):

| Role | Runs as | Does |
|---|---|---|
| `zyphron server` | a container, deployed by Zyphron itself (project `zyphron`) | dashboard, API, GitHub webhooks, CI/CD orchestration, scheduler, notifications, rules engine; owns Postgres state |
| `zyphron agent` | **systemd service on the host** (not a container, not managed by Zyphron's deploy pipeline) | the only process with Docker and Caddy access; reconciles desired state; health checks; traffic shifting; rollback execution; metrics; ballast; the **keeper** that upgrades/reverts the server |
| `zyphron` (CLI) | owner's Mac | talks to the server API with a token |

**Rule: traffic never flows through `zyphron server`.** Caddy and the app
containers keep serving if the server is down. The only exception is waking a
sleeping function (§7.9), which goes through the agent.

### 7.2 Desired state and reconciliation **(call)**

- Postgres (Zyphron's own instance) holds the spec: projects, services, releases,
  domains, routes, jobs, managed services, policies.
- On every change the server compiles a **node plan**: containers (image digest,
  env, limits, labels, networks, volumes, health check), Caddy routes with
  upstream weights, cron jobs, ballast target. Each plan has a monotonically
  increasing revision.
- The agent fetches plans from the server (watch/long-poll over a local Unix
  socket or loopback HTTPS with a token; mTLS when a second node exists), writes
  the last plan to disk (`/var/lib/zyphron/agent/plan.json`), reconciles, and
  reports observed state and events back.
- **If the server is unreachable, the agent keeps enforcing the last plan** and
  continues any release already in progress (§7.4).
- The agent manages **only** containers labelled `art.zyphron.managed=true`
  (plus explicitly adopted container IDs during migration, §8). It never touches
  anything else. This is what lets Zyphron coexist with the hand-run Compose
  projects during migration.
- **System components** (bootstrap set, from a static file `/etc/zyphron/system.yaml`,
  managed by the agent, not by the deploy pipeline): Caddy, Zyphron Postgres,
  zot registry, BuildKit daemon, OTel Collector, VictoriaLogs, Jaeger. The
  `zyphron server` container is special: deployed by the pipeline like any
  project, but its blue-green switch is executed and verified by the agent (§7.13).

### 7.3 Edge: Caddy **(owner accepted)**

- Caddy stays the front door. Zyphron ships a **custom Caddy build** (xcaddy,
  with `caddy-dns/cloudflare`) as a system component.
- The agent configures Caddy through its admin API (bound to loopback / a Unix
  socket only) and also persists the JSON config so a Caddy restart comes back
  with the same routes.
- Per route: hostnames → upstream pool with weights (`weighted_round_robin`),
  active + passive health checks, optional basic auth / IP allow-deny / rate limit,
  maintenance page, header rules (e.g. handling Cloudflare client-IP headers).
- Access logs are JSON and include the chosen upstream, status and duration
  (`log_append` with the `{http.reverse_proxy.upstream.hostport}` placeholder) —
  the agent consumes these for per-version metrics (§7.4). The server's current
  Caddy is v2.11.4, which has both `log_append` and `weighted_round_robin`
  (verified 2026-12-04). `log_append` fields can be missing when a client aborts
  the connection; the analysis must tolerate that.
- Existing certificates (the current edge's Caddy data volume) are reused so the edge handover
  causes no re-issuance.

### 7.4 Releases **(owner; mechanics are calls)**

Each service has a release strategy: `rolling` (default for multi-replica),
`blue-green` (default for single-replica web services), `canary`, `recreate`
(only for things that can't run twice, e.g. single-writer workers; never for
web-facing services).

Release flow (executed by the agent, driven by the plan):
1. Start the new version's containers alongside the old ones (weight 0).
2. Readiness gate: container health check + HTTP health path (configurable,
   default `/`, any non-5xx) must pass N times.
3. Optional `release` command (e.g. DB migrations) runs as a one-off container
   from the new image **before** traffic shifts; failure aborts the release. Owner
   is responsible for backward-compatible (expand/contract) migrations; the docs say so.
4. Shift traffic:
   - blue-green: 0 → 100 in one step, old version kept warm for a hold period
     (default 15 min) for instant switch-back.
   - canary: steps (default 5 → 25 → 50 → 100, each held ≥ 2 min and ≥ a minimum
     request count).
   - rolling: replace replicas one at a time, each passing readiness.
5. **Analysis at every step**, using per-version RED metrics the agent computes
   from Caddy access logs: error rate (5xx share) and p95 latency of the new
   version vs the stable version and vs absolute thresholds. Defaults **(call)**:
   abort if new 5xx rate > max(1%, 2× stable) or p95 > 1.5× stable + 100 ms, over
   the step window, with a minimum sample size; with too little traffic the step
   waits up to a limit, then promotes on health checks alone and says so.
6. Promote (old drained, kept stopped for rollback) or **roll back** (weights to
   stable, new containers stopped), then **notify by email + dashboard** with
   the numbers that caused the decision.
- **Post-release watch** (default 10 min): the same rules apply after 100%; a
  breach rolls back to the previous release automatically.
- **Manual controls**: promote now, pause, abort, roll back to any retained release.
- **Retention**: the last N (default 5) release images per service are pinned in
  zot and never garbage-collected. Replaces `docker system prune -af`.
- **Load balancing**: `replicas: N` → N containers in one upstream pool, health
  checked, unhealthy ones removed from rotation; optional sticky sessions (cookie).
- **Compose / microservices**: each service in a stack gets its own strategy; a
  stack release is a set of service releases ordered by dependencies; internal
  (non-HTTP) services use rolling/recreate with health gates.

### 7.5 CI/CD run by Zyphron **(owner)**

- **GitHub App**, created from the dashboard with GitHub's app-manifest flow (owner
  clicks through on GitHub; Zyphron stores the app's private key encrypted).
  Fine-grained per-repo access; no personal access tokens.
- Webhooks → `https://zyphron.art/api/github/webhook`, HMAC-verified, deduplicated
  by delivery ID.
- **Push to the deploy branch** (default: repo default branch) → pipeline:
  `checkout → test → build → push to zot → release (§7.4)`.
- **Pull request opened/updated** → `checkout → test → build → preview environment`
  at `pr-<n>-<project>.zyphron.art`; Zyphron posts the URL as a PR comment and a
  GitHub Deployment. **PR closed/merged** → preview torn down. A merge to the
  deploy branch is a push and deploys normally.
- **Status reporting**: GitHub Check Runs for test and build (with summary and a
  link to live logs in the dashboard), GitHub Deployment statuses for releases.
- **Tests**: commands from `zyphron.yaml` (`test:` steps, each with an image or
  using the build image); if absent, detected defaults per stack (`npm test`,
  `go test ./...`, `pytest`, …) when a test setup is detected; if none, the run
  continues with a "no tests" warning. Per-project switch "require passing tests".
  A failing test blocks the build and the deploy.
- **Execution**: on the same server, inside containers with no Docker socket,
  CPU/memory caps (defaults: 1 CPU, 2 GB), timeout, and `nice`/cgroup weight below
  live apps. Builds via **rootless BuildKit** with a cache on `/data`. Concurrency
  1 by default; a new push cancels a superseded run on the same branch.
- Live logs stream to the dashboard; history kept per run.
- **Other sources**: manual deploy from the dashboard/CLI, deploy a pre-built image
  (e.g. GHCR), optional image-watch (replaces today's image-pull cron job).
- **Zyphron's own repo**: uses GitHub Actions only until Zyphron can run its own
  pipeline (end of Phase 1); from then on Zyphron tests, builds and deploys
  itself. **(call)**

### 7.6 Builds **(call)**

Order of preference: `zyphron.yaml` build section → repo Dockerfile → Compose file
→ Zyphron's framework detector (Go port of the existing TS detector's rules:
Next.js, Nuxt, Remix, Astro, SvelteKit, Vite/static, Node, Bun, Django, Flask,
FastAPI, Rails, Laravel/PHP, Spring/Java, Go, Gin, Rust, …) → **Railpack**
fallback (Railway's Nixpacks successor; arm64 builds exist). All images built for `linux/arm64`. A base image without an arm64
variant fails early with a clear message.

### 7.7 Domains and TLS **(owner)**

- DNS for `zyphron.art` on Cloudflare: `zyphron.art` and `*.zyphron.art` → server
  IP, DNS-only by default.
- **Wildcard certificate** for `*.zyphron.art` via DNS-01 (Cloudflare token).
  Names stay one level deep (`pr-42-app.zyphron.art`, not `pr-42.app.zyphron.art`).
- `zyphron.art` = dashboard; project `zyphron` also answers at `zyphron.zyphron.art`.
- **Custom domains**: owner adds a hostname to a project; Zyphron shows the exact
  record (CNAME to `<project>.zyphron.art`, or A to the IP for apex domains),
  polls DNS until it resolves to the server (or to Cloudflare's proxy, detected),
  then issues a certificate (HTTP-01/TLS-ALPN via Caddy on-demand TLS with an
  `ask` endpoint that only allows registered hostnames). Several domains per project.
- **Cloudflare proxy switch** per project (for `*.zyphron.art` names): flips the
  orange cloud via API. When proxied, Zyphron trusts `CF-Connecting-IP` only from
  Cloudflare IP ranges. Default off. **(call, owner did not object)**
- Domain/certificate expiry is monitored and alerted.

### 7.8 Dashboard and CLI **(call)**

- Server-rendered by `zyphron server`: Go `html/template` or **templ**, **htmx**,
  Server-Sent Events for live logs, release progress and metrics. No Node at
  runtime. The current Next.js dashboard is the visual reference only. **(builder: exact UI library choices)**
- Login: one owner account, **passkey (WebAuthn)** + printed recovery codes;
  first-run setup token printed by `zyphron server` on first start.
- CLI: `zyphron login | deploy | logs | releases | rollback | promote | domains | env | db | exec`.
- Public API documented (OpenAPI), used by dashboard and CLI alike.

### 7.9 Managed services ("own AWS") **(owner; engines are calls)**

Each is a service template (image, volumes, health, backup hook, connection info
injected into linked projects as env vars):

| AWS analogue | Zyphron | Engine |
|---|---|---|
| RDS | databases | Postgres 17, MySQL/MariaDB, MongoDB, Valkey |
| S3 | buckets + access keys | **Garage** (active 2.x releases in 2026, arm64 images); one Garage instance, buckets/keys per project. MinIO was rejected: it stopped publishing free binaries/images in Oct 2025 |
| Lambda | functions | containers with **scale-to-zero**: route points at the agent's waker while asleep; first request starts the container and is proxied once ready; idle timeout stops it |
| SQS/SNS | queues, pub/sub | NATS JetStream |
| ElastiCache | cache | Valkey |
| EventBridge | cron | per-project schedules: run a command in a running service or a one-off container from the release image |
| Secrets Manager | env + secrets | AES-256-GCM encrypted in Postgres, versioned, master key `/etc/zyphron/master.key` (root, 0600), backed up offline by the owner |
| ECR | registry | **zot**, retention per §7.4 |
| ELB | load balancing | Caddy pools (§7.4) |

Database branching (copy a DB for testing) is a later item. **(call)**

### 7.10 Observability **(call)**

- **OTel Collector (contrib)** system component: receives OTLP from apps; tails
  container logs; ships metrics → **existing Prometheus** (OTLP receiver
  enabled), logs → **VictoriaLogs**, traces → **Jaeger v2**. Grafana (existing)
  for dashboards; the Zyphron dashboard embeds the important views.
- Zyphron injects `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_SERVICE_NAME`,
  `OTEL_RESOURCE_ATTRIBUTES` (project, service, release, version) into every container.
- **Honest scope** (correction to the pitch): logs, container metrics and HTTP
  RED metrics need **no code changes** for any app. **Traces** are automatic for
  stacks with zero-code instrumentation (Node, Python, Java, .NET) when the
  owner enables it per service; Go/Rust apps need the OTel SDK.
- The agent exports its own metrics (per-version RED, release state, ballast,
  reconcile health) on `/metrics`.

### 7.11 Notifications, incidents, SRE **(owner)**

- Channels: **email** (Resend API by default; generic SMTP supported) **and the
  dashboard** activity feed. **(call: Resend, since the old code used it)**
- Events: auto-rollback, release failed/succeeded (configurable), incident
  opened/resolved, health-check failures, resource decisions, OOM kills, disk /
  memory / CPU pressure, certificate or domain expiring, backup or restore-test
  failure, CI failure on the deploy branch, agent or server down.
- **Incident**: opened automatically by rules (service down, error-rate breach,
  outside-in check failing); timeline of signals and Zyphron's actions; resolved
  automatically when signals recover; one email per state change, not per signal.
- **Uptime / SLOs**: per-service availability and latency SLOs, error budgets,
  monthly report.
- **Status page**: `status.zyphron.art` (public, opt-in per project).
- **Outside-in**: **Gatus** on a free OCI AMD micro instance probes public
  endpoints and reports into Zyphron (and emails directly if the main server is
  unreachable).
- **Stress testing**: **k6** runs from the dashboard (target, rate, duration),
  with a server-wide guard that aborts the test if other services' health or
  host memory/CPU crosses limits.
- **Chaos**: kill a replica, inject latency, consume memory/CPU in a target
  container; Zyphron records detection and recovery time.

### 7.12 Resource management **(owner: rule-based, notify every decision)**

- Every container has memory and CPU limits (defaults by stack; overridable).
- **Admission control**: a deploy that would exceed allocatable memory is refused
  with an explanation.
- **OOM rule**: if a service is OOM-killed ≥ 3 times in 30 min and the host has
  headroom, raise its limit by one step (up to a per-service max) and notify;
  otherwise open an incident.
- **Ballast manager** (replaces the ballast container): keeps host memory utilisation above
  Oracle's idle threshold by holding `max(0, floor − real usage)`; shrinks
  automatically as real usage grows; released immediately under memory pressure.
  Oracle's docs (checked 2026-12-04) deem an Always Free instance idle when, over
  7 days, CPU p95 is below 20%; the docs also list network and, for A1, memory
  below 20%, and an instance is idle only when all apply — so holding memory
  above 20% is enough. **(builder: re-read the current Always Free doc before
  replacing the existing ballast container.)**

### 7.13 Self-deploy and the keeper **(owner idea; mechanics call)**

- `zyphron server` is project `zyphron`, built and released by Zyphron's own
  pipeline (blue-green). The agent executes the switch and checks the new server's
  health, API and its ability to reach Postgres; on failure it reverts to the
  previous server container and emails the owner.
- The agent itself is upgraded by `zyphron agent upgrade` (download, verify
  checksum/signature, atomic binary swap, systemd restart). Containers and Caddy
  keep running while the agent restarts.
- Zyphron Postgres schema migrations are expand/contract so the old and new server
  can run side by side during the switch.

### 7.14 Backups and disaster recovery **(owner accepted)**

- **restic** to **OCI Object Storage** (S3-compatible API, Always Free 20 GB),
  encrypted. What: Zyphron Postgres dump, `/etc/zyphron`, agent plan, Caddy cert
  storage, managed-database logical dumps, named volumes marked for backup.
  Schedules and retention per item; usage vs the 20 GB limit is shown and alerted.
- **Weekly automated restore test**: restore the latest DB dumps into throwaway
  containers and run a check query; failure = incident.
- The restic password and master key are shown to the owner once and must be
  stored offline; DR is impossible without them (the docs say so loudly).
- **`zyphron restore`** on a fresh Ubuntu arm64 VM: installs agent + system
  components, restores state, the agent reconciles every project. If the public
  IP is reserved and reattached, DNS needs no change.

### 7.15 Security **(call)**

- Only the agent (root / docker group) touches Docker; the server container has
  no Docker socket. CI/build containers have no socket either.
- Agent API on a Unix socket / loopback only.
- Public ports: 22 (key-only), 80, 443. Everything else loopback or internal
  Docker networks; per-project networks, opt-in links between projects.
- Webhook HMAC, CSRF protection, rate-limited login, audit log of every action
  (owner and automatic).
- Cloudflare token scoped to `zyphron.art` DNS only; GitHub App per-repo; all
  credentials encrypted at rest.
- No default passwords anywhere (the old repo had `zyphron_secret` /
  `admin@example.com` defaults).

### 7.16 Repo `zyphron.yaml` (optional) **(call; schema details builder)**

Name, services (build, run, port, health, replicas, resources, strategy and
canary steps, release command, cron, volumes), test steps, domains, env (refs
to secrets), preview settings. Compose files are imported into the same model.

## 8. Migrating the existing apps in (zero downtime)

Order **(call)**: edge handover → monitoring stack → object store → the two
smaller services → **the paying app last**. Every step is rehearsed on a local replica of the
server (Ubuntu 22.04 arm64 VM with the same Compose projects and dummy data).

1. **Edge handover.** Start Zyphron's Caddy with the existing site configs
   translated 1:1 (including per-site header rules and catch-all blocks)
   and the existing certificate storage, listening on alternate host ports. Switch
   ports 80/443 atomically with a firewall redirect rule (nftables/iptables
   PREROUTING to the new Caddy), verify, then stop the old edge container and
   normalise. Existing connections finish on the old Caddy. Rollback = delete the
   redirect rule. **(call; builder verifies this is gap-free under load, with OCI's
   host firewall, and documents the exact commands. The host's nat PREROUTING
   chain currently holds only Docker's jump, so a redirect inserted before it wins;
   the alternate ports are not reachable from outside because the INPUT chain
   rejects everything but 22/80/443.)**
2. **Stateless apps** (Grafana and the two smaller services): Zyphron creates the project
   with the same image, env and volumes, starts the new container on the edge
   network, Caddy shifts the hostname's upstream from old to new (blue-green),
   watch period, then the old Compose project is stopped and its directory archived.
3. **Stateful services** (the paying app's Postgres, the object store's data): **adopted in place**
   — the agent takes over the running container by ID without restarting it.
   Recreating them (e.g. upgrades, moving the object store to Garage) is a separate,
   scheduled and announced operation, because a single-instance stateful restart
   is not zero-downtime (§4).
4. **The paying app**: app via step 2, DB via step 3, its cron jobs become
   Zyphron cron jobs, its backup becomes a Zyphron off-server backup.
5. **Host cleanup**: host crontab emptied (the prune job and the image-pull job
   removed only once their replacements run), the ballast container replaced by
   the ballast manager.
- **Verification for every cutover**: a k6 run from outside the server hits the
  hostname throughout; the step passes only with zero failed requests.

## 9. Phases and done criteria

| Phase | Scope | Done when |
|---|---|---|
| **0. Foundation** | Go module and repo layout; Go CI (GitHub Actions) with tests; local replica VM; agent reconcile loop; system components; Postgres state; Caddy integration; owner login; off-server backups + restore test; edge handover rehearsed | on the replica: agent reconciles a hand-written plan, survives server down, restores from backup; edge handover gap-free under k6 |
| **1. Deploy + release + CI/CD** | GitHub App, pipelines, tests, builds, previews, zot, strategies, analysis + auto-rollback, domains + TLS, notifications (email + feed), resource rules, dashboard core, CLI, self-deploy + keeper | a push deploys via canary; a deliberately broken push is auto-rolled back with an email showing why; Zyphron deploys itself at `zyphron.zyphron.art` |
| **2. Migration** | §8 on the real server | every existing hostname served via Zyphron with zero failed requests during cutovers; host crontab empty; no hand-managed Compose project left |
| 3. Own AWS | managed DBs, Garage buckets (existing object store → Garage), functions, queues, cron UI, DB branching | — |
| 4. SRE layer | full incidents, SLOs, status page, Gatus, tracing, stress, chaos | — |
| 5. High availability | second free A1 node, multi-node agent, rebuild-from-scratch drill | — |

**Version 1 = Phases 0–2.** **(call)**

## 10. Repo layout **(call; details builder)**

- Go module at the repo root: `cmd/zyphron`, `internal/...` (server, agent, cli,
  plan, release, ci, github, caddy, docker, build, detect, domains, notify, backup,
  …), `web/` (templates, static assets), `deploy/` (system.yaml, systemd units,
  custom Caddy build), `docs/`.
- The old TypeScript (`backend/`, `frontend/`, `cli/`, `landing/`, `helm/`,
  compose files) stays read-only as reference until each part is replaced, then
  is deleted. The TS detector's rules are ported, not wrapped.

## 11. Left to the builder

Go libraries (HTTP router, Postgres access e.g. pgx/sqlc, job queue e.g. River on
Postgres — no Redis or Kafka), templ vs html/template, Tailwind via standalone CLI
or plain CSS, exact `zyphron.yaml` schema, default thresholds tuning, Grafana
dashboard contents, k6 script shapes, test strategy per package (unit + Docker
integration tests on the replica VM), plan wire format.

## 12. Risks

- **Scope**: this is a multi-month build for one person. Phases 0–2 are the
  committed v1; everything else waits.
- **2 CPUs**: CI + BuildKit + live apps contend. Mitigated by caps, concurrency 1,
  and cgroup weights; watch build times.
- **Edge handover** is the riskiest single step; it is rehearsed and reversible.
- **Garage, VictoriaLogs, zot** are younger projects than their famous
  counterparts; each is replaceable behind Zyphron's own interfaces.
- **Oracle idle reclamation** rules can change; the ballast manager is configurable.

## 13. Review notes (2026-12-04)

A builder read this design cold. Their questions, sorted:

**Settled by facts or by the designer (calls):**
- *Off-server backup size vs the 20 GB free tier*: measured 2026-12-04, the paying
  app's database is ~41 MB and the object store ~0.5 MB, so restic to OCI Object
  Storage fits the free tier with large margin. No paid storage needed.
- *Outside-in alerting in v1*: a minimal external check (Gatus on a separate free
  instance, probing `zyphron.art` and each public hostname, emailing directly)
  moves into Phase 1, so a whole-server outage is noticed from v1 on. **(call)**
- *Builds of the migrated apps*: Phase 2 only requires that existing apps are
  served and released through Zyphron. Each app starts from its current image
  (watching the registry where CI already builds it); moving an app's build into
  Zyphron's own pipeline happens per app afterwards. **(call)**

**Open, for the owner (they change the plan):**
1. Where Phase 1 runs before the edge handover, since GitHub webhooks and
   `*.zyphron.art` need a public endpoint (a second free A1 instance as staging,
   later the HA node, is the proposed answer).
2. Whether one short, announced restart of the stateful containers (the paying
   app's Postgres, the object store) is acceptable during migration, or whether
   they must stay adopted in place indefinitely.
3. Whether Zyphron is only the owner's platform or installable by others (amd64
   builds, an installer, configurable domain/DNS provider, setup docs, and a licence).
4. Which existing apps carry paying traffic or outside users (sets the
   migration order and care per cutover).
