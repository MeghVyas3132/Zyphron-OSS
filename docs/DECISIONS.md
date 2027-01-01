# Zyphron — Decisions

Short records of the decisions behind the Go rewrite: what was decided, what else
was considered and why. Newest last. Each one can be revisited with a new entry.

## D1. Rewrite everything in Go (2026-12-04)
- **Decided:** one Go binary with three roles: `server`, `agent` and the CLI.
- **Considered:** (A) keep the TypeScript stack and let the API drive Docker;
  (B) TypeScript control plane plus a Go node agent.
- **Why:** one language and one artifact; low memory on a small ARM
  server; the same language as Docker, Caddy, Prometheus and OpenTelemetry. Most of
  the TypeScript services described features without executing them (only the
  builder, deployer and stress-test services touched Docker), so less is lost
  than the line count suggests.
- **Cost:** a longer road to the first deploy. The TypeScript code stays as a
  reference until replaced, and the framework detector's rules are ported.

## D2. Control plane / node agent split (2026-12-04)
- **Decided:** the server stores desired state; a host agent is the only process
  touching Docker and Caddy, reconciles to the plan and keeps the last plan if the
  server is down.
- **Why:** root-equivalent access lives in one small program instead of the web
  API; apps keep serving and rollbacks finish during server outages; a second node
  only needs another agent.

## D3. Caddy as the edge, not Traefik (2026-12-04)
- **Decided:** a custom Caddy build, configured by the agent through the admin API.
- **Why:** the target server already runs Caddy, so live sites never change
  proxy. Caddy offers weighted upstreams, active and passive health checks,
  on-demand TLS for custom domains, DNS-01 wildcard certificates and per-upstream
  access-log fields for canary analysis.

## D4. No Kubernetes, Swarm or Nomad (2026-12-04)
- **Why:** k3s plus Argo Rollouts costs about 1 GB of RAM and turns Zyphron into
  glue around other tools; Swarm cannot split traffic by weight, so no real
  canary; Nomad is no longer open source (BSL since 2023).

## D5. Rules, not AI (2026-12-04)
- **Decided:** every automatic decision (promote, roll back, raise a limit,
  open an incident) follows explicit, documented rules with thresholds, and is
  reported with the numbers that triggered it.
- **Why:** predictable, explainable, testable.

## D6. One base domain per install (2026-12-04)
- **Decided:** projects default to `<project>.<base domain>`; the dashboard is at
  the base domain itself.
- **Why:** one wildcard DNS record and one wildcard certificate cover every
  project and preview; the owner's other domains are untouched and mapped per project.
- **Consequence:** project and preview names stay one label deep
  (`pr-42-app.<base domain>`) so that Cloudflare's free certificate still covers
  them when the proxy is on.

## D7. DNS providers for DNS only; Cloudflare proxy off by default (2026-12-04)
- **Why:** with the proxy off, Zyphron sees real client IPs and true latency
  (which the canary analysis needs), and there are no proxy limits on request
  time or upload size. A per-project switch turns the proxy on where DDoS
  protection matters.

## D8. Zyphron runs CI/CD itself (2026-12-04)
- **Decided:** a GitHub App and webhooks; Zyphron runs tests, builds and releases
  and reports back to GitHub. Users write no workflow files.
- **Why:** one place for the whole path from commit to production, which is
  also what lets the release analysis connect a bad version to its commit.

## D9. Garage instead of MinIO for buckets (2026-12-04; superseded by D19)
- **Why:** MinIO stopped publishing free binaries and container images in
  October 2025 and moved community features to its enterprise product. Garage is
  actively released, small, S3-compatible and ships arm64 images.

## D10. VictoriaLogs instead of Elasticsearch/ELK (2026-12-04)
- **Why:** Elasticsearch alone wants 1–2 GB of RAM. VictoriaLogs runs in a
  fraction of that and accepts OpenTelemetry logs directly.

## D11. Honest uptime (2026-12-04)
- **Decided:** "zero downtime" covers every change Zyphron makes. Host reboots and
  restarts of single-instance stateful services are scheduled and announced, not
  hidden. Uptime is measured and published per service.
- **Why:** one server cannot promise 100%; the second node is the path beyond this.

## D12. Open source, installable by anyone (2026-12-04)
- **Decided:** Zyphron supports Linux amd64 and arm64, any base domain, the common
  DNS providers (wildcard certificates via their APIs, per-host certificates
  without one), any S3-compatible, SFTP or local backup target, a `lite` profile
  for 2 GB servers, a one-command installer, signed releases and a licence. Each
  install has one owner.
- **Why:** it is an open-source project, not only the maintainer's platform.
- **Cost:** every component and test runs on both architectures; the installer
  and first-run wizard become v1 work.

## D13. Existing stateful containers are adopted, never restarted (2026-12-04)
- **Decided:** containers Zyphron did not create and must not interrupt (for
  example a production Postgres) become an "adopted" resource. Zyphron monitors,
  backs up, routes to them and changes networks and limits live, but never
  stops, restarts or recreates them on its own.
- **Considered:** one announced restart of a few seconds to bring them fully under
  Zyphron. Rejected by the maintainer: no downtime for the paying app.
- **Why it's a feature:** "import a running server without restarting anything"
  is something Coolify and Dokploy don't offer.
- **A crash of Docker (2027-01-02):** Docker ends the containers that outlived it and leaves those
  with the policy `unless-stopped` down. Zyphron starts those again, adopted ones too. What somebody
  stopped before the crash stays stopped. A container that runs is still never restarted.

## D14. Phase 1 staging behind the existing edge (2026-12-04)
- **Decided:** with no second server available, Zyphron's own hostnames are
  served on the same server through one added site file in the existing
  Caddy (graceful reload, other sites untouched, removable), until the edge
  handover in Phase 2. Zyphron runs under strict CPU and memory caps.
- **Considered:** handing over the edge at the end of Phase 0 (riskier, earlier);
  a separate staging server (not available).

## D15. Zyphron's own Caddy build by default (2026-12-26)
- **Decided:** `install.sh` installs the Caddy of `deploy/caddy` (Caddy with one
  patch and the DNS modules) instead of the stock image.
- **Why:** each deploy reloads Caddy, and stock Caddy then closes connections that
  have not sent their first request: 20 of 20 in `TestCaddyReloadKeepsNewConnections`,
  0 of 20 with the patch.
- **Cost:** a release must publish the image where servers can pull it without
  logging in, and the patch must be carried until Caddy does this itself.
- **Name (2026-12-28):** the image's tag is a checksum of `deploy/caddy`, so an
  update of Zyphron replaces Caddy only when Caddy changed. The price: Alpine's fixes
  alone need the date in the Dockerfile changed.

## D16. One owner, passkeys only, no sign-up (2026-12-27)
- **Decided:** strangers see the landing page and a login page, nothing else. The
  first passkey is added through a one-time link printed on the server. Every
  dashboard address answers a stranger with the same redirect, whether or not it exists.
- **Considered:** passwords (phishable, need rate limits and resets); recovery
  codes (whoever can reach the server can print a new link, so codes add only
  something to lose).
- **Cost:** a passkey belongs to one address; moving the dashboard means adding
  passkeys again.

## D17. Server-rendered pages, assets committed (2026-12-27)
- **Decided:** Go templates with htmx and Server-Sent Events. Tailwind CSS and
  Basecoat are compiled in `web/` and the result is committed and embedded.
- **Why:** one binary, and `go build` needs no Node. CI checks that the committed
  files match their sources.
- **The look:** a railway signalling panel, because a canary is a set of points:
  traffic enters on the left and a share of it is sent down the branch to the new
  version. Colour only ever means a state.

## D18. The agent heals by a few bounded rules (2026-12-27)
- **Decided:** the agent restarts a live copy that stops answering, three times at
  most, then asks for the owner. It deletes only images it pulled itself. On the
  host it only reports: no package upgrades, no reboots, no volume deletion.
- **Considered:** a language model choosing actions (cannot be tested or bounded,
  and would send logs elsewhere); rolling back on its own outside a release (the
  cause is then usually not the release); unattended reboots (they are downtime
  on one server, so the owner picks the moment).
- **Limits:** it runs on the server it looks after. When that server is gone,
  only `zyphron watch` on another machine can say so.

## D19. A smart SRE, not a small AWS (2026-12-28)
- **Decided:** Zyphron is for owners of one to five servers who have no SRE. It
  does what an SRE would do for their apps, from HTTPS and releases to scaling and
  repair. "Own AWS" (managed databases, buckets, functions, queues) is dropped.
- **Why:** each of those is a product of its own, others do them well, and none
  makes an app that already runs more reliable. The databases an owner already has
  are still adopted, backed up and watched.
- **Considered:** keeping it as a late phase (it still blurs what Zyphron is).

## D20. AI explains, it never acts (2026-12-28)
- **Decided:** an optional language model (Groq first, any OpenAI-compatible API)
  may summarise incidents, logs and reports and answer questions about them. It is
  off until the owner adds a key, gets read-only data with secrets removed, and has
  no way to call an action. Nothing Zyphron does waits for it or depends on it.
- **Why:** reading a timeline is work a model does well; deciding on a production
  server must be testable, bounded and the same every time (D18).
- **Limits:** what it explains is sent to the provider the owner chose. The page
  says so, and marks its text as written by a model.

## D21. The dashboard lives on the base domain (2026-12-28)
- **Decided:** the base domain shows the public page and the login. Apps get one
  label under it, asked for when they are created, with the repository's name
  suggested. Zyphron's own project is an ordinary app and is not needed for the
  dashboard to work.
- **Why:** the owner's passkeys belong to one address, which must not change when
  Zyphron starts to deploy itself.

## D22. How Zyphron itself is updated (2026-12-28)
- **Decided:** a server whose owner controls the repository it follows can follow
  `main`: a push that passes every check is deployed there. Every other server follows signed releases on the channel its owner
  chose, and installs them by itself only if the owner turned that on.
- **Why:** a push to a public repository must not become code running as root on other
  people's servers within minutes. A release is a decision, is signed, and has run in
  production first.
- **How:** a process of its own carries the update through, started from a copy of the
  version that works and written down before each step, so neither a broken agent nor a
  power cut can leave the server without a way back. Signatures are checked with
  cosign, pinned by checksum in the running version, instead of a library with
  a long list of dependencies.
- **Always:** the running version stays until the new one has proved itself, and comes
  back by itself if it does not. Apps keep serving either way: traffic never depends
  on the Zyphron server.

## D23. Full monitoring is an extra that gives way (2026-12-28)
- **Decided:** one switch runs VictoriaMetrics, VictoriaLogs, Jaeger, OpenTelemetry's
  collector and Grafana. The agent sends its own metrics and the containers' logs, so
  no exporter runs beside it. The switch is refused without room, and the agent pauses
  the programs when apps need the memory or the disk.
- **Why:** Grafana alone uses more memory than Zyphron. On a small server it is worth
  having only when nothing else suffers.
- **Limits:** no decision of Zyphron uses these programs. Apps reach only the
  collector; the stores listen on the loopback, and only Grafana has a public address.
