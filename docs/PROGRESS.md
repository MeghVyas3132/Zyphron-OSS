# Build progress

The single place to see where the Go rewrite stands and what happens next.
Updated at the end of every work session.

## Now
- Phase 1b plan: [plans/2026-12-04-phase-1b-builds-pipelines.md](plans/2026-12-04-phase-1b-builds-pipelines.md)
- Branch: `go-rewrite` (based on the docs PR #1 branch), pushed; CI green on amd64 + arm64
- Current task: Phase 1b final review (whole branch, independent reviewer), then Phase 1c
- Next plan (written, starts after the review): [plans/2026-12-04-phase-1c-domains-selfdeploy.md](plans/2026-12-04-phase-1c-domains-selfdeploy.md)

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

## Decisions made without the owner (Phase 0)
Each one says what it costs if it is wrong. Full list in the Phase 0 commits.
- The edge handover is **not ready for a production host**: it is rehearsed with
  Zyphron's Caddy on the host network, but `system.yaml` runs it as a bridge
  container (client IPs, docker-proxy, UDP/443, IPv6 and the permanent step are
  not settled). Roadmap task "edge topology" before Phase 2. Cost if wrong: none
  until someone runs it on a real host first; its README says not to.
- Phase 0 rehearses on Docker-in-Docker, not a VM; an Ubuntu 22.04 arm64 VM
  rehearsal comes before Phase 2.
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

## Known small issues (deferred)
- From the Phase 1a review:
  - events can be lost if the agent crashes between saving release state and queueing them
  - the release command has no timeout; an abort or a newer release leaves it running
  - low traffic between the sample minimum and the request minimum advances a
    step without a "low traffic" event; a blue-green watch with no requests promotes silently
  - after an agent restart the metrics window starts empty while step timers continue
  - email: one stuck message delays the others (up to ~36 min of retries);
    permanent 4xx errors are retried; Resend calls carry no idempotency key
  - secrets in argv: `--smtp-url` with a password and `--token`; add `*-file` flags
  - `KeepReleases` in the policy is validated but unused (retention keeps 5)
  - `events --follow` can skip an event written by a concurrent transaction
  - lowering replicas leaves the extra replicas running (unrouted) until the next release
  - a failed plan publish after agent events is only logged
- Status reports can arrive out of order; an older one may overwrite a newer one.
- The Caddy client opens a new connection pool per call.
- Backups: a partial snapshot's cleanup can be skipped on cancellation; the
  restore-test Postgres has no memory limit; backup images are always pulled.
- Plan validation does not check empty names, service name characters or mount targets.
- The end-to-end test reconciles the developer's real Docker; scope it by label.
- `plan apply --token` puts the token in argv.
- install.sh's cosign identity accepts any workflow; actions pinned by tag, not SHA.
- A stale Caddy admin socket after an unclean exit is not cleaned up.
- `Route.TLS` is unused.
- Missing tests: malformed or hung server responses, proxy retry at agent level,
  real Caddy over the Unix socket.
- The agent re-applies Caddy only when routes change; a lost Caddy config volume
  is not noticed until then.

## Gates that need the owner
These are never done automatically:
- Any change on the production server (Phase 1 staging site file, Phase 2 migration).
- Creating the GitHub App (`zyphron github setup`, then installing it on repositories),
  moving `zyphron.art` DNS to Cloudflare, creating API tokens.
- Giving the server a public https URL for GitHub (a DNS name and a proxy route to
  `127.0.0.1:7800`, then `--public-url`).
- Creating an email account for notifications (Resend or SMTP), verifying the
  sender domain's DNS records with Resend, and putting the key on the server
  (`ZYPHRON_RESEND_KEY_FILE` or `ZYPHRON_SMTP_URL`, see docs/INSTALL.md).
- Opening a pull request from `go-rewrite` and merging it (PR #1 holds the design docs).
- Tagging the first release (`v0.1.0`): the release workflow signs and publishes a draft.
- Merging pull requests into `main`.
- The new dashboard design (to be made with the owner). The dashboard moved from
  Phase 1c to Phase 1d so it starts after that design session; until then
  everything is reachable from the CLI and the API.
- Phase 1c will need (none done automatically): DNS records for the base domain
  (`<base>` and `*.<base>`), a DNS provider token for wildcard certificates
  (scoped to that zone), a Cloudflare token for the proxy switch, a second
  machine for the outside-in watcher (a free OCI AMD micro instance in the
  design), and the staging site file on the reference server's existing edge.
