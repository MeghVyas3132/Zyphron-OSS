# Build progress

The single place to see where the Go rewrite stands and what happens next.
Updated at the end of every work session.

## Now
- Phase 0 plan: [plans/2026-12-04-phase-0-foundation.md](plans/2026-12-04-phase-0-foundation.md)
- Branch: `go-rewrite` (based on the docs PR #1 branch)
- Current task: Task 11 (system components, release pipeline, installer), then Task 12 (Phase 0 verification)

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

## Gates that need the owner
These are never done automatically:
- Any change on the production server (Phase 1 staging site file, Phase 2 migration).
- Creating the GitHub App, moving `zyphron.art` DNS to Cloudflare, creating API tokens.
- Merging pull requests into `main`.
- The new dashboard design (to be made with the owner).
