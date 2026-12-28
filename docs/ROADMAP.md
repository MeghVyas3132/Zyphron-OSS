# Zyphron — Roadmap

Version 1 = phases 0–2. Status as of 2026-12-27: **Phases 0 and 1 done; Phase 2's tools built
(the migration on the reference server is next). First public release: v0.2.0**.

## Phase 0 — Foundation ✅ (2026-12-04)
- Licence and project hygiene (CONTRIBUTING, CODE_OF_CONDUCT, SECURITY).
- Go module, repo layout, CI on amd64 and arm64, tests.
- Release pipeline (signed builds for every platform) and installer skeleton.
- Local replica of the production server to rehearse everything (Docker-based for Phase 0; an Ubuntu 22.04 arm64 VM rehearsal comes before Phase 2).
- `zyphron agent`: reconcile loop, last-plan persistence, system components.
- `zyphron server`: Postgres state, node plans, owner API token (passkey login moves to Phase 1 with the dashboard).
- Caddy integration through the admin API.
- Off-server backups (restic) and an automated restore test.
- Edge handover rehearsed on the replica.

**Done when**, on the replica: the agent reconciles a plan, keeps enforcing it
while the server is stopped, state restores from backup, and the edge handover
shows zero failed requests under load.

## Phase 1 — Deploy, release, CI/CD
Split into three plans: **1a** projects, releases, analysis, rollback, notifications, CLI
(✅ 2026-12-04: canary, blue-green, rolling and recreate with automatic rollback and email,
proven end to end under load);
**1b** registry, builds, GitHub App, pipelines, previews (✅ 2026-12-04: a signed push
is tested, built with rootless BuildKit and released through a canary; a push broken
under load is rolled back with an email and a failed GitHub deployment; pull requests
get previews, proven end to end); **1c** domains and TLS, self-deploy, resource
rules, outside-in check, staging, profiles (✅ 2026-12-08: a custom domain is
served over HTTPS only once its DNS points at the server; Zyphron releases its
own server with zero failed requests, and a new server that cannot reach its
database is reverted by the agent with an email naming the error); **1d** the
dashboard (✅ 2026-12-27: landing page, passkey login, server-rendered pages that
update themselves, OpenAPI document).

- GitHub App, webhooks, pipelines (test → build → release), previews per PR,
  Check Runs and Deployments on GitHub.
- BuildKit builds, framework detection, Railpack fallback, zot registry with retention.
- Blue-green, canary, rolling; per-version analysis; automatic rollback; post-release watch.
- Domains: wildcard `*.zyphron.art`, custom domains with verification.
- Email + dashboard notifications; resource rules; dashboard and CLI core.
- Self-deploy with the agent as keeper.
- A minimal outside-in check, so a whole-server outage is noticed from v1 on.
- Staging on the reference server behind its existing edge (one added site file,
  removable), since there is no second server.
- DNS providers, `sslip.io` quick start, `lite`/`full` profiles, first-run wizard.

**Done when:** a push deploys through a canary; a deliberately broken push is
rolled back automatically with an email showing why; Zyphron deploys itself at
`zyphron.zyphron.art`.

## Phase 2 — Migration
Tools ✅ 2026-12-08 ([plan](plans/2026-12-08-phase-2-migration.md), [runbook](MIGRATION.md)): adopted
containers, their backups, services with volumes/networks/cron, `zyphron import compose` and
`import archive`, the k6 cutover check. The edge topology is
decided and the runbook passes on a replica VM (2026-12-26). Left: the migration on the server.

- Adopted containers: take over running stateful containers permanently, never restarting them.
- Edge topology: decide how Zyphron's Caddy is networked (host network, or DNAT
  to the container) so clients keep their real addresses, cover UDP/443 and
  IPv6, and rehearse the permanent step. Required before the handover below.
- Edge handover on the production server.
- Each existing app moved in with zero failed requests, measured from outside;
  the paying app last.
- Its cron jobs and backups moved into Zyphron; host cron and hand-managed
  Compose projects retired.

**Done when:** every app on the reference server is served through Zyphron, its
stateful containers are adopted without a restart, nothing is managed by hand,
and a fresh amd64 and arm64 server can be installed with one command.

## Later
Ordered by one question: would the owner of a small server otherwise need an
SRE for this?

- **Phase 3 — Autopilot:** rules, no AI, and every decision explained. Built
  early (2026-12-27): live health checks that restart hung copies, incidents
  with timelines, host upkeep checks, cleanup, the weekly report. In this order:
  1. autoscaling: more copies under load, fewer when quiet, never with memory
     another app needs;
  2. the release strategy picked from the app's traffic and setup;
  3. test requests during a release, so a site with few visitors is judged too;
  4. memory and CPU limits sized from real use;
  5. SLOs and error budgets that slow or hold releases;
  6. app logs in the dashboard and CLI, a guided first setup, a status page,
     tracing, stress and chaos testing.
- **Phase 4 — Up to five servers:** rebuild a server from its backups with one
  command, several servers in one dashboard, apps placed and moved between
  them, a standby that takes over.
- **Phase 5 — Own AWS:** managed databases, Garage buckets, scale-to-zero
  functions, NATS queues, cron UI, database branching.
