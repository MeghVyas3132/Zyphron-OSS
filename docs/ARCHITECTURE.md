# Zyphron — Architecture

Status (2026-12-27): phases 0–2 are built, the dashboard included, and released as
v0.2.1; the components of phases 3–5 (marked *planned* below) are not. This is the
overview; the full reasoning is in [design/2026-12-04-zyphron-design.md](design/2026-12-04-zyphron-design.md).
The older TypeScript architecture is on the deprecated `legacy-typescript` branch.

## 1. Shape

```
                 GitHub ──webhooks──┐
                                    ▼
   owner ──► <domain>    ──► zyphron server  ──(node plan)──►  zyphron agent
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
| Builds | rootless BuildKit; Zyphron framework detector (Railpack fallback planned) | arm64 images |
| Registry | zot | images, with retention that pins rollback images |
| Dashboard | server-rendered HTML (`html/template`), htmx, Server-Sent Events, Basecoat on Tailwind CSS | `internal/server/web`; assets are built in `web/` and committed, so neither running nor building Zyphron needs Node |
| Telemetry pipeline | OpenTelemetry Collector, optional | OTLP from apps; the agent itself sends its metrics and the container logs |
| Metrics | agent (cgroup v2, `/proc`, Caddy's access log) + Postgres | what the host and every container used and served: minutes for a week, hours for a year |
| Metrics store + Grafana | VictoriaMetrics and Grafana, optional, one switch | for those who want them |
| Logs | VictoriaLogs, optional | log search |
| Traces | Jaeger v2, optional | distributed tracing |
| Drills | the agent itself | load tests, and what happens when a copy crashes or hangs |
| Backups | restic → any S3-compatible store, SFTP or local disk | encrypted, off-server, restore-tested |
| Outside-in checks | `zyphron watch` on another machine (Gatus was the first idea) | probes public URLs, heartbeats to the server, emails directly when the server is unreachable |
| DNS / CDN | any `caddy-dns` provider; Cloudflare's API for the wildcard record, custom domains' records and the proxy switch | wildcard certificates by DNS-01; per-project orange cloud, with client IPs trusted only from Cloudflare's ranges |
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
and decides at each step.

**Metrics history.** Every 10 seconds the agent reads the kernel's counters of
each running container and of the machine, and adds them up to one point per
subject and minute. Minutes are files on the agent's disk until the server has
stored them, so a server that is down for up to two days leaves no hole. Latency
is a histogram with fixed buckets: minutes, copies and hours add up exactly, and
percentiles are read from the sum. The server adds minutes up to hours every ten
minutes; doing it twice changes nothing.

**Error budgets.** A target of 99.9% lets 0.1% of a month's requests fail; that is
the budget. It is used up by failed requests or by time down, whichever used
more, and is never less than 10 requests, so one failure on a quiet site does not
spend it. Two pairs of windows open an incident when it goes too fast: 14.4 times
over 1 hour and 5 minutes, or 6 times over 6 hours and 30 minutes, with at least
10 failures. The server decides when it starts a release: free, in steps, or not
now. Without a target of the owner's nothing is held back.

**Autoscaling.** For a service with `max_replicas` the server looks every minute
at the CPU each copy uses. Two minutes at 70% of the limit, or held back by it, add
the copies that bring it to 50%, at most twice as many; ten minutes in which one
copy fewer would have stayed under 50% take one away. The two rules leave a gap, so
it does not swing. Copies are only added while the server has CPU and free memory
left, and while the largest service can still be released. When another service
needs that room, the added copies go first. Nothing moves during a release or while
the caretaker is at work. A new copy gets visitors once it has answered its health
check. Workers and services with volumes are never scaled. An app that uses up its
CPU for ten minutes and cannot grow is an incident, with the reason.

**Learning.** Every hour the server works out, from up to eight weeks of stored
hours, what is usual for each service: requests for each hour of the week, how many
one core serves, the memory a copy needs, and whether the least memory of each day
only grows. These are medians and quantiles, not a model. Nothing learned is stored,
so it cannot go stale; `zyphron learned x/y --forget` stores the date from which
hours count. Hours with an incident are left out, for at most three days: what lasts
longer is how things are now. It is used for four things: copies are added a quarter
of an hour before the usual rush (up to `max_replicas`), a service without a strategy
is released as a canary when its usual visitors are enough to judge the first step,
and two incidents: visitors stay away, and memory keeps growing. Memory advice is
shown, never applied.

**Quiet sites.** While a release has too few visitors to judge, the agent asks the
new version for the front page and the health path at every pass. Three failures in
a row that the old version does not share roll it back. So do three passes in a row,
on any site, in which no copy of the new version runs and is healthy; and it is only
promoted while every copy is.

**Too many visitors.** An app may have 1000 requests open in Caddy at once, over all
of its copies, websockets included. More are refused with a 503, at once with
Zyphron's build of Caddy. Without the limit they pile up until Caddy runs out of
memory, and every site goes down.

**Questions.** The server cannot reach the agent, so the agent waits with a long
poll for questions: which containers there are, or the latest lines one wrote.
It answers within 12 seconds. Following a log repeats the question with the time
of the last line seen. Terminal escape codes are removed before a line leaves the
agent.

**Custom domain.** Owner adds a hostname → Zyphron shows the DNS record → polls
DNS (A/AAAA at the server's addresses, or a CNAME to the project's name) → the
host is routed → Caddy on-demand TLS issues the certificate, allowed only for
routed hostnames (the `ask` endpoint). A domain that stops pointing here is
unrouted after 72 hours.

**Self-deploy.** Zyphron's own repo goes through the same pipeline. The agent
is the keeper of the blue-green switch of `zyphron server`: before the switch
the new server's `/healthz` (a database ping) and `/v1/whoami` with the agent's
token must answer 200 within 60 s of its container's start, after it the agent's
next long-poll must be answered by the new server within another 60 s; otherwise
it switches back and emails the owner itself. Migrations are expand-only (a test refuses the rest).

**Outside-in.** `zyphron watch`, on a machine elsewhere, probes every routed
URL each minute and sends heartbeats with a watch token (good for nothing
else). The server turns a site going down into `incident.site_down`, and a
quiet watcher or agent into an incident too; when the server itself cannot be
reached, the watcher emails the owner directly.

**Resources.** Every container has memory and CPU limits. A service OOM-killed
three times in 30 minutes gets ×1.5 memory (up to its ceiling, once an hour,
when the host has the headroom), otherwise an incident. Host pressure (memory,
disk, CPU PSI) raises events with 15-minute hysteresis.

**Care.** Between releases the agent asks every copy of every live service for
its health path through Caddy, every 15 seconds. One that fails for a minute is
restarted, one copy at a time, at most three times before Zyphron gives up,
emails the owner and tries once an hour. Each problem is one incident: opened,
closed when it is over, with what was done in between, and remembered across
restarts of the agent and the server. Rules keep it from doing harm: a service in
release is left to the release, adopted containers and Zyphron's own components
are never restarted, and when every app fails at once (Caddy, a network, a shared
database) nothing is. While another copy can take its visitors, one that has just
restarted or fails twice in a row gets none (`internal/agent/warming.go`), at most
half of them at a time, so that load is not pushed onto ever fewer. The same loop reports server errors above 5 % outside
releases, Docker being unreachable, disks that fill within three days, inodes,
failed systemd units, a pending reboot, waiting security updates and an
unsynchronised clock. It changes nothing on the host.

**Upkeep.** The agent removes images it pulled itself once nothing has needed
them for a week (a day under 20 % free disk). The server keeps 90 days of
activity and runs, 30 days of build output, a year of audit log and 200 plan
revisions, and emails a report on Mondays.

**Deleting.** Deleting a service or project takes it out of the plan; the agent
stops and removes its containers. Named volumes are never deleted.

**Adopting an existing container.** The agent records the running container's
full spec and attaches to it by ID. From then on it monitors it, backs it up
(`docker exec` dumps or volume snapshots), connects networks and updates limits
live (`docker network connect`, `docker update`), and routes traffic to it, but
never stops, restarts or recreates it. Only disaster recovery recreates it, from
the recorded spec and the latest backup.

**Networks.** One Docker network per project and one for its previews; Caddy
joins each. Projects reach each other only by an explicit `project:<name>`
network, and previews never reach live containers.

**Backups.** Set up on the dashboard or in a file; the agent keeps the storage
keys and the password, the server only passes them on. The agent runs backups on
a schedule, prunes old snapshots, tests a restore weekly and emails failures
itself. A restore fills a new database next to the live one, never over it.

**Disaster recovery.** Today by hand: install the agent and system components on
a fresh supported host, restore files and databases from restic
([INSTALL.md](INSTALL.md#restoring)), and the agent reconciles every project. A new
server makes no backup into a repository that holds only another one's until the
owner says so; restic's host name tells them apart.
Planned: one command for all of it.

## 4. Security model

- Root-equivalent access (Docker socket) only in the agent; the server and CI
  containers never get the socket.
- Agent API on a Unix socket or loopback only: the dashboard's address answers
  404 for it.
- Public ports: 22 (keys only), 80, 443.
- Passkey login for the single owner (user verification required, bound to the
  dashboard's address); sessions end after 7 idle days or 30 in all. The first
  passkey needs a one-time link printed on the server. API tokens for the CLI; a
  dashboard session does not open the API.
- Secrets AES-256-GCM encrypted at rest, the environment in stored plans and of
  adopted containers included; master key and backup password kept offline by the
  owner. Two exceptions: the containers of a hand-written `plan.json` keep their
  `env` as written, and while Zyphron's own server is being released plans are
  stored as its previous version reads them, and sealed when the release ends.
- Webhook HMAC, cross-origin requests refused (also from projects' own
  subdomains), a content security policy without inline code, audit log of every human and automatic action.
- Least-privilege tokens: DNS provider (one zone, DNS only, sealed at rest and
  handed to Caddy through a tmpfs env file, never in a plan), GitHub App
  (selected repos), watch token (heartbeats and targets only).
- Zyphron updates itself only to signed builds of the repository its release URL
  names: releases for `stable` and `beta`, the main branch only where the owner chose
  it.
- Agent upgrades come only from the release URL fixed at install, checked
  against `checksums.txt` and, with cosign, its signature by the release
  workflow; no silent downgrade.
- No telemetry. Zyphron asks where its releases are for the newest version, says
  nothing about the server, and stops asking with `zyphron update set --mode off`.

## 5. Resource budget

The `full` profile's platform components should total roughly 1–1.5 GB of RAM
at idle; the `lite` profile targets servers with 2 GB in total.
Builds and CI
are capped (default 1 CPU, 2 GB) and run one at a time below live apps' CPU
weight. An optional ballast manager (for providers that reclaim idle free-tier servers)
keeps memory use above the threshold and gives it back as real usage grows.
