# Build progress

The single place to see where the Go rewrite stands and what happens next.
Updated at the end of every work session.

## Now
- Phase 1a plan: [plans/2026-12-04-phase-1a-releases.md](plans/2026-12-04-phase-1a-releases.md)
- Branch: `go-rewrite` (based on the docs PR #1 branch), pushed; CI green on amd64 + arm64
- Current task: Phase 0 final review fixes, then Phase 1a Task 1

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
- **Phase 0 done** ([plan](plans/2026-12-04-phase-0-foundation.md)).

## Gates that need the owner
These are never done automatically:
- Any change on the production server (Phase 1 staging site file, Phase 2 migration).
- Creating the GitHub App, moving `zyphron.art` DNS to Cloudflare, creating API tokens.
- Creating an email account for notifications (Resend or SMTP) and putting its key on the server.
- Opening a pull request from `go-rewrite` and merging it (PR #1 holds the design docs).
- Tagging the first release (`v0.1.0`): the release workflow signs and publishes a draft.
- Merging pull requests into `main`.
- The new dashboard design (to be made with the owner).
