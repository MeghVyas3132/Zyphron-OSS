# Zyphron — Roadmap

Version 1 = phases 0–2. Status as of 2026-12-04: **designing**.

## Phase 0 — Foundation
- Licence and project hygiene (CONTRIBUTING, CODE_OF_CONDUCT, SECURITY).
- Go module, repo layout, CI on amd64 and arm64, tests.
- Release pipeline (signed builds for every platform) and installer skeleton.
- Local replica of the production server (Ubuntu 22.04 arm64 VM) to rehearse everything.
- `zyphron agent`: reconcile loop, last-plan persistence, system components.
- `zyphron server`: Postgres state, node plans, owner login (passkey).
- Caddy integration through the admin API.
- Off-server backups (restic) and an automated restore test.
- Edge handover rehearsed on the replica.

**Done when**, on the replica: the agent reconciles a plan, keeps enforcing it
while the server is stopped, state restores from backup, and the edge handover
shows zero failed requests under load.

## Phase 1 — Deploy, release, CI/CD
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
- Adopted containers: take over running stateful containers permanently, never restarting them.
- Edge handover on the production server.
- Each existing app moved in with zero failed requests, measured from outside;
  the paying app last.
- Its cron jobs and backups moved into Zyphron; host cron and hand-managed
  Compose projects retired.

**Done when:** every app on the reference server is served through Zyphron, its
stateful containers are adopted without a restart, nothing is managed by hand,
and a fresh amd64 and arm64 server can be installed with one command.

## Later
- **Phase 3 — Own AWS:** managed databases, Garage buckets, scale-to-zero
  functions, NATS queues, cron UI, database branching.
- **Phase 4 — SRE layer:** incidents, SLOs and error budgets, status page, full
  outside-in monitoring, tracing, stress and chaos testing.
- **Phase 5 — High availability:** second node, multi-node agent, a
  rebuild-from-scratch drill.
