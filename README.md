# Zyphron

[![ci](https://github.com/MeghVyas3132/Zyphron-OSS/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/MeghVyas3132/Zyphron-OSS/actions/workflows/ci.yml)
[![security](https://github.com/MeghVyas3132/Zyphron-OSS/actions/workflows/security.yml/badge.svg?branch=main)](https://github.com/MeghVyas3132/Zyphron-OSS/actions/workflows/security.yml)
[![nightly](https://github.com/MeghVyas3132/Zyphron-OSS/actions/workflows/nightly.yml/badge.svg)](https://github.com/MeghVyas3132/Zyphron-OSS/actions/workflows/nightly.yml)

**Your own cloud, on your own server, with an SRE team built in.**

Zyphron is an open-source platform that turns a Linux server (amd64 or arm64)
into a personal cloud. Push to GitHub and your app is tested, built and live at
`app.<your-domain>`, or on any other domain you own, with HTTPS.
Then Zyphron runs production the way an SRE team would, using rules rather than
guesswork: canary releases that promote or roll themselves back based on real
error rates and latency, zero-downtime deploys, incidents with timelines, and
off-server backups that are actually restore-tested.

> **Status (2026-12-28): v0.2.0 is the first public release of the Go version.**
> Deploys, CI/CD, self-judging releases, domains and HTTPS, backups, the dashboard, self-deploy and
> the tools to move a running server in (phases 0–2) are built and tested on amd64
> and arm64 against real Docker, Postgres and Caddy. It has not run in
> production yet: moving the reference server onto it is next. Features marked *planned* below are not built.
>
> The older TypeScript version of Zyphron is deprecated and kept on the
> [`legacy-typescript`](https://github.com/MeghVyas3132/Zyphron-OSS/tree/legacy-typescript)
> branch for reference only.

## What Zyphron does

**Deploy anything.** Any Dockerfile, a `zyphron.yaml`, or a detected framework
(Next.js, Nuxt, SvelteKit, Vite, Express, Fastify, NestJS, Bun, Django, Flask,
FastAPI, Go), or a pre-built image, built for amd64 and arm64. Services take
volumes, extra networks and cron jobs.

**CI/CD run by Zyphron, not by you.** Install the Zyphron GitHub App on a repo.
A push to the main branch is tested, built and released. A pull request gets its
tests, a build and a preview URL (`pr-42-app.zyphron.art`), with results posted
back to GitHub as checks and deployments. No workflow files to write.

**Releases that judge themselves.** Blue-green, canary (5% → 25% → 50% → 100%) and
rolling releases. At every step Zyphron compares the new version's error rate and
p95 latency with the stable one. If they hold, it promotes; if not, it rolls back
in seconds and emails you the numbers that triggered it.

**Zero downtime for everything Zyphron does:** deploys, rollbacks, scaling, domain
and config changes, for single apps and multi-service stacks.

**Domains and HTTPS.** Every project gets `<project>.<your-domain>`, covered by a
wildcard certificate through your DNS provider's API (Cloudflare, Route 53,
Hetzner, deSEC, Gandi, Namecheap), or per-host certificates without one.
No domain yet? `sslip.io` names work out of the box. Add any other domain:
Zyphron shows the DNS record to create, checks it and issues the certificate.

**Import a running server without restarting anything.** `zyphron import compose`
reads a running Compose project: stateless services move to Zyphron releases
running the same image, env and networks; databases and other stateful
containers are adopted as they are, then backed up, monitored and routed by
Zyphron, without ever being restarted. [Runbook](docs/MIGRATION.md).

**Your own AWS on your own server** *(planned, phase 5)*.

| You know it as | In Zyphron |
|---|---|
| RDS | Postgres, MySQL/MariaDB, MongoDB, Valkey, with tested off-server backups |
| S3 | buckets with access keys (Garage) |
| Lambda | functions that sleep at zero RAM until called |
| SQS / SNS | queues and pub/sub (NATS JetStream) |
| ELB | load balancing with health checks (Caddy) |
| CloudWatch / ELK | metrics, log search and traces (Prometheus, VictoriaLogs, Jaeger, OpenTelemetry) |
| Route 53 + ACM | domains and certificates |
| EventBridge | scheduled jobs |
| Secrets Manager | encrypted, versioned secrets |
| ECR | private image registry that keeps rollback images (zot) |

**SRE in the box** *(partly built)*. Built: the agent checks every copy of every
app around the clock, restarts one that hangs, and tells you when that does not
help. Incidents with timelines, a weekly report, memory raised after OOM kills,
warnings before a disk fills or a certificate expires, for failed system units,
pending reboots and security updates, old images cleaned up, and `zyphron watch`, an
outside-in watcher on a second machine. It works by rules, not by a language
model, and says what it did each time. Planned (phase 3): autoscaling, uptime and SLOs with error budgets,
a public status page, outside-in monitoring, stress testing with generated traffic
(k6) and chaos testing. Every automatic decision, from a rollback to raising a
memory limit, is emailed and shown in the dashboard.

**Disaster-proof.** Encrypted off-server backups (restic, to any S3-compatible
store, SFTP or a local disk) of Zyphron's database and adopted databases, each
with automated restore tests. Planned (phase 4): `zyphron restore` to rebuild a
whole server from them.

**Zyphron deploys Zyphron.** It runs as its own project (on the reference install,
at `zyphron.zyphron.art`).
If a self-update goes bad, its agent reverts it automatically.

## How it is different

| | Coolify / Dokploy | Zyphron |
|---|---|---|
| Canary releases | no | yes, promoted or rolled back by metrics |
| What triggers a rollback | you, or a failed health check | error rate, latency and health checks |
| Zero downtime for Compose stacks | not in Coolify | yes |
| Self-healing, and incidents with timelines | no | built in |
| SLOs and a status page | no | *planned* |
| Tracing for every app | no | *planned* |
| Chaos and stress testing | no | *planned* |
| Rebuild the server from backups | no | *planned* |
| Import a running server without restarts | no | yes |
| Paywalled features | some (Dokploy Enterprise) | none |
| What you install | PHP or Node app plus several services | one Go binary plus standard components |

Comparison based on public docs and reviews as of December 2026.
Rows marked *planned* (phases 4–5) are not built yet.

## How it works

```
                you ──► zyphron.art  (dashboard · API · CLI)
                             │  stores what SHOULD run (Postgres)
                             ▼
  visitors ──► Caddy ◄── zyphron agent ──► Docker ──► your apps
               (traffic,     (makes it so: health checks,
                HTTPS)        canary, rollback, self-upgrade)
```

- **One Go binary, three roles:** `zyphron server` (dashboard, API, CI/CD,
  scheduler), `zyphron agent` (the only process that touches Docker and Caddy),
  and `zyphron` (the CLI).
- **Desired state:** the server stores what should run; the agent makes the
  machine match it and keeps enforcing the last known state if the server is down.
- **Traffic never flows through the Zyphron server.** If the dashboard crashes,
  every app keeps serving and a rollback in progress still finishes.

## Who it's for

Anyone running their own server. Each install has one owner; there are no
sign-ups and no other people's code inside an install. Zyphron is being built
against a real production server first: the maintainer's Oracle Cloud ARM
server with live apps, one of them with paying users. That is the reference
install, and version 1 counts as done only when everything on it runs through
Zyphron with zero failed requests.

Install: one command on Ubuntu 22.04/24.04 or
Debian 12/13 with Docker, a `lite` profile for 2 GB servers and a `full` profile
for larger ones. No telemetry; nothing phones home. See [INSTALL](docs/INSTALL.md).

Details: [architecture](docs/ARCHITECTURE.md) · [full design](docs/design/2026-12-04-zyphron-design.md).

## Roadmap

| Phase | Scope | Status |
|---|---|---|
| 0. Foundation | Go agent and server, desired state, Caddy integration, backups | built |
| 1. Deploy, release, CI/CD | GitHub App, pipelines, previews, canary/blue-green, auto-rollback, domains, alerts, CLI, self-deploy | built |
| 2. Migration | move the reference server's apps into Zyphron with zero downtime, adopting its databases without restarts | tools built and rehearsed on a VM; the migration itself is next |
| 3. Autopilot | self-healing, incidents, upkeep, reports; autoscaling, release strategy picked by itself, limits sized from use, error budgets, logs, status page | first four built, the rest planned |
| 4. Up to five servers | one-command rebuild, several servers in one dashboard, a standby | planned |
| 5. Own AWS | managed databases, buckets, functions, queues | planned |

Version 1 is phases 0–2. See [ROADMAP](docs/ROADMAP.md).

## Docs

- [Product requirements](docs/PRD.md): what Zyphron is and isn't
- [Architecture](docs/ARCHITECTURE.md): components, stack and how they fit
- [Design](docs/design/2026-12-04-zyphron-design.md): the full design
- [Decisions](docs/DECISIONS.md): why Go, why Caddy, why not Kubernetes, and more
- [Roadmap](docs/ROADMAP.md): phases and "done" criteria
- [Progress](docs/PROGRESS.md): where the build stands
- [API](docs/openapi.yaml): the OpenAPI document
- [Install](docs/INSTALL.md) · [Migration runbook](docs/MIGRATION.md) · [Development](docs/DEVELOPMENT.md)
- [Older TypeScript version](https://github.com/MeghVyas3132/Zyphron-OSS/tree/legacy-typescript) (deprecated)
- [Market positioning report](docs/Zyphron%20market%20positioning%20report.md) (May 2026, written for the earlier version)

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).

## Documentation policy

- Docs describe what is shipped separately from what is planned. Nothing planned
  is documented as shipped.
- A change that alters behaviour updates the docs in the same pull request.
