# Zyphron

**Your own cloud, on your own server, with an SRE team built in.**

Zyphron is an open-source platform that turns a Linux server (amd64 or arm64)
into a personal cloud. Push to GitHub and your app is tested, built and live at
`app.<your-domain>`, or on any other domain you own, with HTTPS.
Then Zyphron runs production the way an SRE team would, using rules rather than
guesswork: canary releases that promote or roll themselves back based on real
error rates and latency, zero-downtime deploys, incidents with timelines, and
off-server backups that are actually restore-tested.

> **Status: being rewritten in Go.** The product is locked and the design is
> under review. The Go implementation has not shipped yet, so everything below
> describes the product being built, not shipped behaviour. The earlier
> TypeScript implementation (`backend/`, `cli/`, `landing/`, `helm/`) stays in
> the repo as a reference until each part is replaced; its docs are in
> [`docs/legacy/`](docs/legacy/README.md). The old Next.js dashboard has been
> removed; the new dashboard will be designed from scratch.

## What Zyphron does

**Deploy anything.** Any language or framework, any Dockerfile, any Docker Compose
stack, monoliths and microservices, pre-built images and static sites, all built
for ARM.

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
DigitalOcean, Hetzner, Porkbun and others), or per-host certificates without one.
No domain yet? `sslip.io` names work out of the box. Add any other domain:
Zyphron shows the DNS record to create, checks it and issues the certificate.

**Import a running server without restarting anything.** Point Zyphron at a
server full of hand-run Docker and Compose apps. Stateless services move to
Zyphron releases with zero downtime; databases and other stateful containers
are adopted as they are, then backed up, monitored and routed by Zyphron,
without ever being restarted.

**Your own AWS on your own server.**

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

**SRE in the box.** Incidents with timelines, uptime and SLOs with error budgets,
a public status page, outside-in monitoring, stress testing with generated traffic
(k6) and chaos testing. Every automatic decision, from a rollback to raising a
memory limit, is emailed and shown in the dashboard.

**Disaster-proof.** Encrypted off-server backups (restic, to any S3-compatible
store, SFTP or a local disk) with weekly automated restore tests, and `zyphron restore` to rebuild a whole server from them.

**Zyphron deploys Zyphron.** It runs as its own project (on the reference install,
at `zyphron.zyphron.art`).
If a self-update goes bad, its agent reverts it automatically.

## How it is different

| | Coolify / Dokploy | Zyphron |
|---|---|---|
| Canary releases | no | yes, promoted or rolled back by metrics |
| What triggers a rollback | you, or a failed health check | error rate, latency and health checks |
| Zero downtime for Compose stacks | not in Coolify | yes |
| Incidents, SLOs, status page | no | built in |
| Tracing for every app | no | OpenTelemetry-native |
| Chaos and stress testing | no | from the dashboard |
| Rebuild the server from backups | no | one command |
| Import a running server without restarts | no | yes |
| Paywalled features | some (Dokploy Enterprise) | none |
| What you install | PHP or Node app plus several services | one Go binary plus standard components |

Comparison based on public docs and reviews as of December 2026.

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

Planned install, once released: one command on Ubuntu 22.04/24.04 or Debian
12/13 with Docker, a `lite` profile for 2 GB servers and a `full` profile for
larger ones. No telemetry; nothing phones home.

Details: [architecture](docs/ARCHITECTURE.md) · [full design](docs/design/2026-12-04-zyphron-design.md).

## Roadmap

| Phase | Scope | Status |
|---|---|---|
| 0. Foundation | Go agent and server, desired state, Caddy integration, backups | designing |
| 1. Deploy, release, CI/CD | GitHub App, pipelines, previews, canary/blue-green, auto-rollback, domains, alerts, dashboard, CLI, self-deploy | planned |
| 2. Migration | move the reference server's apps into Zyphron with zero downtime, adopting its databases without restarts | planned |
| 3. Own AWS | managed databases, buckets, functions, queues | planned |
| 4. SRE layer | SLOs, status page, outside-in checks, tracing, stress, chaos | planned |
| 5. High availability | second node, rebuild-from-scratch drill | planned |

Version 1 is phases 0–2. See [ROADMAP](docs/ROADMAP.md).

## Docs

- [Product requirements](docs/PRD.md): what Zyphron is and isn't
- [Architecture](docs/ARCHITECTURE.md): components, stack and how they fit
- [Design](docs/design/2026-12-04-zyphron-design.md): the full design
- [Decisions](docs/DECISIONS.md): why Go, why Caddy, why not Kubernetes, and more
- [Roadmap](docs/ROADMAP.md): phases and "done" criteria
- [Legacy TypeScript implementation](docs/legacy/README.md)
- [Market positioning report](docs/Zyphron%20market%20positioning%20report.md) (May 2026, written for the earlier version)

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).

## Documentation policy

- Docs describe what is shipped separately from what is planned. Nothing planned
  is documented as shipped.
- A change that alters behaviour updates the docs in the same pull request.
