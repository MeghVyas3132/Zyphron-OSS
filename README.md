# Zyphron

[![ci](https://github.com/MeghVyas3132/Zyphron-OSS/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/MeghVyas3132/Zyphron-OSS/actions/workflows/ci.yml)
[![security](https://github.com/MeghVyas3132/Zyphron-OSS/actions/workflows/security.yml/badge.svg?branch=main)](https://github.com/MeghVyas3132/Zyphron-OSS/actions/workflows/security.yml)
[![nightly](https://github.com/MeghVyas3132/Zyphron-OSS/actions/workflows/nightly.yml/badge.svg)](https://github.com/MeghVyas3132/Zyphron-OSS/actions/workflows/nightly.yml)

**Sleep through the bad deploy.** Zyphron runs your apps on your own Linux server and
looks after them the way an SRE would. When a release does worse than the one before
it, Zyphron takes it back. You read about it in the morning.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/img/board-dark.webp">
  <img src="docs/img/board.webp" alt="The Zyphron dashboard: each app is a ribbon of its last 24 hours of visitors. One app has a release that is being tried on 5% of them.">
</picture>

It is for people who run one to five servers and have nobody on call. It works by rules
you can read and change, not by guessing: no language model decides anything.

> **Status, December 2026.** Everything below that is not marked *planned* is built and
> tested against real Docker, Postgres and Caddy, on amd64 and arm64. **It has not run in
> production yet.** Moving a first production server onto it is next.

## Try it

On Ubuntu 22.04 or 24.04, or Debian 12 or 13, with Docker:

```sh
curl -fsSLO https://raw.githubusercontent.com/MeghVyas3132/Zyphron-OSS/main/install.sh
sh install.sh --dry-run     # lists every step and changes nothing
sudo sh install.sh          # add --profile lite on a 2 GB server
```

No domain yet? Apps get `sslip.io` names that work at once. The
[install guide](docs/INSTALL.md) has the rest: your domain, HTTPS, GitHub, backups.

## What it does

**Releases that judge themselves.** A new version gets 5% of the visitors, then 25, 50
and 100. At each step its errors and its 95th percentile response time are compared with
the old version's. If it is worse, everyone is back on the old one, and an email has the
numbers. Blue-green and rolling releases are there too.

**Push to deploy.** Install the GitHub App on a repository. A push is tested, built and
released; a pull request gets its own address. Zyphron finds out how to build Next.js,
Nuxt, SvelteKit, Vite, Express, Fastify, NestJS, Bun, Django, Flask, FastAPI and Go. Any
Dockerfile works, and so does a ready image.

**Someone on call.** Every copy of every app is checked every 15 seconds. One that hangs
is restarted, one that runs out of memory gets a higher limit, and you are told when
neither helps. You get incidents with timelines, error budgets, more copies under load,
warnings before a disk fills or a certificate expires, and a report on Mondays.
`zyphron watch` on a second machine looks from outside.

**Backups that are tried.** Encrypted, off the server, to S3, SFTP or a disk, with
[restic](https://restic.net). Zyphron restores them by itself to see that they work.

**Move in while everything runs.** `zyphron import compose` reads a running Compose
project, starts its web services again beside the old ones and moves the visitors over.
Databases stay where they are and are never restarted. In the
[rehearsal](test/rehearsal/migration.sh) a whole server moved in under constant load:
18,648 requests, none failed. [Runbook](docs/MIGRATION.md)

**Names and HTTPS.** Each project gets `<project>.<your-domain>`, and you can add any
other domain. With Cloudflare connected, Zyphron makes the DNS records itself.

**Try it before your visitors do.** On your word it finds out how many requests an app
carries, and what people notice when a copy crashes or hangs.

**It updates itself.** Zyphron can deploy its own server. If the update is bad, the
agent puts the old one back.

## How it is different

| | Coolify / Dokploy | Zyphron |
|---|---|---|
| Canary releases | no | yes, promoted or rolled back by metrics |
| What triggers a rollback | you, or a failed health check | error rate, latency and health checks |
| Zero downtime for Compose stacks | not in Coolify | yes |
| Self-healing, and incidents with timelines | no | built in |
| SLOs and a status page | no | built in |
| Tracing | no | one switch, for apps that send OpenTelemetry |
| Chaos and stress testing | no | built in |
| Rebuild the server from backups | no | *planned* |
| Import a running server without restarts | no | yes |
| Paywalled features | some (Dokploy Enterprise) | none |
| What you install | PHP or Node app plus several services | one Go binary plus standard components |

Comparison based on public docs and reviews as of December 2026.
Rows marked *planned* are not built yet.

## How it works

```
                you ──► example.com  (dashboard · API · CLI)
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

## What it is not

- Not a cluster. One server today; up to five in one dashboard is planned.
- Not a hosting service. Each install has one owner and no sign-ups.
- Not a paid product with a free edition. Every feature is here, and there is no telemetry.
  The only thing it looks up by itself is whether a newer Zyphron is out.

## Roadmap

| Phase | Scope | Status |
|---|---|---|
| 0. Foundation | Go agent and server, desired state, Caddy integration, backups | built |
| 1. Deploy, release, CI/CD | GitHub App, pipelines, previews, canary/blue-green, auto-rollback, domains, alerts, CLI, self-deploy | built |
| 2. Migration | move a running server's apps into Zyphron with zero downtime, adopting its databases without restarts | tools built and rehearsed on a VM; the migration itself is next |
| 3. Autopilot | self-healing, incidents, upkeep, reports; autoscaling, release strategy picked by itself, limits sized from use, error budgets, logs, status page, stress and chaos testing | built |
| 4. Up to five servers | one-command rebuild, several servers in one dashboard, a standby | planned |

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
