# Build progress

The single place to see where the Go rewrite stands and what happens next.
Updated at the end of every work session.

## Now
- Phase 1c plan: [plans/2026-12-04-phase-1c-domains-selfdeploy.md](plans/2026-12-04-phase-1c-domains-selfdeploy.md)
- 2026-12-30: two audits of the whole code, about 200 findings, fixed with a test for each that can have one.
  The ones that mattered most: an import could start a second database on the same files; an app whose only
  copy was down answered 404 instead of 503 and the outside watcher called it up; alerts could be lost when the
  database or the disk failed; the Cloudflare switch missed a project's other services and changed records of
  other servers; a push made while the server restarted was never deployed; releases failed because Docker had
  been away; running the installer again lost its settings. New landing page and dashboard. Every e2e suite and
  the migration rehearsal pass on it. Still never run in production.
- 2026-12-08: `go-rewrite` merged into `main` (fast-forward) at the owner's request. The older TypeScript
  version was moved off `main` to the deprecated `legacy-typescript` branch. CI green on amd64 + arm64.
- Phase 1c is done, final review included (standards + spec over `6992bea..HEAD`; fixes listed under Done).
  Tasks 2-12 are done (Task 1 was dropped by the ruling in the plan).
- 2026-12-26: fixes from the end-to-end audit, before any production use: a network per project and one for its
  previews; a container that crashed once is healthy again; container logs capped (5 files of 10 MB); backups
  scheduled by the agent, with retention, failure emails, named volumes, `backup list`, `restore` and
  `restore-files`; one failing dump no longer skips the others; header rules and redirects per service;
  settings that do not apply to an adopted container are reported.
- 2026-12-26: the edge handover is redone on Docker's network ([README](../deploy/edge-handover/README.md)): a
  temporary copy of Zyphron's Caddy carries the traffic while the two edges change places; visitors keep their
  address, HTTP/3 and IPv6 are covered, and the switch, finish and undo are rehearsed under load.
- 2026-12-26: the whole migration runbook passes on an Ubuntu 22.04 arm64 VM (`test/rehearsal/migration.sh`):
  18,648 requests with an 80 ms round trip, none failed, the database never restarted. It found and fixed:
  - every deploy could drop visitors whose connection was still being set up: Caddy shuts the old
    configuration's servers down on each reload. Zyphron's Caddy build waits for them
    (`deploy/caddy/graceful-reload.patch`) and is now the default; Linux moves the waiting connections over
  - `zyphron dns set` was never applied: Caddy had no `update: recreate`, which also counted as a change itself
  - `adopted forget` of a container the plan still routed to blocked every later plan; now refused
  - backups naming `zyphron-postgres`, and `handover.sh`, did not find the containers the agent names with a suffix
  - `handover.sh` took Docker 29's "invalid IP" for an address, so the undo refused
  - the agent's directory did not exist before the first plan, so the documented backup failed
  - the Windows CLI did not build, which stopped every release
- 2026-12-27: Phase 1d is built: landing page, login page (no sign-up), dashboard for projects, releases, runs
  with live output, domains, environment, cron jobs, activity and settings; `zyphron server passkey`;
  `docs/openapi.yaml`. Skipped from the design: recovery codes (D16). Read-only in the dashboard, set with the
  CLI: volumes, commands, networks, header rules (editable since, see below).
- 2026-12-27: `go-rewrite` (PR #6) and the dashboard (PR #7) are merged into `main`, and v0.1.0 is the first
  release. Fixed on the way, all in tests: restored files were not cleaned up on Linux, and two tests read Docker's
  state while it was still changing.
- 2026-12-27, branch `sre-agent`: the agent looks after what runs ([ARCHITECTURE](ARCHITECTURE.md#3-key-flows), D18):
  live checks that restart hung copies, incidents with timelines, host upkeep checks, image and history cleanup,
  a weekly report; `zyphron status`, `incidents`, `report`. Projects and services can be deleted (dashboard, CLI, API).
  Every service setting but the release policy can be changed in the dashboard. An end-to-end test runs an app's life through the
  dashboard and the CLI: create, set up, deploy, hang, heal, delete. Found and fixed in the audit: problems of
  released containers, removed cron jobs and dropped releases stayed open for ever; a client that hung up during
  a deletion could leave the containers running; an adopted container's problem never showed on the overview;
  one out-of-memory kill counted twice when Docker reported the death first.
- 2026-12-27, branch `migration-replica`: a replica of a busy server (its containers, networks and special
  settings, dummy data) moved into Zyphron under load, each step undone and done again: about 57,000 requests, none
  failed, no database restarted. New for it: path rules and compression per service, adoption of containers a service
  cannot express, `handover.sh drain`. Found and fixed, each with a test:
  - backups dropped owners, privileges and roles, and the restore test could not load images such as Supabase's
  - an agent stopped while it recreated Caddy left the server without one
  - downloads in progress were cut when an edge stopped
  - deploying or rolling back while a release was still watched dropped the site for half a second
  - idle connections to an app could outlive the app's own keep-alive and answer 502
- 2026-12-28, branch `harden-agent`: a review of the agent for races, hangs and leaks. Fixed, each with a test that
  failed first:
  - the first new plan after an agent restart raced with the caretaker and the cron jobs
  - an app with an hour of steady traffic made the agent copy its whole request history for every request, and the
    history of retired releases was never freed
  - a Docker that hangs (rather than refuses) held the agent for ever, without an alert; calls now have a deadline
  - with a full disk an automatic rollback did not happen
  - a NUL byte in a cron job's output, or a very large batch, blocked every later event, promotions included
  - an unreadable release state left its service without routes after a restart
  - stopping Docker stopped the agent for good, and systemd gave up on it after five quick failures
  - one failed request in a canary's first 100 rolled a good release back; a single error now never does
  - apps that failed together were all restarted in the same moment; now one at a time, 15 s apart
  - `handover.sh drain` did not wait for requests still being answered: stopping the old edge cut them
- 2026-12-28: v0.2.1 is the first public release (v0.1.0 stayed an unpublished draft; v0.2.0 is a tag only: its
  checks found that a visitor who used a port again could be refused once during a handover. Fixed: such a
  connection is dropped while the edge drains, so the visitor asks again by itself; the rehearsal now plants one).
- 2026-12-28: what Zyphron is and what comes next were decided: [D19](DECISIONS.md) to [D21](DECISIONS.md) and the
  steps 3.1 to 3.11 in the [roadmap](ROADMAP.md).
- 2026-12-28, branch `addresses` (3.1): Cloudflare connected in the dashboard, the CLI or the API; wildcard record and
  certificate made by Zyphron, a new token used without restarting Caddy; every project has an address that can be
  chosen and changed, checked against what answers inside and outside Zyphron; an app from a repository in one step
  (`zyphron apps create`, "New app"), with its port found by the build; custom domains get their record made when the
  token covers them. Tested against a stand-in for Cloudflare's API, never yet against Cloudflare itself.
- 2026-12-28, branch `metrics` (3.2): the agent reads the kernel's counters every 10 s and keeps a point a minute for
  the host, each service (all copies together, across releases) and every other container: CPU, memory, disk, network,
  restarts, kills for want of memory; requests, errors and a latency histogram per service from Caddy's log. Points wait on
  disk while the server is away (two days). Postgres keeps minutes for a week and hours for a year. `zyphron top`,
  `zyphron metrics`, `GET /v1/usage` and `/v1/metrics`. Compared with `docker stats` on the replica: the same memory;
  100 requests sent, 100 counted. Not built: charts in the dashboard (3.3); requests of adopted containers.
- 2026-12-28: v0.2.1 was published. Installing it from GitHub on a fresh machine showed that its `install.sh` stops half
  way with the full profile on Ubuntu 22.04 and Debian 12: their AppArmor cannot read the BuildKit profile. Fixed on
  `main`; CI now installs the archives with every part on Ubuntu 22.04 and 24.04, builds an image and serves an app.
- 2026-12-28, branch `see-everything` (3.3): the dashboard has charts for every service, container and the server (an hour
  to a year, also as a table), a Server page with everything that runs, and logs with search that follow live; `zyphron ps`
  and `zyphron logs <project>/<service>|container:<name>`. The server asks, the agent reads Docker's own logs and answers;
  nothing more is stored, so the logs of a removed container are gone. Not built: log search across apps (3.9).
- 2026-12-28, branch `slos` (3.4): every app is measured over 30 days (requests answered, time down) against 99.5%, or
  against its own target (`zyphron services set shop/web --slo 99.9`, or the dashboard). An error budget that goes too
  fast opens an incident. With an own target, a budget under a quarter makes blue-green releases canaries, and a spent one
  makes releases wait: `--override 'why'` lets one out and is written in the feed; rollbacks, and releases during an open
  incident, always go. `zyphron slo`, `GET /v1/slo`, and a part of the weekly report. Not counted: time the whole server
  was unreachable (only the outside monitor sees that).
- 2026-12-28, branch `autoscale` (3.5): `max_replicas` adds copies while their CPU is busy and takes them away when
  quiet, within what the server has left. Load tests on the replica: 53,259 requests while it grew and 28,747 while
  it shrank, none lost. They also found that one overloaded app took every site down: requests waiting for it used
  up Caddy's memory. An app may now have 1000 requests open and is refused more at once (a patch in our Caddy). Two
  apps with 300 requests a second each, for three minutes: the site next to them answered 1000 of 1000.
- 2026-12-28, branch `learning` (3.6): what is usual per hour of the week, what a core serves, the memory a copy needs
  and slow leaks, worked out hourly from the stored history; copies ahead of the usual rush; a canary when there are
  enough visitors to judge one; incidents for missing visitors and leaks; test requests on quiet sites. Not built:
  which restarts help. Tested with made-up weeks of history, not with real ones.
- Never tried outside of tests: real GitHub, Cloudflare, Let's Encrypt and email accounts, weeks of uptime, and
  a real server's apps and data (the replica uses stand-ins).
- Next: the migration, led by the owner
  ([MIGRATION.md](MIGRATION.md)).
- Phase 2, code half ([plan](plans/2026-12-08-phase-2-migration.md)): tasks 1-10 done 2026-12-08, reviewed
  (standards + spec over `a4d7166..0c3cb4b`), findings fixed with failing-first tests, CI green.
  Adopted containers (adopt/list/forget; agent connects, limits live, reports gone, stopped, unhealthy and
  drift, never restarts; routes may name them), backups and restore tests of adopted databases, services with
  volumes, command, further networks and cron jobs (run on the agent), `zyphron import compose` (reads the
  running containers; dry run unless `--apply`) and `import archive`, runbook [MIGRATION.md](MIGRATION.md) with
  the k6 check `test/k6/cutover.js`. An e2e test moves a web container and its Postgres end to end.
  Left for Phase 2 itself (gated): running it on the server.
  Not built: metrics for adopted containers (a routed one is measured by its route like any host).
- Known small issues worked down with TDD (2026-12-08): host clashes, release command timeout, replica trim,
  events queued before state, failed webhook redelivery, permanent email errors + Resend idempotency, FROM-line
  SSRF, plan mount/name validation, out-of-order status, keep_releases, Caddy connection pool, Route.TLS,
  actions pinned by SHA, retention vs unfinished runs and host spelling, restart cancels cut-off test jobs,
  late webhooks, restart metrics window, backup cancel cleanup, GitHub shutdown, per-service email workers,
  previews not watched, one email per site change, low-traffic events, Caddy recheck, publish retry, event seq
  order, cancelled-job container leak; tests for server faults at the agent and Caddy over a Unix socket.
- Phase 1b is done ([plan](plans/2026-12-04-phase-1b-builds-pipelines.md)), including its final review

## Done
- 2026-12-04: product locked, design, docs, Apache-2.0 licence, legacy Next.js dashboard removed, CNCF research ([CNCF.md](CNCF.md)), Phase 0 plan.
- 2026-12-04, Phase 0 Tasks 1–10:
  - CLI skeleton and CI (amd64 + arm64)
  - node plan types and validation
  - Docker runtime adapter
  - atomic plan store
  - reconciler (start new, wait healthy, then remove old)
  - Caddy config builder and admin client (weighted canary split tested against real Caddy)
  - Postgres store with migrations, plan revisions, hashed tokens and LISTEN/NOTIFY long-polling
  - server API, agent loop and CLI, with an end-to-end test: plan → server → agent → Docker → Caddy; the agent recovers a deleted container while the server is down
  - restic backups streamed from `pg_dump`, plus an automated restore test into a throwaway Postgres
  - zero-downtime edge handover, rehearsed in Docker-in-Docker under load behind a firewall like production's
    - the rehearsal found that the INPUT chain would have rejected every redirected connection; fixed and tested
- 2026-12-04, Phase 0 Tasks 11–12:
  - system components from `system.yaml`; the Caddy admin API moved to a Unix socket
  - GoReleaser and cosign release workflow; `install.sh`, tested from real archives (a tampered archive is rejected)
  - `docs/INSTALL.md`
  - golangci-lint clean; every suite green locally and in CI
- 2026-12-04, Phase 0 final review (independent reviewer, whole branch). It found
  two critical and ten important problems; all but one are fixed, each with a
  test that failed first:
  - a missing or corrupt plan file plus `system.yaml` would have removed every app
    container; without a server plan the agent now touches system components only
  - the edge handover redirected containers' outbound :80/:443 traffic (payment
    APIs, ACME) to the new edge; it now redirects only traffic to the host itself
  - the handover now refuses to switch unless every site completes a TLS
    handshake, and rolls back if 443 fails afterwards
  - replacements run in phases (start and settle, update Caddy, drain, then
    retire); an interrupted replacement keeps the old container
  - containers without a health check must stay up for 10 s with no restarts
  - failing services back off (1 min, doubling to 30 min); images are pulled
    only when missing
  - containers with host ports or named volumes never run twice; a changed spec
    needs `update: recreate` in the plan (that is a restart, chosen by the owner)
  - the server answers 409 to an agent that is ahead of it (database reset or
    restored) and moves its revisions past the agent's
  - install order works: the agent runs before its token exists, `server init
    --agent-token-file`, `--db-password-file`, a `zyphron-server` unit
  - active health checks only on a declared `health_path`; requests retry for 5 s
- **Phase 0 done** ([plan](plans/2026-12-04-phase-0-foundation.md)).

- 2026-12-04, Phase 1a Tasks 1–6:
  - the plan can carry services with a stable and a candidate version, a strategy
    and a release policy (spec defaults; every duration in the plan)
  - each version runs in its own containers with its own address, so Caddy can
    split traffic between versions
  - the agent reads Caddy's access log (real Caddy 2.11 lines in the tests) and
    keeps per-version request, 5xx and p95 windows
  - analysis rules with the numbers in every verdict
  - the release state machine: blue-green, canary, rolling and recreate,
    readiness, release command before traffic, post-release watch, rollback,
    manual promote/pause/resume/abort, resumes after an agent restart, holds when
    stable dies mid-canary
  - the agent runs releases on its own tick, pushes weights to Caddy, and queues
    events on disk until the server has them (exactly once)
  - CI actions moved to Node 24
- 2026-12-04, Phase 1a Tasks 7–10:
  - projects, services and releases in Postgres; the server compiles them into
    the agent's plan (hostnames one label under the base domain) and refuses a
    deploy whose memory limits would not fit
  - owner API and CLI: `projects create`, `services set`, `deploy` (409 while a
    release runs, unless `--replace`), `releases`, `promote`, `pause`, `resume`,
    `abort`, `rollback`, `events --follow`
  - email through SMTP or Resend: promoted, rolled back, failed, incidents (one
    per state change, never per step; a retried agent delivery never emails twice)
  - end to end on real Docker, Postgres, Caddy and Mailpit under 50 rps: a canary
    walks 5/25/50/100 with zero failed requests; a broken canary rolls back on
    its first step and the email shows the 5xx rate and the limit

- 2026-12-04, Phase 1a final review (independent reviewer, whole branch). It
  found 3 critical and 7 important problems; nine are fixed, each with a test
  that failed first:
  - readiness now asks the app over HTTP (health path, default `/`, any non-5xx)
    through Caddy, which is on the app network; before, a slow-booting app got
    100 % of traffic while it was only "running"
  - changing a service's release policy during a canary crashed the agent in a
    loop; the policy, strategy and both versions are now fixed when a release begins
  - a deploy or rollback that reached the agent after it had promoted (but before
    the server heard) removed the serving version; the new release now goes over
    what actually serves, and the server records that late promotion
  - an agent restart no longer pushes Caddy a config without app routes
  - a manual promote waits until every new replica is ready; a promote asked
    for before that is kept, not dropped
  - a rollback moves traffic back only once the old version's replicas are ready
  - one slow image pull or container stop no longer holds up every other service
  - stable recovering after an incident sends a "resolved" email
  - `services set` changes only the settings given (it used to reset the rest,
    e.g. drop the route), and replica or memory changes must fit in memory
- 2026-12-04, Phase 1b Tasks 1–2:
  - credentials are sealed at rest (AES-256-GCM, a master key written once by
    `server init`; back it up separately from the database)
  - zot image registry (host loopback and a build-only network) with garbage collection; after each
    promotion the server keeps the newest 5 promoted images per service (never
    fewer than two, so rollback always has the previous one)
- 2026-12-04, Phase 1b Tasks 3–7:
  - safe checkout of a commit's tarball (no path, symlink or hard-link escapes;
    size and file-count caps)
  - build detection: `zyphron.yaml`, a Dockerfile, or framework rules (Next.js,
    Nuxt, SvelteKit, Vite, Express, Fastify, NestJS, Bun, Django, Flask,
    FastAPI, Go) that write a non-root multi-stage Dockerfile; each stack's tests
  - rootless BuildKit builds (no Docker socket) pushed to zot; a base image
    without this host's architecture fails before the build
  - test jobs run by the agent: a copy of the checkout, 1 CPU, 2 GB, lower CPU
    weight than live apps, no Docker socket, timeout and cancel kill the container
  - pipelines: checkout → test → build → release, with logs per step; a failing
    test blocks the deploy, no tests warns (or fails with `require_tests`), a
    newer push cancels the older run, runs cut off by a server stop are marked
    interrupted; pull request runs never release to production;
    `zyphron run`, `zyphron runs`, `zyphron logs --follow`
  - fixed on the way: rootless BuildKit could not start on Ubuntu 24.04 (an
    AppArmor profile now allows its user namespace; `install.sh` loads it), and
    removing a container left its anonymous volumes behind (on a host, every
    replaced version of an image with `VOLUME` would have kept one)
- 2026-12-04, Phase 1b Task 8: GitHub App (manifest flow, credentials sealed),
  signed webhooks acted on once, push to the deploy branch deploys, pull
  requests from the same repository build and test (forks are ignored),
  `zyphron github setup`, `zyphron services link`
- 2026-12-04, Phase 1b Task 9: test and build show as Check Runs on the commit
  (a failure shows its last 50 lines), each release is a GitHub Deployment whose
  status follows promotion or rollback, one preview comment per pull request;
  a report GitHub never gets is retried, then noted in the feed, never failing the run
- 2026-12-04, Phase 1b Task 10: pull request previews at `pr-<n>-<project>.<domain>`
  (256 MB, at most three per project, removed with their images when the pull
  request closes; never touching production)
  - fixed on the way: image retention would have deleted every pipeline-built
    image after the first promotion (they are named by digest), so rollback
    could not have pulled its image
- 2026-12-04, Phase 1b Task 11: end to end on real Postgres, BuildKit, zot,
  Caddy, Mailpit and a fake GitHub serving a local git repository, on amd64
  and arm64: a push is tested, built and released (checks green, deployment
  success); the next push goes out by canary with no failed request; a push
  that passes its tests but fails 30 % of requests is rolled back, the email
  says why and GitHub's deployment fails with the 5xx rate; a pull request
  gets a preview and a comment, and closing it removes the preview while
  production keeps serving
  - fixed on the way: hosts Zyphron does not serve got Caddy's empty 200
    (looks like a live site); they now get 404. A run cut off by a server
    restart left its GitHub check in progress; it now fails with the reason
- 2026-12-04, Phase 1b final review (independent reviewer, whole branch). It
  found 1 critical and 8 important problems; all are fixed, each with a test
  that failed first (the database ones run in CI):
  - a Dockerfile path in `zyphron.yaml` could name any host file; the server
    (root) read it and the build error showed it in the GitHub check, e.g. the
    master key. Repository paths now never leave the checkout, symlinks included
  - the registry (no authentication), BuildKit and Postgres were on the network
    every app and preview joins; they now have their own networks
  - one pipeline run at a time by default (the rest wait queued)
  - closing a pull request stops its runs (a late run used to deploy a preview
    after the close) and frees its images even when no preview existed
  - a preview shows on GitHub as in progress until its release is ready
  - previews no longer get production's environment (anyone who can open a pull
    request runs code in them); only `preview: env:` from `zyphron.yaml`
  - service env is sealed at rest with the master key
  - `zyphron.yaml` settings that deploys do not apply yet are named in a warning
- **Phase 1b done** ([plan](plans/2026-12-04-phase-1b-builds-pipelines.md)).
- 2026-12-05, Phase 1c Tasks 2-10: domains (base, sslip.io quick start, custom domains verified by DNS), HTTPS
  with on-demand certificates only for served names, wildcard certificates by DNS-01 with Zyphron's Caddy build,
  per-project Cloudflare proxy switch, limits by stack and the OOM rule, host pressure events and the optional
  ballast, certificate expiry and silent agent/watcher alerts, self-deploy with the agent as keeper, agent upgrade.
- 2026-12-08, Phase 1c Tasks 11-12:
  - `zyphron watch`, the outside-in watcher (its own `watch` token kind; heartbeats and targets only):
    `incident.site_down` from the server, its own email when the server is unreachable, targets cached on disk
  - install profiles: `lite` (Postgres and Caddy, image deploys only) and `full`; `install.sh --profile`;
    `server init --base-domain` or `--quick-start --public-ip`, written to `/etc/zyphron/zyphron.env`
  - staging behind an existing Caddy edge: one site file plus one global option, checked on Caddy 2.11
    (`deploy/staging/`); the agent serves the ask check for an edge in front (`--caddy-ask-listen`)
  - end to end: HTTPS for a custom domain only once its DNS points here (Pebble), and self-deploy (v1 hands
    over from the host, v2 released by v1 with zero failed requests under load, v3 without its database
    reverted by the keeper with an email naming the error)
  - the server now listens before its database answers and says why on `/healthz` (503); the keeper quotes it
  - fixed on the way:
    - a rollback stopped the candidate in the same pass that moved traffic off it, before Caddy had the
      weights: 502s under load. Versions now drain 5 s first; a promoted canary's old stable too
    - the default memory ceiling grew with every OOM raise; the first raise pins it
    - every e2e agent removed other tests' containers on the shared Docker (CI's `TestOOMKillSeen`);
      each test now has its own scope label

## Decisions made without the owner (Phase 0)
Each one says what it costs if it is wrong. Full list in the Phase 0 commits.
- The Caddy admin API is a Unix socket, so app containers cannot reconfigure it.
- Backups are two restic snapshots (database, files); a dump that fails part-way
  is forgotten.

## Decisions made without the owner (Phase 1a)
Full list with costs in the Phase 1a ledger and commits.
- Release analysis runs in the agent, so a rollback never waits for the server;
  email is sent by the server (events wait in the agent's disk queue).
- Readiness is "running and not restarting" plus an HTTP answer below 500 on the
  health path (default `/`) on 3 consecutive ticks. The probe goes through a
  Caddy server on a Unix socket next to the admin socket, so it works wherever
  Caddy can reach the app (also on Docker Desktop).
- A rollback inside the blue-green hold is a new release, so it waits for the
  new containers to be ready (seconds) instead of switching to the warm ones at
  once as the spec says; switching instantly is planned for Phase 1c. The site
  keeps serving meanwhile.
- A release command (migrations) runs once before traffic shifts; if the agent
  restarts while it runs, the release fails rather than running it twice.
- If stable dies during a canary, the release holds; a breach seen meanwhile
  rolls back once stable is healthy again.
- `rollback` releases an earlier image again under the service's strategy
  (blue-green by default, so traffic moves at once after readiness).
- Admission control defaults to host memory minus 2 GiB (`--allocatable-mb`).
- Emails waiting for a retry are lost if the server restarts (the events stay
  in the feed).
- Image retention ("keep 5") is done in 1b with the registry; images from other
  registries are never deleted.

## Decisions made without the owner (Phase 1c)
- The default memory ceiling (4x the limit) is pinned into `max_memory_mb` at the first OOM raise.
- Watch tokens are a third token kind; the watcher's targets are every routed host, previews included.
- Migration 0015 drops and re-adds the tokens kind check (a widening, marked with a `-- contract:` comment).
- The server retries its database every 2 s with `/healthz` answering 503, instead of exiting.
- Zyphron's server container gets its database from `ZYPHRON_DB` env; its host side is configurable
  (`--self-*` flags) so the self-deploy test runs without root.
- Staging needs one global `on_demand_tls` option on the edge besides the site file (Caddy keeps the ask
  endpoint global); both are removable.
- The base-image architecture check connects only to public addresses (checked on the dialled
  address, so DNS, redirects and token realms are covered) and ignores proxy settings; an image on a
  private registry is not checked and is left to BuildKit.
- A stale Caddy admin socket needs no cleanup: checked on 2026-12-08 that Caddy 2.11 starts its admin
  endpoint over a socket file left by a `kill -9`ed process.
- Generated hosts can coincide (service `api` of project `x` and project `api-x` both make `api-x`):
  the compiler routes such a host to the first service, and the API refuses the change that would
  create the clash. Project and service names `pr-<n>[-...]` are kept for previews.
- OOM kills are detected from Docker's `oom` event or, since Docker on cgroup v2 sometimes sends none
  (seen on GitHub's Ubuntu 24.04 runners), from a `die` with exit 137 that no `kill` event from Docker
  explains. An app that itself exits with 137 would count as an OOM kill.
- The self-deploy e2e test builds the binary on the host into the Dockerfile's final stage; CI builds
  `deploy/server/Dockerfile` itself in its own job.

- Phase 1c final review outcome (each fix has a test that failed first):
  - fixed: DNS token sealed and passed to Caddy by a tmpfs env file, not the plan (`plan.Container.EnvFile`,
    system components only); keeper `/v1/whoami` check and one 60 s budget; keeper counts only a poll the
    new server answered (release stamp) and fails without a probe; the agent emails a failed self-deploy
    itself; OOM raise clamped to the ceiling and once an hour enforced by the server; expand-only lint
    catches DROP/TYPE without COLUMN; dual-stack `--public-ip`; sslip.io/nip.io custom domains refused;
    upgrade mirror and signature rule fixed at install, signer pinned to the release workflow on a tag,
    downgrades refused without `--allow-downgrade`; watcher emails site changes the server missed; no SMTP
    URL in argv; one meminfo parser; docs layout/architecture.
  - not changed: the ask endpoint refuses `<base>` outside self-deploy (nothing serves it; the plan's
    governing rule is "only hostnames Zyphron serves"); a re-PUT does not undo a raise unless `--memory` is
    given (deploy sends only the flags given); the OOM rule keeps its ceiling check (tested; the server
    enforces the ceiling too).
  - kept beyond the plan: `server token create --kind owner|agent` too; self-deploy refuses replicas > 1
    and release commands (blue-green of one server); the ballast runs the agent's static binary
    bind-mounted into `alpine` (Docker cannot create a container from `scratch`, which is not an image); an unknown watch token gets 401.

## Decisions made without the owner (Phase 1b)
Full list with costs in the Phase 1b ledger and commits.
- Railpack is not built in; a repository without a Dockerfile or a known
  framework fails with a message. Compose files are not imported yet.
- `zyphron.yaml` builds (Dockerfile, context, tests, previews) but its service
  settings (port, health, replicas, resources, strategy, release command, env)
  are not applied yet; each run warns about the ones it skips.
- The registry has no authentication; only BuildKit and the host's loopback
  reach it. A collaborator's Dockerfile `RUN` step could still delete images.
- Previews get only `preview: env:`; production env never reaches them.
- Check runs have no link to a page yet (the dashboard has one per run); their summary
  shows the last 50 log lines and `zyphron logs <run>`.
- The master key is in the backups only when `paths` has `/etc/zyphron` (the sample does), and the restic
  password then unlocks both: keep a copy of each elsewhere (INSTALL.md, Backups).

## Known small issues (deferred)
- From the Phase 1b review:
  - test jobs have no disk limit (Docker needs an XFS quota backend for one)

## Gates that need the owner
These are never done automatically:
- Any change on the production server (Phase 1 staging site file, Phase 2 migration).
- Creating the GitHub App (`zyphron github setup`, then installing it on repositories),
  moving the base domain's DNS to Cloudflare, creating API tokens.
- Giving the server a public https URL for GitHub (a DNS name and a proxy route to
  `127.0.0.1:7800`, then `--public-url`).
- Creating an email account for notifications (Resend or SMTP), verifying the
  sender domain's DNS records with Resend, and putting the key on the server
  (`ZYPHRON_RESEND_KEY_FILE` or `ZYPHRON_SMTP_URL`, see docs/INSTALL.md).
- Tagging a release: the release workflow signs the files and makes a draft, which the owner publishes.
- Merging pull requests into `main`.
- Phase 1c will need (none done automatically): DNS records for the base domain
  (`<base>` and `*.<base>`), a DNS provider token for wildcard certificates
  (scoped to that zone), a Cloudflare token for the proxy switch, a second
  machine for the outside-in watcher and the staging site file on an existing edge.
