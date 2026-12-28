# Phase 2: migration (code half)

Design: [§8](../design/2026-12-04-zyphron-design.md#8-migrating-the-existing-apps-in-zero-downtime)
and [§7.17](../design/2026-12-04-zyphron-design.md#717-adopted-containers-owner-never-restart-them-mechanics-call).

Phase 2 is done when every existing hostname is served through Zyphron with zero failed
requests during the cutovers. Running the migration on the server is an owner gate. This
plan builds and tests everything the migration needs, on the local Docker and the replica
VM, so the owner's session is running a rehearsed runbook.

Rules as before: TDD (a failing test first), signed-off commits, no AI attribution,
expand-only migrations, CI green on amd64 and arm64.

## Tasks

Status 2026-12-08: all ten done (commits on `go-rewrite`, each with its tests), then reviewed (standards
and spec) and the findings fixed. Where the build differs from the text below:
- Task 5 covers health; an adopted container that is routed is measured by its route, like any host.
- Task 7: the import deploys the services next to the old containers but does not move hostnames; the
  runbook moves each one with `zyphron domains add` while k6 watches, so the owner decides when.
- Task 8 is `zyphron import archive <compose-project>` (not an `--archive` flag): it runs later, after the
  cutover, and refuses a home directory, a directory with no compose file, or one a container still mounts.
- Drift, missing and cron-failure state is kept in the agent's memory: after an agent restart a problem
  still standing is reported once more (better a repeat than silence).

1. **Adopted containers: model and API.** A table `adopted` (name, container id,
   compose project/service, recorded spec: image digest, env, mounts, networks, ports,
   restart policy; project it belongs to). `zyphron adopt <container> --project p
   [--as name]` records it through the agent's inspection (the server never talks to
   Docker). Listing and un-adopting (forget, never stop).
2. **Adopted containers in the plan.** `plan.Adopted{Name, ContainerID, Networks,
   MemoryMB, CPUs, Restart, Spec}`. The agent never creates, stops, restarts or removes
   one (a test proves reconcile, prune and orphan cleanup skip it). Live changes only:
   `docker network connect`, `docker update` (limits, restart policy).
3. **Routing to an adopted container.** A route's upstream can name an adopted
   container (its name on a shared network); the compiler and validation accept it.
4. **Drift and re-attach.** After a host or Docker restart the agent finds the
   container by id, then by compose labels and name; compares the recorded spec and
   raises `incident.adopted_drift` (or `incident.adopted_missing`) once per change.
5. **Health and metrics for adopted containers.** Docker health state and, when
   routed, the access-log metrics, like services.
6. **Backups of adopted databases.** Backup sources become a list (each a container,
   database, user); the restore test runs per database.
7. **Compose import.** `zyphron import compose <dir>` reads a Compose project and
   proposes: stateless services become Zyphron services with the same image, env,
   volumes and networks (blue-green from the old container: the route moves after the
   watch); stateful ones (named volumes plus a known database or store image) are
   proposed for adoption. Dry run by default; `--apply` creates them.
8. **Archive a Compose directory.** After a cutover, `zyphron import compose --archive`
   renames the directory (`<dir>.migrated-<date>`) and writes a README in its place so
   `docker compose up` cannot recreate it.
9. **Cron jobs.** A service's `cron:` entries (schedule, command) run as jobs in the
   service's stable image on the agent, with its env; results in the feed, failures
   emailed. Replaces the paying app's host crontab entries.
10. **Migration runbook and checks.** `docs/MIGRATION.md`: each §8 step with commands,
    the k6 check that must show zero failed requests, and its rollback; a k6 script
    under `test/k6/`; a replica-VM rehearsal checklist.

## Not in this plan (gates or later)

- Running any step on the production server; reading its Caddyfile or Compose files.
- Garage (since dropped, D19).
