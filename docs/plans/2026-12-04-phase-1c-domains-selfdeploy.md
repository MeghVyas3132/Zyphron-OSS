# Phase 1c — Domains, TLS, Resource Rules, Self-Deploy and the Outside-in Check Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every app is reachable over HTTPS: under the base domain (a wildcard certificate when the DNS provider has an API), on `sslip.io` names before any DNS exists, and on custom domains that Zyphron verifies before it asks for a certificate. Every container has memory and CPU limits, and the OOM rule acts and notifies. Zyphron releases its own server blue-green, with the agent as keeper. An outside-in watcher notices when the whole server is down.

**Architecture:**
- **Domains** live in Postgres. The server polls DNS for custom domains until they point at the server (or at Cloudflare's proxy). Verified hostnames are compiled into routes with `TLS: true`.
- **TLS:** Caddy obtains certificates:
  - HTTP-01/TLS-ALPN per hostname, through on-demand TLS whose `ask` endpoint is served by the server and allows only registered hostnames;
  - DNS-01 for `*.<base>` when a DNS provider is configured, with Zyphron's own Caddy build that includes the `caddy-dns` modules.
- **Resource rules** run in the agent, which sees OOM kills and host pressure first. The server sets each service's limits and its maximum.
- **Self-deploy:**
  - Project `zyphron`, service `server`, runs as a container from an image built by Zyphron's pipeline.
  - The agent recognises that service. After the blue-green switch it checks the new server's health, API and Postgres, and if they fail it switches back on its own, because the server it would ask is the broken one.
- **Outside-in:** `zyphron watch` runs on another machine. It probes public URLs, sends heartbeats to the server, and emails directly when the server cannot be reached. The server raises an incident when heartbeats or the agent go quiet.

**Tech Stack:**
- Go 1.27 and the existing packages.
- Caddy 2.11: automatic HTTPS, on-demand TLS, `tls.automation.policies`, `trusted_proxies`.
- `xcaddy` in a Dockerfile for `ghcr.io/<owner>/zyphron-caddy`.
- Pebble (`ghcr.io/letsencrypt/pebble`) as the ACME server in tests.
- `net.Resolver` with an injectable dialer for DNS checks.
- Docker events (`oom`, `die`) through moby.
- `/proc/meminfo`, `statfs` and `/proc/pressure/*` for host pressure.

**Spec:** [docs/design/2026-12-04-zyphron-design.md](../design/2026-12-04-zyphron-design.md): §7.7, §7.11 (events, outside-in), §7.12, §7.13, §7.15, §8 (staging), §9 Phase 1.

## Scope note
The roadmap put "dashboard" in 1c. The dashboard's look is an owner gate (it is designed with the owner), so the dashboard moves to **Phase 1d**, after that design session. Phase 1d covers passkey login, recovery codes, the first-run setup token, server-rendered pages, SSE and OpenAPI. Everything in 1c is reachable from the CLI and the API.

## Global Constraints

- Everything in the Phase 0, 1a and 1b Global Constraints still holds.
- **Hostnames stay one label deep under the base domain:** `<project>.<base>`, `<service>-<project>.<base>`, `pr-<n>-<project>.<base>`. The dashboard is at `<base>`, and project `zyphron` also answers at `zyphron.<base>`.
- **Quick start:** with no base domain, names are `<project>.<ip-with-dashes>.sslip.io`, still one label deep, and certificates come per hostname over HTTP-01.
- **Certificates are only ever requested for hostnames Zyphron serves.** The `ask` endpoint answers 200 only for:
  - a hostname compiled into the current plan;
  - a verified custom domain;
  - `<base>` itself.
  Everything else gets 404, which stops a stranger's SNI from burning the Let's Encrypt limit (50 new certificates per registered domain per week).
- **A custom domain is routed only after verification:** its A/AAAA records resolve to the server's public IPs, its CNAME resolves to `<project>.<base>`, or it resolves to a Cloudflare IP while the project's proxy switch is on. It is re-checked every 6 hours; one that has failed for 72 hours is unrouted, and the owner is emailed.
- **The Cloudflare token** is sealed like every other credential. It is scoped to the base domain's zone, and the owner creates it (a gate). `CF-Connecting-IP` is trusted only from Cloudflare's published ranges, which are compiled into the config. The proxy switch is off by default.
- **Limits:**
  - Every app container gets memory and CPU limits.
  - Defaults by stack: 256 MB for Go and static sites, 512 MB for Node, Bun and Python, 0.5 CPU each.
  - A service may override them, up to its `max_memory_mb` (default 4× its limit, capped at allocatable memory).
- **OOM rule:**
  - ≥ 3 OOM kills of one service in 30 minutes, with host headroom (allocatable minus committed ≥ the step): raise its memory by one step (×1.5, rounded up to 64 MB) up to its maximum, and send email plus a feed event.
  - Otherwise open an incident `incident.oom`.
  - At most one raise per service per hour.
- **Host pressure events, each with a 15-minute hysteresis:**
  - memory available < 10 %;
  - disk free < 10 % on `/var/lib/docker` and `/var/lib/zyphron`;
  - CPU PSI `some avg60` > 50 %.
- **The ballast manager is off by default.** When on, it holds `max(0, floor − used)` with `floor` = 25 % of host memory, shrinks as usage grows, and is released at once under memory pressure. It is one container with an `oom_score_adj` of 1000.
- **Self-deploy safety:**
  - Migrations are expand/contract. A test refuses any migration with `drop`, `rename` or `alter … type` unless the file carries the comment `-- contract: <release that stopped using it>`.
  - The keeper checks are:
    - `GET /healthz` returns 200, which includes a database ping;
    - `GET /v1/whoami` with the agent token returns 200;
    - the agent's next long-poll succeeds.
    All three must pass within 60 s, or the switch is reverted.
- **Agent upgrade:**
  - Download only from the release URL configured at install.
  - Verify the archive's SHA-256 against `checksums.txt`. Verify the cosign signature of `checksums.txt` when `cosign` is on the PATH, and refuse when the install was made with `--require-signature`.
  - Swap the binary with `rename(2)` on the same filesystem and keep the old binary as `zyphron.prev`, then restart the systemd unit.
  - Containers and Caddy keep running.
- **The outside-in watcher:**
  - It has its own token kind (`watch`), which can post heartbeats and nothing else.
  - It probes every 60 s, and two failures in a row count as down.
  - Email is sent once per state change, from the watcher's own SMTP/Resend settings.
- **Owner gates (never automated):**
  - DNS records for the base domain;
  - the Cloudflare token;
  - the machine the watcher runs on;
  - pushing the Caddy and server images to a public registry, which happens on a tag;
  - the staging site file on the production server;
  - every step on the production server.

## Review Focus

1. **Hostile SNI or Host headers:**
   - A flood of TLS handshakes for random names under, or outside, the base domain must not trigger ACME orders.
   - The `ask` endpoint must stay cheap: an in-memory set rebuilt on each plan publish, with no DB query per request. Tested in Task 3.
2. **A custom domain moves away after verification:** someone repoints it elsewhere, and it must be unrouted after the grace period. A domain added to two projects must be refused. Tested in Task 2.
3. **A self-deploy whose new server starts but cannot reach Postgres, or whose migration fails half-way:**
   - The keeper reverts, and the old server keeps working against the expanded schema.
   - The agent never deletes the previous server container before the checks pass.
   Tested in Tasks 9 and 12.
4. **An OOM loop on a full host:** no raise happens without headroom, no raise goes past the maximum, raises are limited to one per hour, and an incident opens instead. Tested in Task 6.
5. **An agent upgrade interrupted between download and swap, or a tampered archive:** the running binary is untouched, and `zyphron.prev` is kept for a manual rollback. Tested in Task 10.

---

### Task 1: Instant blue-green rollback inside the hold

> **Dropped (ruling in the ledger):** the machine's own rollback during the watch and `abort` already switch back instantly; only a manual `rollback` after promotion, inside the hold, starts new containers, and making that instant would make two releases share one version's containers. Kept as the Phase 1a decision.

The Phase 1a ruling deferred this. A rollback during `BlueGreenHold`, while the previous version's containers are still running and ready, switches traffic back at once: one Caddy update, with no new containers.

**Files:**
- Modify: `internal/release/machine.go`, `internal/agent/release.go` (or wherever the machine is driven)
- Test: `internal/release/machine_test.go`

**Interfaces:**
- Produces: the event `release.rolled_back` with `data.instant = true`.

- [ ] **Step 1:** Write the failing test `TestBlueGreenRollbackInsideHoldIsInstant`:
  - drive the machine to the promoted-hold state, then roll back;
  - assert the next tick's weights are `stable 100 / new 0`, with no `start` action;
  - assert the old containers are kept and the new ones are retired after the drain.
  Add `TestBlueGreenRollbackAfterHoldIsARelease`, which keeps today's behaviour.
- [ ] **Step 2:** Run `go test ./internal/release -run BlueGreenRollback`. Expected: FAIL for the instant case.
- [ ] **Step 3:** Implement. In the hold, `Rollback` moves the release to `rolling_back` with the previous version as the target, and it skips readiness when that version's replicas are already ready.
- [ ] **Step 4:** Run `go test -race ./internal/release ./internal/agent`. Expected: PASS.
- [ ] **Step 5:** Commit `feat(release): instant blue-green rollback inside the hold`.

### Task 2: Domains (base, sslip.io quick start, custom domains with DNS verification)

**Files:**
- Create:
  - `internal/server/db/migrations/0011_domains.sql`
  - `internal/server/db/domains.go`
  - `internal/server/domains/verify.go`
  - `internal/server/api/domains.go`
  - `internal/cli/domains.go`
- Modify:
  - `internal/server/compile/compile.go` (`Base.PublicIPs`, `Base.SSLIP`, `Project.Domains`)
  - `internal/cli/server.go` (`--base-domain`, `--public-ip`)
- Test:
  - `internal/server/domains/verify_test.go`
  - `internal/server/compile/compile_test.go`
  - `internal/server/db/domains_integration_test.go`
  - `internal/server/api/domains_test.go`

**Interfaces:**
- Produces:
  - Table `domains(host text primary key, project text references projects, service text, status text check (status in ('pending','verified','failing')), cname_target text, checked_at, verified_at, failing_since, created_at)`.
  - `db.(*DB).AddDomain(ctx, project, service, host string) error`, which returns `ErrDomainTaken` when the host belongs to another project.
  - `ListDomains(ctx, project string) ([]Domain, error)`, `RemoveDomain(ctx, host string) error`, `SetDomainStatus(ctx, host, status string, at time.Time) error`.
  - `domains.Resolver` interface `{ LookupHost(ctx, host) ([]string, error); LookupCNAME(ctx, host) (string, error) }`.
  - `domains.Verifier{Resolver, PublicIPs []netip.Addr, Base string, Cloudflare func(netip.Addr) bool}.Check(ctx, d db.Domain, proxied bool) (ok bool, why string)`.
  - `domains.Poller{Store, Verifier, Every time.Duration, Grace time.Duration, Feed, Publish func(ctx)}`.
  - `compile.Base{Domain, SSLIP bool, PublicIP netip.Addr, ...}`, and `compile.Host(base Base, label string) string`, which returns `label.<base>` or `label.<ip-dashed>.sslip.io`.
  - `compile.Service.Domains []string` (verified only). Every route gets `TLS: true` when `Base.TLS`.
  - API:
    - `POST /v1/projects/{p}/domains {host, service}` returns `{host, status, record: {type, name, value}}`;
    - `GET /v1/projects/{p}/domains`;
    - `DELETE /v1/projects/{p}/domains/{host}`.
  - CLI: `zyphron domains add <project>[/<service>] <host>`, `domains list <project>`, `domains remove <project> <host>`.
  - Feed kinds: `domain.verified`, `domain.failing`, `domain.unrouted`. `domain.unrouted` is emailed.

- [x] **Step 1:** Write the failing tests:
  - `TestHostQuickStartUsesSSLIP`: `Host({SSLIP: true, PublicIP: 203.0.113.7}, "shop")` returns `shop.203-0-113-7.sslip.io`.
  - `TestVerifyARecord`, `TestVerifyCNAME`, `TestVerifyCloudflareOnlyWhenProxied`, `TestVerifyWrongIPSaysWhich`: the reason names the IPs found and the IPs wanted.
  - `TestPollerUnroutesAfterGrace`: a fake clock; failing for 71 h stays routed, failing for 72 h is unrouted and the plan is published.
  - `TestDomainRecordForApex`: an apex domain gets an A record; a subdomain gets a CNAME to `<project>.<base>`.
  - `TestCompileRoutesVerifiedDomainsOnly`.
  - Integration `TestDomainTakenByOtherProject`.
  - API `TestAddDomainRefusesBaseSubdomains`: hosts under the base domain are refused, because they are Zyphron's own.
- [x] **Step 2:** Run `go test ./internal/server/... ./internal/cli`. Expected: FAIL (undefined).
- [x] **Step 3:** Implement. Names are lowercased and IDNA-normalised (`golang.org/x/net/idna` Lookup profile). Hosts that are IPs, single labels or wildcards are refused.
- [x] **Step 4:** Run `go test -race ./...` and `go vet -tags integration ./...`. Expected: PASS (the DB tests run in CI).
- [x] **Step 5:** Commit `feat(domains): base domain, sslip.io quick start and verified custom domains`.

### Task 3: HTTPS through Caddy (HTTP-01/TLS-ALPN, on-demand TLS with `ask`)

**Files:**
- Modify:
  - `internal/proxy/caddy_config.go` (`Options.ACME`, `Options.AskURL`, route TLS)
  - `internal/server/api/api.go` (`GET /api/tls/ask?domain=`)
  - `internal/cli/agent.go` and `internal/cli/server.go` (flags)
  - `deploy/system.yaml`
- Create: `internal/server/api/tls.go`
- Test:
  - `internal/proxy/caddy_config_test.go`
  - `internal/proxy/tls_integration_test.go` (Caddy + Pebble)
  - `internal/server/api/tls_test.go`

**Interfaces:**
- Produces:
  - `proxy.ACME{CA, Email string; Insecure bool /* tests: trust Pebble */}`.
  - `Options{AutoHTTPS: true, ACME, AskURL}` renders:
    - `tls.automation.policies` with `on_demand: true` for hosts outside the wildcard;
    - `tls.automation.on_demand.permission = {"module":"http","endpoint":AskURL}`;
    - an HTTP→HTTPS redirect.
  - `api.TLSAsk` is a hostname set, swapped atomically each time a plan is published. The `ask` endpoint is reachable only on loopback and the zyphron network: it is served by the server's internal listener, never through the public route.

- [x] **Step 1:** Write the failing tests:
  - `TestConfigTLSRoutesUseOnDemand`;
  - `TestConfigRedirectsHTTP`;
  - `TestAskAllowsOnlyServedHosts`: a plan host gives 200, a verified custom domain gives 200, a random subdomain gives 404, and a pending custom domain gives 404;
  - `TestAskIsInMemory`: no store calls per request.
  Then `TestCaddyGetsCertificateFromPebble` (integration):
  - Pebble with `PEBBLE_VA_ALWAYS_VALID=1`, Caddy with `acme_ca` set to Pebble, and the Pebble root trusted.
  - Assert an HTTPS GET with SNI `shop.e2e.test` returns 200, and its certificate's issuer is Pebble.
  - Assert SNI `stranger.e2e.test` fails the handshake, and Pebble's `/orders` counter is unchanged.
- [x] **Step 2:** Run the tests. Expected: FAIL.
- [x] **Step 3:** Implement. The `ask` server listens on `127.0.0.1:7801` and on the server container's zyphron network address in self-deploy (Task 9).
- [x] **Step 4:** Run `go test -race ./internal/proxy ./internal/server/api` and `go vet -tags integration ./...`. Expected: PASS, with the integration test passing in CI.
- [x] **Step 5:** Commit `feat(tls): automatic HTTPS with on-demand certificates for served hosts only`.

### Task 4: Wildcard certificates by DNS-01 and Zyphron's Caddy build

**Files:**
- Create:
  - `deploy/caddy/Dockerfile` (xcaddy with `caddy-dns/{cloudflare,route53,digitalocean,hetzner,porkbun,googleclouddns,ovh,desec,gandi,namecheap}`, each pinned)
  - `internal/proxy/dns.go`
- Modify:
  - `internal/proxy/caddy_config.go`
  - `.github/workflows/release.yml` (build and push the image on tags; an owner gate by being tag-only)
  - `.github/workflows/ci.yml` (build the image, no push, and run `caddy list-modules`)
  - `deploy/system.yaml` (image `ghcr.io/meghvyas3132/zyphron-caddy:<version>`, falling back to `caddy:2.11-alpine` when no DNS provider is set)
  - `internal/cli/server.go` (`zyphron dns set <provider> --token-file`, sealed)
- Test: `internal/proxy/dns_test.go`, plus a CI step that runs the image build smoke test.

**Interfaces:**
- Produces:
  - `proxy.DNSProvider{Name string; Config map[string]string}` gives the `dns` challenge provider JSON. Secrets go in as `{env.ZYPHRON_DNS_*}` placeholders, never inline. The agent passes them as the Caddy container's env from the sealed store, through the plan's `EnvFile`.
  - `proxy.Providers` lists the supported names. An unknown name is refused when it is set.
  - The config has one policy, `subjects: ["*.<base>", "<base>"]`, using DNS-01, ahead of the on-demand policy.

- [x] **Step 1:** Write the failing tests:
  - `TestWildcardPolicyComesFirst`;
  - `TestDNSSecretsNeverInline`: the rendered JSON contains `{env.ZYPHRON_DNS_API_TOKEN}` and never the token;
  - `TestUnknownProviderRefused`;
  - `TestNoProviderMeansNoWildcard`.
- [x] **Step 2:** Run `go test ./internal/proxy`. Expected: FAIL.
- [x] **Step 3:** Implement. Pin every module with `@vX.Y.Z` in the Dockerfile. A provider whose `caddy-dns` repo has had no release in 18 months is dropped; ledger which ones.
- [x] **Step 4:** Run `go test -race ./internal/proxy`. Expected: PASS. CI builds the image, and `caddy list-modules | grep dns.providers.cloudflare` succeeds.
- [x] **Step 5:** Commit `feat(tls): wildcard certificates by DNS-01 with Zyphron's Caddy build`.

### Task 5: Cloudflare proxy switch and trusted client IPs

**Files:**
- Create: `internal/cloudflare/client.go`, `internal/cloudflare/ranges.go` (ranges as of 2026-12-04, with a `go generate` refresh from `https://www.cloudflare.com/ips-v4` and `/ips-v6`)
- Modify:
  - `internal/server/api/projects.go` (`PUT /v1/projects/{p}/cloudflare {proxied: bool}`)
  - `internal/proxy/caddy_config.go` (`trusted_proxies` static ranges + `client_ip_headers: ["CF-Connecting-IP"]`, only when any project is proxied)
  - `internal/cli/projects.go` (`projects cloudflare <p> on|off`)
- Test: `internal/cloudflare/client_test.go` (httptest fake API), `internal/proxy/caddy_config_test.go`

**Interfaces:**
- Produces:
  - `cloudflare.Client{Token, API, HTTP}.SetProxied(ctx, zone, name string, on bool) error`: it looks up the zone id by name, finds the A/AAAA/CNAME record by name, and PATCHes `proxied`.
  - `cloudflare.Contains(netip.Addr) bool`.

- [x] **Step 1:** Write the failing tests:
  - `TestSetProxiedPatchesEveryRecordOfName`;
  - `TestSetProxiedNoRecordSaysSo`;
  - `TestTrustedProxiesOnlyWhenProxied`;
  - `TestContainsCloudflareRanges` (104.16.0.1 is in, 8.8.8.8 is out).
- [x] **Step 2:** Run `go test ./internal/cloudflare ./internal/proxy`. Expected: FAIL.
- [x] **Step 3:** Implement. Without a token, the API answers 409 "no Cloudflare token: `zyphron dns set cloudflare --token-file`".
- [x] **Step 4:** Run `go test -race ./...`. Expected: PASS.
- [x] **Step 5:** Commit `feat(cloudflare): per-project proxy switch, client IPs trusted only from Cloudflare`.

### Task 6: Limits by stack, CPU limits and the OOM rule

**Files:**
- Modify:
  - `internal/build/detect.go` (`Spec.Stack`)
  - `internal/server/compile/compile.go` (defaults by stack, `CPUs`, `MaxMemoryMB`)
  - `internal/server/db/migrations/0012_limits.sql` (`services.cpus`, `services.max_memory_mb`, `services.stack`)
  - `internal/runtime/docker.go` (`NanoCPUs`)
- Create:
  - `internal/agent/resources/oom.go`
  - `internal/server/api/resources.go` (`POST /v1/agent/resources {service, memory_mb}`, used by the agent to record a raise)
- Test:
  - `internal/agent/resources/oom_test.go`
  - `internal/server/compile/compile_test.go`
  - `internal/runtime/docker_integration_test.go` (`TestCPULimitApplied`, `TestOOMKillSeen`)

**Interfaces:**
- Produces:
  - `resources.OOMRule{Now func() time.Time, Window: 30m, Threshold: 3, Cooldown: 1h}.Observe(service string, at time.Time)`, then `Decide(service string, cur, max, headroomMB int) (Decision)` with `Decision{Raise int /* new MB, 0 = none */, Incident bool, Why string}`.
  - The agent watches Docker `oom` events. Each raise is a server call, so the server's model, admission and plan stay the source of truth. The server checks headroom again.
  - Events: `resource.raised` (emailed), `incident.oom` (emailed).

- [x] **Step 1:** Write the failing tests:
  - `TestThirdOOMInWindowRaisesOneStep`: 256 MB goes to 384.
  - `TestRaiseRoundsTo64`.
  - `TestNoHeadroomOpensIncident`.
  - `TestAtMaxOpensIncident`.
  - `TestOneRaisePerHour`.
  - `TestOldOOMsLeaveTheWindow`.
  - `TestDefaultLimitsByStack`: Node 512 MB/0.5, Go 256 MB/0.5, and a service setting its own is unchanged.
- [x] **Step 2:** Run `go test ./internal/agent/resources ./internal/server/compile`. Expected: FAIL.
- [x] **Step 3:** Implement.
- [x] **Step 4:** Run `go test -race ./...` and `go vet -tags integration ./...`. Expected: PASS.
- [x] **Step 5:** Commit `feat(resources): limits by stack, CPU limits and the OOM rule`.

### Task 7: Host pressure events and the optional ballast manager

**Files:**
- Create:
  - `internal/agent/resources/pressure.go`
  - `internal/agent/resources/ballast.go`
- Modify:
  - `internal/agent/agent.go` (tick every 30 s)
  - `internal/cli/agent.go` (`--ballast-floor-percent`, default 0 = off)
- Test:
  - `internal/agent/resources/pressure_test.go` (fixture `/proc/meminfo`, `/proc/pressure/cpu` text)
  - `internal/agent/resources/ballast_test.go`

**Interfaces:**
- Produces:
  - `resources.Host` interface `{ Memory() (total, available uint64, err error); DiskFree(path string) (free, total uint64, err error); CPUPressure() (avg60 float64, err error) }`, with `ProcHost{Root string}`.
  - `Pressure{Host, Paths []string, Hold: 15m}.Check(now) []release.Event` (`host.memory_low`, `host.disk_low`, `host.cpu_pressure`, and their `.resolved` events).
  - `Ballast{Runtime, FloorPercent int}.Size(total, used uint64) uint64` gives `max(0, floor − used)`, rounded down to 64 MB. Below 64 MB it is 0.
  - `Ballast.Apply`: one container, `zyphron-ballast`, holding `Size` bytes, recreated only when the size moves by ≥ 256 MB.

- [x] **Step 1:** Write the failing tests:
  - `TestMemoryLowAfterHold`: below 10 % for 14 minutes sends nothing; for 15 minutes, one event.
  - `TestResolvedOnce`.
  - `TestDiskLowNamesThePath`.
  - `TestBallastShrinksAsUsageGrows`.
  - `TestBallastReleasedUnderPressure`: available < 10 % gives size 0.
  - `TestBallastOffByDefault`.
- [x] **Step 2:** Run `go test ./internal/agent/resources`. Expected: FAIL.
- [x] **Step 3:** Implement. The ballast image is the agent's own binary in `scratch`, run as `zyphron ballast <bytes>`, which allocates the bytes and touches every page. It has `oom_score_adj` 1000 and a memory limit of `bytes + 16 MB`.
- [x] **Step 4:** Run `go test -race ./internal/agent/...`. Expected: PASS.
- [x] **Step 5:** Commit `feat(resources): host pressure events and an optional ballast`.

### Task 8: Certificate expiry and silent-component alerts

**Files:**
- Create:
  - `internal/agent/certs.go` (a daily TLS dial to Caddy's :443 with each routed TLS host as SNI; reads `NotAfter`)
  - `internal/server/watchdog.go` (agent last seen, watcher last heartbeat)
- Modify: `internal/server/db` (`agents.last_seen`), `internal/notify` (new kinds are emailed)
- Test: `internal/agent/certs_test.go` (an httptest TLS server with a short-lived certificate), `internal/server/watchdog_test.go`

**Interfaces:**
- Produces:
  - Events: `cert.expiring` (< 14 days), `cert.expired`, `incident.agent_silent` (no poll for 3 minutes) with its `.resolved`, and `incident.watch_silent` (no heartbeat for 5 minutes, only once a watcher has ever reported) with its `.resolved`.
  - `server.Watchdog{Store, Feed, Now, AgentAfter: 3m, WatchAfter: 5m}.Tick(ctx)`.

- [x] **Step 1:** Write the failing tests:
  - `TestCertExpiringOnce`: one event per host per day.
  - `TestAgentSilentOpensAndResolves`.
  - `TestWatchSilentOnlyAfterFirstHeartbeat`.
- [x] **Step 2:** Run the tests. Expected: FAIL.
- [x] **Step 3:** Implement.
- [x] **Step 4:** Run `go test -race ./...`. Expected: PASS.
- [x] **Step 5:** Commit `feat: certificate expiry and silent agent or watcher alerts`.

### Task 9: Self-deploy: the server as project `zyphron`, the agent as keeper

**Files:**
- Create:
  - `deploy/server/Dockerfile` (static `zyphron` in distroless, non-root, `ENTRYPOINT ["/zyphron","server"]`)
  - `internal/agent/keeper.go`
  - `internal/server/db/migrations_test.go` (expand/contract lint, unit, reads the embedded files)
- Modify:
  - `internal/server/compile/compile.go` (project `zyphron`, service `server`: strategy always blue-green; route `<base>` and `zyphron.<base>`; env from `/etc/zyphron/server.env`; no release command)
  - `internal/agent/agent.go` (the server URL follows `http://127.0.0.1:7800`, which is a host port Caddy maps to the current server version)
  - `internal/cli/server.go` (`/healthz` pings the DB; `--listen` and the internal `ask` listener are on the container network in container mode)
  - `docs/INSTALL.md`
- Test: `internal/agent/keeper_test.go` (a fake runtime and fake server URLs)

**Interfaces:**
- Produces:
  - `agent.Keeper{Check func(ctx, base string) error, Timeout: 60s, Switch func(to string) error, Notify func(subject, body string)}`.
  - The release machine calls `Keeper` after the blue-green switch for `zyphron/server`. On failure, it switches back to the previous version, marks the release `failed` with the check's error, keeps the failed containers stopped (not removed) for inspection, and the agent emails the owner directly through the server's notifier settings, copied into the agent's state at each plan.
  - `GET /healthz` returns `{"db":"ok"}` or 503.

- [x] **Step 1:** Write the failing tests:
  - `TestKeeperRevertsWhenNewServerCannotReachDB`: the health check gets 503, the switch goes back, the previous version serves, and the notification names the error.
  - `TestKeeperKeepsOldUntilChecksPass`.
  - `TestKeeperPromotesWhenAllChecksPass`.
  - `TestMigrationsAreExpandOnly`: it fails on a fixture with `drop column` and no contract comment, and passes with one.
  - `TestServerProjectAlwaysBlueGreen`: a canary strategy on `zyphron/server` is refused with a reason.
- [x] **Step 2:** Run `go test ./internal/agent ./internal/server/...`. Expected: FAIL.
- [x] **Step 3:** Implement. Ruling expected: during the switch, the agent's long-poll goes through the route that is being switched. The keeper performs its own checks against the new version's direct address, so a broken new server is never what tells the agent to proceed.
- [x] **Step 4:** Run `go test -race ./...` and `go vet -tags integration ./...`. Expected: PASS.
- [x] **Step 5:** Commit `feat: self-deploy with the agent as keeper`.

### Task 10: `zyphron agent upgrade`

**Files:**
- Create: `internal/upgrade/upgrade.go`, `internal/cli/upgrade.go`
- Test: `internal/upgrade/upgrade_test.go` (an httptest release server built from a real GoReleaser-shaped archive in testdata)

**Interfaces:**
- Produces:
  - `upgrade.Upgrader{BaseURL, Binary string /* /usr/local/bin/zyphron */, HTTP, Verify func(checksums, sig, cert []byte) error, Restart func(ctx) error}.Run(ctx, version string) error`.
  - The CLI is `zyphron agent upgrade [--version vX.Y.Z]`; the default is the server's version from `/v1/version`.

- [x] **Step 1:** Write the failing tests:
  - `TestUpgradeSwapsAndKeepsPrev`.
  - `TestTamperedArchiveLeavesBinary`.
  - `TestMissingChecksumRefused`.
  - `TestRequireSignatureWithoutCosignRefused`.
  - `TestInterruptedDownloadLeavesBinary`: the server closes mid-body, and the binary and its mtime are unchanged.
  - `TestRestartFailureKeepsNewBinaryAndSaysHowToRollBack`.
- [x] **Step 2:** Run `go test ./internal/upgrade`. Expected: FAIL.
- [x] **Step 3:** Implement. Download to `<dir>/.zyphron.new` with mode 0755, `fsync`, rename the old binary to `zyphron.prev`, rename the new one into place, then `systemctl restart zyphron-agent`.
- [x] **Step 4:** Run `go test -race ./internal/upgrade ./internal/cli`. Expected: PASS.
- [x] **Step 5:** Commit `feat: zyphron agent upgrade with checksum and signature checks`.

### Task 11: The outside-in watcher `zyphron watch`

**Files:**
- Create:
  - `internal/watch/watch.go`
  - `internal/cli/watch.go`
  - `deploy/systemd/zyphron-watch.service`
- Modify:
  - `internal/server/db` (token kind `watch`; `watch_heartbeats`)
  - `internal/server/api` (`POST /v1/watch/heartbeat {probes: [{url, ok, status, ms}]}`, kind `watch` only; `GET /v1/watch/targets`)
  - `internal/cli/server.go` (`server token create --kind watch`)
- Test: `internal/watch/watch_test.go`, `internal/server/api/watch_test.go`

**Interfaces:**
- Produces:
  - `watch.Watcher{Server, Token, Targets func(ctx) ([]string, error), Probe *http.Client, Every: 60s, Mailer notify.Mailer, To []string, Now}.Run(ctx)`.
  - Targets are fetched from the server (every routed public host's `https://<host>/`, with the health path when it is set) and cached on disk, so the watcher keeps probing while the server is down.
  - State changes:
    - `server unreachable` (two failed heartbeats) is emailed by the watcher;
    - a target's `down`/`up` is reported in the heartbeat and becomes the server's incident `incident.site_down`, emailed by the server; when the server is down too, the watcher emails it directly.

- [ ] **Step 1:** Write the failing tests:
  - `TestWatcherEmailsWhenServerUnreachable`: once, after two failures, and once again on recovery.
  - `TestWatcherUsesCachedTargets`.
  - `TestHeartbeatNeedsWatchToken`: owner and agent tokens get 403.
  - `TestSiteDownIncidentFromHeartbeats`.
- [ ] **Step 2:** Run `go test ./internal/watch ./internal/server/api`. Expected: FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Run `go test -race ./...`. Expected: PASS.
- [ ] **Step 5:** Commit `feat: outside-in watcher`.

### Task 12: Install profiles, quick start, staging recipe, and end to end

**Files:**
- Modify:
  - `install.sh` and `internal/cli/server.go` (`server init --profile lite|full --base-domain <d> | --quick-start`):
    - `lite` has no BuildKit and no registry: it deploys images only;
    - `full` has everything.
  - `deploy/system.yaml` (profile tags on components)
  - `docs/INSTALL.md`, `docs/DEVELOPMENT.md`, `docs/ROADMAP.md`, `docs/PROGRESS.md`
- Create:
  - `deploy/staging/README.md` and `deploy/staging/zyphron-staging.caddy` (the one site file for the production server's existing edge; applying it is an owner gate)
  - `test/e2e/selfdeploy_integration_test.go`
  - `test/e2e/tls_integration_test.go`
- Test: the two end-to-end tests.

**Interfaces:**
- Consumes everything above.

- [ ] **Step 1:** Write `TestE2EHTTPSCustomDomain`:
  - Pebble, Caddy, the server, the agent and a fake resolver;
  - add `shop.example.test`; the domain stays pending while the resolver points elsewhere;
  - point it at the server; it becomes verified, an HTTPS GET returns 200 with a Pebble certificate, and a stranger SNI gets no certificate.
- [ ] **Step 2:** Write `TestE2ESelfDeploy`:
  - Postgres and the server image built from `deploy/server/Dockerfile` at HEAD, run as `zyphron/server` v1;
  - release v2 (same binary, new tag): promoted, and the agent follows;
  - release v3 with `ZYPHRON_DATABASE_URL` pointing nowhere: the keeper reverts within 60 s, v2 serves `/healthz` 200 throughout (under load, zero failed requests), and the email names the database error.
- [ ] **Step 3:** Write `TestSystemComponentsByProfile` (unit): `lite` gives Postgres, Caddy and nothing else.
- [ ] **Step 4:** Run `go vet -tags integration ./...` locally and push. CI runs them. Expected: PASS on both architectures.
- [ ] **Step 5:** Update the docs, commit `test: phase 1c end to end (HTTPS custom domain, self-deploy)`, and push.
