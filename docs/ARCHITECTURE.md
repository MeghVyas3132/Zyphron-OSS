# Zyphron — Architecture

Status: design (Go rewrite, not shipped yet). This is the overview; the full
reasoning is in [design/2026-12-04-zyphron-design.md](design/2026-12-04-zyphron-design.md).
The earlier TypeScript architecture is in [legacy/TRD.md](legacy/TRD.md).

## 1. Shape

```
                 GitHub ──webhooks──┐
                                    ▼
   owner ──► zyphron.art ──► zyphron server  ──(node plan)──►  zyphron agent
             (dashboard,      · API, dashboard, CI/CD          · reconciles Docker + Caddy
              CLI)            · scheduler, rules, alerts       · health checks, traffic shifts
                              · Postgres (desired state)       · rollbacks, ballast, keeper
                                                                       │
   visitors ──────────────────────────────►  Caddy  ◄──────────────────┤
                                              │                        ▼
                                              └──────────────►  app containers
```

- **`zyphron server`** stores *what should run* and compiles it into a versioned
  **node plan**. It runs as a container that Zyphron deploys itself.
- **`zyphron agent`** runs on the host under systemd. It is the only process that
  touches Docker and Caddy. It makes the machine match the plan, keeps the last
  plan on disk and keeps enforcing it if the server is down.
- **`zyphron`** is the CLI. All three are the same Go binary, built for linux
  amd64 and arm64 (the CLI also for macOS and Windows).
- **Traffic never passes through the server.** The one exception is waking a
  sleeping function, which goes through the agent.

## 2. Components

| Component | Choice | Role |
|---|---|---|
| Control plane | Go (`zyphron server`) | API, dashboard, GitHub App, pipelines, scheduler, rules, notifications |
| Node agent / keeper | Go (`zyphron agent`, systemd) | reconcile, releases, health, metrics, ballast, self-upgrade |
| State | Postgres | projects, releases, domains, jobs, audit log; job queue on Postgres (no Redis or Kafka) |
| Edge | Caddy 2, custom build with the common `caddy-dns` provider modules | TLS (wildcard + on-demand), weighted routing, health checks, access logs per upstream |
| Builds | rootless BuildKit; Zyphron framework detector; Railpack fallback | arm64 images |
| Registry | zot | images, with retention that pins rollback images |
| Dashboard | server-rendered HTML (templ / html/template) + htmx + Server-Sent Events | no Node at runtime |
| Telemetry pipeline | OpenTelemetry Collector (contrib) | OTLP from apps, container logs |
| Metrics | Prometheus + Grafana | per-app and per-release metrics |
| Logs | VictoriaLogs | log search |
| Traces | Jaeger v2 | distributed tracing |
| Object storage | Garage | S3-compatible buckets |
| Queues / cache | NATS JetStream / Valkey | managed services |
| Databases | Postgres, MySQL/MariaDB, MongoDB, Valkey | managed services |
| Load tests | k6 | stress testing from the dashboard |
| Backups | restic → any S3-compatible store, SFTP or local disk | encrypted, off-server, restore-tested |
| Outside-in checks | Gatus on a separate free instance | detects whole-server outages |
| Email | SMTP or Resend | notifications |
| Releases / install | GoReleaser, cosign, install script | signed builds for every platform |

## 3. Key flows

**Push to deploy.** GitHub webhook → server verifies HMAC → pipeline in a
resource-capped container: checkout → tests → BuildKit build → push to zot →
new release in Postgres → new node plan → agent starts the new version at
weight 0 → readiness gate → optional `release` command (migrations) → traffic
steps → analysis → promote or roll back → GitHub Check Run / Deployment status
and an email.

**Canary analysis.** Caddy writes JSON access logs that include the chosen
upstream. The agent turns them into per-version request rate, 5xx rate and p95
latency, compares the new version with the stable one and with absolute limits,
and decides at each step. It also exports these as Prometheus metrics.

**Custom domain.** Owner adds a hostname → Zyphron shows the DNS record → polls
DNS → Caddy on-demand TLS issues the certificate, allowed only for registered
hostnames.

**Self-deploy.** Zyphron's own repo goes through the same pipeline. The agent
executes the blue-green switch of `zyphron server`, checks its health and reverts
on failure.

**Adopting an existing container.** The agent records the running container's
full spec and attaches to it by ID. From then on it monitors it, backs it up
(`docker exec` dumps or volume snapshots), connects networks and updates limits
live (`docker network connect`, `docker update`), and routes traffic to it, but
never stops, restarts or recreates it. Only disaster recovery recreates it, from
the recorded spec and the latest backup.

**Disaster recovery.** `zyphron restore` on a fresh supported host: install the agent and
system components, restore state from restic, and the agent reconciles every project.

## 4. Security model

- Root-equivalent access (Docker socket) only in the agent; the server and CI
  containers never get the socket.
- Agent API on a Unix socket or loopback only.
- Public ports: 22 (keys only), 80, 443.
- Passkey login for the single owner; API tokens for the CLI.
- Secrets AES-256-GCM encrypted at rest; master key and backup password kept offline by the owner.
- Webhook HMAC, CSRF protection, rate-limited login, audit log of every human and automatic action.
- Least-privilege tokens: DNS provider (one zone, DNS only), GitHub App (selected repos).
- No telemetry; nothing phones home.

## 5. Resource budget

The `full` profile's platform components should total roughly 1–1.5 GB of RAM
at idle; the `lite` profile targets servers with 2 GB in total.
The reference install has 2 OCPU and 11 GB on arm64. Builds and CI
are capped (default 1 CPU, 2 GB) and run one at a time below live apps' CPU
weight. An optional ballast manager (for providers that reclaim idle free-tier servers)
keeps memory use above the threshold and gives it back as real usage grows.
