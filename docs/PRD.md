# Zyphron — Product Requirements

Status: **locked** (2026-12-04). Implementation: Go; version 1 (phases 0–2) built, first released as v0.2.1.
Full design: [design/2026-12-04-zyphron-design.md](design/2026-12-04-zyphron-design.md).
The requirements for the older TypeScript version are on the deprecated `legacy-typescript` branch.

## 1. Product

Zyphron is a self-hosted system for one Linux server (later up to five) that does
what an SRE would: it builds and releases apps, sets up HTTPS and routing, gives
them resources, watches them and repairs them, by rules (no AI).

Pitch: *The smart SRE for people who don’t have one.*

It is the **single source of truth** for the server it runs on: every app,
domain, job and setting is created and changed through Zyphron, never by hand.

## 2. Users

- **First of all, owners of one to five servers who cannot hire an SRE:** small
  projects and small teams that need HTTPS, safe releases, scaling and repair to
  just work.
- **Anyone who runs their own server.** Zyphron is open source and installs on
  Linux amd64 or arm64 with any domain and DNS provider.
- **Each install has one owner.** No sign-ups and no other people's code inside
  an install.
- **Reference install:** the maintainer's own production server (Oracle Cloud
  Always Free ARM) with live apps, one of them with paying users. It is the first
  and hardest user, and version 1 is measured against it.

## 3. Jobs to be done

1. Ship any project by pushing to GitHub, without writing CI workflows.
2. Release without fear: a bad version never reaches everyone and never stays live.
3. Give a project any domain, with HTTPS, without touching a proxy config.
4. Know when something is wrong, and what Zyphron already did about it, without
   watching dashboards.
5. Have the app stay fast when it gets busy, without choosing copies, memory or CPU by hand.
6. Survive the loss of the server.
7. Bring an existing, hand-built Docker server under Zyphron without restarting anything.

## 4. Requirements

### 4.1 Deploy
- Any language/framework, Dockerfile, Docker Compose stack, pre-built image or static site.
- Monolith and microservices (multi-service stacks deployed and versioned together).
- Builds for the host's architecture (amd64 or arm64); a clear early error when a
  base image has no variant for it.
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
- Default `<subdomain>.<base-domain>`; a new app is asked for its subdomain, with the
  repository's name suggested (the reference install uses `zyphron.art`)
  with a wildcard certificate via the DNS provider's API, or per-host
  certificates without one. `sslip.io` names work before any DNS exists.
- Any number of custom domains per project on any domain the owner holds.
  Zyphron shows the record, verifies DNS and issues the certificate.
- Optional per-project Cloudflare proxy switch on installs whose DNS is on Cloudflare.

### 4.5 Dashboard, CLI, notifications
- Everything is doable from the dashboard at `zyphron.art` and from the CLI.
- Every automatic decision and every server-level event is emailed and shown in
  the dashboard.

### 4.6 Around the app
Cron, encrypted secrets, image registry; backups and monitoring of the databases
the owner already runs. Zyphron does not offer managed databases, buckets,
functions or queues ([D19](DECISIONS.md)).

### 4.7 SRE
Incidents with timelines, uptime and SLOs with error budgets, a status page,
outside-in monitoring, stress testing with generated traffic, chaos testing,
resource rules (limits, OOM handling, admission control).

### 4.8 Resilience
Encrypted off-server backups, weekly automated restore tests, rebuild the
server from backups with one command, second node later.

### 4.9 Import an existing server
- Running containers are taken over in place.
- Stateless services move to Zyphron releases with zero downtime.
- Stateful containers are **adopted permanently and never restarted by
  Zyphron**: it backs them up, monitors them, routes to them and can adjust
  limits and networks live, but never stops or recreates them.

### 4.10 Install and upgrade
- One-command installer for Ubuntu 22.04/24.04 and Debian 12/13 (others best
  effort); a first-run wizard for domain, DNS provider, email, backups and GitHub.
- `lite` profile for 2 GB servers, `full` for larger ones.
- Signed releases; `zyphron upgrade` with stable and beta channels.
- Backups to any S3-compatible store, SFTP or a local disk.

### 4.11 Self-hosting
Zyphron deploys itself as an ordinary project; its agent reverts a bad self-update.
On the reference install the base domain, `zyphron.art`, is the public page and the
login; `zyphron.zyphron.art` stays free until the self-deploy is shown live.

## 5. Non-goals
- Multi-tenancy or running other people's code.
- AI making operational decisions. A language model may explain what happened, when the
  owner turns it on; it can only read ([D20](DECISIONS.md)).
- Kubernetes, Swarm or Nomad.
- A large one-click app catalog (any Dockerfile/Compose app is the catalog).
- Git providers other than GitHub in v1 (GitLab and Gitea/Forgejo later).
- Telemetry or phoning home of any kind. (The optional summaries send what they
  explain to the provider the owner chose.)
- Lock-in to any DNS or cloud provider.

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
maintenance, and restarts of single-instance stateful services (which Zyphron
never does on its own to adopted containers). Real uptime is
measured and reported per service. The second node is the path beyond this.

## 8. Version 1 is done when
- A push deploys through a canary, and a deliberately broken push is rolled back
  automatically with an email showing why.
- Zyphron deploys itself at `zyphron.zyphron.art`.
- Every app on the reference install is served through Zyphron, cut over with
  zero failed requests measured from outside, and its stateful containers are
  adopted without a restart.
- Off-server backups run and the restore test passes.
- No hand-managed Compose project or host cron job is left.
- A fresh amd64 and a fresh arm64 server can be installed with one command and
  deploy a sample app.
