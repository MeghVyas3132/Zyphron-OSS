# Zyphron — Product Requirements

Status: **locked** (2026-12-04). Implementation: Go rewrite, not shipped yet.
Full design: [design/2026-12-04-zyphron-design.md](design/2026-12-04-zyphron-design.md).
The requirements for the earlier TypeScript version are in [legacy/PRD.md](legacy/PRD.md).

## 1. Product

Zyphron is a self-hosted platform that turns one (later two) Linux servers into a
personal cloud: Vercel-style deploys, AWS-style managed services, and the
production operations an SRE team would do, automated by rules (no AI).

Pitch: *Your own cloud, on your own server, with an SRE team built in.*

It is the **single source of truth** for the server it runs on: every app,
domain, job and setting is created and changed through Zyphron, never by hand.

## 2. User

One owner, who runs their own live projects, including ones with paying users,
on a single Oracle Cloud Always Free ARM server. No sign-ups and no other
people's code.

## 3. Jobs to be done

1. Ship any project by pushing to GitHub, without writing CI workflows.
2. Release without fear: a bad version never reaches everyone and never stays live.
3. Give a project any domain, with HTTPS, without touching a proxy config.
4. Know when something is wrong, and what Zyphron already did about it, without
   watching dashboards.
5. Get databases, buckets, queues, functions and cron without a cloud bill.
6. Survive the loss of the server.

## 4. Requirements

### 4.1 Deploy
- Any language/framework, Dockerfile, Docker Compose stack, pre-built image or static site.
- Monolith and microservices (multi-service stacks deployed and versioned together).
- All builds for `linux/arm64`; a clear early error when a base image has no arm64 variant.
- Optional `zyphron.yaml` in the repo describes build, run, health, scaling,
  strategy, tests, cron, domains and env.

### 4.2 CI/CD run by Zyphron
- GitHub App created from the dashboard; per-repo access.
- Push to the deploy branch → test → build → release.
- Pull request → test → build → preview at `pr-<n>-<project>.zyphron.art`; torn
  down on close.
- Results reported to GitHub as Check Runs and Deployments.
- Failing tests block the deploy. Runs are resource-capped so they never starve live apps.

### 4.3 Releases
- Strategies: blue-green, canary, rolling (recreate only where a service cannot
  run twice).
- Automatic promotion or rollback from health checks, error rate and p95 latency,
  plus a post-release watch.
- Manual promote / pause / abort / roll back to any retained release.
- Load balancing across replicas with health checks.
- The last N release images per service are always kept.

### 4.4 Domains and HTTPS
- Default `<project>.zyphron.art` with a wildcard certificate.
- Any number of custom domains per project on any domain the owner holds.
  Zyphron shows the record, verifies DNS and issues the certificate.
- Optional per-project Cloudflare proxy switch.

### 4.5 Dashboard, CLI, notifications
- Everything is doable from the dashboard at `zyphron.art` and from the CLI.
- Every automatic decision and every server-level event is emailed and shown in
  the dashboard.

### 4.6 Managed services ("own AWS")
Postgres, MySQL/MariaDB, MongoDB, Valkey, S3-compatible buckets, scale-to-zero
functions, queues and pub/sub, cron, encrypted secrets, image registry.

### 4.7 SRE
Incidents with timelines, uptime and SLOs with error budgets, a status page,
outside-in monitoring, stress testing with generated traffic, chaos testing,
resource rules (limits, OOM handling, admission control).

### 4.8 Resilience
Encrypted off-server backups, weekly automated restore tests, rebuild the
server from backups with one command, second node later.

### 4.9 Self-hosting
Zyphron deploys itself (`zyphron.zyphron.art`); its agent reverts a bad self-update.

## 5. Non-goals
- Multi-tenancy or running other people's code.
- AI making operational decisions.
- Kubernetes, Swarm or Nomad.
- A large one-click app catalog (any Dockerfile/Compose app is the catalog).
- Git providers other than GitHub in v1.
- Depending on Cloudflare beyond DNS records and certificates.

## 6. Anti-goals
- Zyphron causing an outage of a live app, including during migration.
- Traffic depending on the Zyphron server being up.
- A rollback that can't happen because the image is gone.
- Backups that have never been restored.
- An automatic action the owner isn't told about.
- Claiming 100% uptime from a single server.

## 7. Uptime promise
Zero downtime for every change Zyphron makes to serving paths. Not covered on a
single node, and therefore scheduled and announced: host reboots or provider
maintenance, and restarts of single-instance stateful services. Real uptime is
measured and reported per service. The second node is the path beyond this.

## 8. Version 1 is done when
- A push deploys through a canary, and a deliberately broken push is rolled back
  automatically with an email showing why.
- Zyphron deploys itself at `zyphron.zyphron.art`.
- Every app on the owner's production server is served through Zyphron, cut over
  with zero failed requests measured from outside.
- Off-server backups run and the restore test passes.
- No hand-managed Compose project or host cron job is left.
