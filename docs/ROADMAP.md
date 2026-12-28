# Zyphron — Roadmap

Version 1 = phases 0–2. Status as of 2026-12-27: **Phases 0 and 1 done; Phase 2's tools built
(the first migration of a production server is next). First public release: v0.2.1**.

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
- Domains: wildcard `*.zyphron.example`, custom domains with verification.
- Email + dashboard notifications; resource rules; dashboard and CLI core.
- Self-deploy with the agent as keeper.
- A minimal outside-in check, so a whole-server outage is noticed from v1 on.
- Staging on a server behind its existing edge (one added site file,
  removable), since there is no second server.
- DNS providers, `sslip.io` quick start, `lite`/`full` profiles, first-run wizard.

**Done when:** a push deploys through a canary; a deliberately broken push is
rolled back automatically with an email showing why; Zyphron deploys itself.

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

**Done when:** every app on the first production server is served through Zyphron, its
stateful containers are adopted without a restart, nothing is managed by hand,
and a fresh amd64 and arm64 server can be installed with one command.

## Next, in this order (decided 2026-12-28)
Goal: after the install, the owner pushes code and reads the dashboard. No SSH, no
`htop`, no `docker logs`. Each step is its own pull request with tests and docs.
Status lives here: a step is ticked when it is on `main` and tested end to end.

**Phase 3 — Autopilot.** Rules, no AI, every decision explained. Built early
(2026-12-27): health checks that restart hung copies, incidents with timelines,
host upkeep checks, cleanup, the weekly report.

- [x] **3.1 Addresses.** Cloudflare is connected once, in the dashboard, with a token
  that may only edit the base domain's DNS. Zyphron makes the wildcard record and
  certificate. A new app asks for its subdomain and suggests the repository's name;
  names in use are refused. Custom domains get their record made when the token
  covers them, and are shown the record otherwise.
- [x] **3.2 Metrics history.** CPU, memory, disk, network and restarts per container
  and host; requests, errors and latency per app. Fine detail for a short time,
  hourly summaries for a year, in Zyphron's Postgres.
- [x] **3.3 See everything.** Live host and container pages, charts, app logs with
  search, for adopted containers too; the same in the CLI.
- [x] **3.4 SLOs and error budgets.** Targets per app, burn-rate incidents, releases
  that slow down or wait when the budget is low, recorded overrides, SLA reports.
- [x] **3.5 Autoscaling.** More copies under load, fewer when quiet, never with memory
  another app needs, never for databases or apps with volumes.
- [x] **3.6 Learning.** What is normal per hour of the week, what one copy can carry,
  limits from real use, slow leaks, which fixes work. The release strategy is picked
  by rule and quiet sites get test requests. Outages are left out, hard limits
  always win, every learned value can be seen and reset.
- [x] **3.7 Everything in the dashboard.** Backups, restore, import, email, tokens, cleaning
  the disk, a planned restart and a guided first setup.
- [x] **3.8 Plain-language summaries (optional).** A language model, such as Groq's,
  explains incidents, logs and reports and answers questions. It is off by default
  and can only read ([D20](DECISIONS.md)).
- [x] **3.9 Full monitoring, one switch.** OpenTelemetry, metrics storage,
  VictoriaLogs, Jaeger and Grafana, installed, connected and limited by Zyphron.
- [x] **3.10 Outside view.** A public status page; load tests and drills that end or
  freeze a copy, started only by the owner, in the dashboard and the CLI.
- [x] **3.11 Zyphron's own delivery** ([D22](DECISIONS.md)). Built before go-live.
  - *Following `main`* (an owner who controls the repository): a push that passes every check deploys
    itself: server, agent and Caddy, with no failed request and no lost job.
  - *Following releases* (everyone else): signed releases on a `stable` or `beta`
    channel, installed in a chosen maintenance window, from the dashboard, or only announced.
  - Both: signature and provenance checked before anything runs, the database backed up
    first, the new version tried next to the old one, automatic return to the old one,
    and database changes that the previous version can still work with.
  - CI proves it on every change: upgrade from the last release and back, under load,
    on amd64 and arm64, with the server killed at every step of the upgrade.
  - Caddy is replaced only when `deploy/caddy` changed, while a copy of the old one serves.

**Go-live on a first production server** (finishes phase 2): a full simulation first, then
stage by stage, each with the owner's yes. Needs 3.1 to 3.3 and 3.11; the rest can
follow on the running server.

**Phase 4 — Up to five servers**
- [ ] Rebuild a server from its backups with one command.
- [ ] Several servers in one dashboard; apps placed and moved between them.
- [ ] A standby that takes over.

Dropped (2026-12-28, [D19](DECISIONS.md)): "own AWS", that is managed databases,
buckets, functions and queues.
