# Moving existing apps into Zyphron

The runbook for design §8: an existing server running apps with Docker
Compose behind its own Caddy moves into Zyphron, one step at a time, with no
failed request. Every step is rehearsed on a replica of the server first, has
a check that must pass, and has an undo.

## The check for every cutover

From a machine outside the server, before the switch and until the watch
period after it has ended:

```sh
k6 run -e URL=https://<hostname>/ -e DURATION=15m test/k6/cutover.js
```

Use a URL that answers 2xx or 3xx (a health page): the step passes only when
every request did (k6 exits 0; `http_req_failed` 0, `checks` 100%).
Anything else: undo the step, find out why, rehearse again.

## Order

Edge, then monitoring, then the object store, then the smaller services, and
the app that pays last. Each step below says what it does, how to check it
and how to undo it.

### 0. Before anything

- Zyphron runs on the server (install profile for an existing host; strict
  CPU and memory caps) and its own backups pass `zyphron backup test`.
- Take a fresh backup of every database on the server, the old way.
- `docker ps` and the Compose directories are written down: the import reads
  the running containers, so what is not running is not moved.
- **No job deletes unused images or containers.** A `docker system prune` left in
  a crontab removes the stopped old containers, which are your undo, and
  images only they or a cron job use. Take that line out first; Zyphron cleans old
  images itself.
- Every image can be fetched again. One that was withdrawn from its registry
  exists only on this server: `docker save <image> | gzip > image.tar.gz`, and keep it
  elsewhere.
- Everything that starts containers from outside is listed: deploy scripts, CI
  jobs over SSH, `docker compose up` habits. Once a service has moved, each of
  these would start the old container again: change it to `zyphron deploy` in the
  same step.
- Everything that names a container is listed: `docker exec` in crontabs,
  Prometheus targets, other apps' settings. Names stop working when the old
  container stops; the import's dry run prints the ones it can see.
- Do not restart Docker between here and the end, unless `live-restore` is
  on: it restarts every container. That includes automatic upgrades of Docker's
  packages.
- The databases' backups name a superuser (see [INSTALL.md](INSTALL.md#backups)),
  and `zyphron backup test` passes for each.

### 1. Edge handover

Zyphron's Caddy first runs beside the old edge with every site it has, still
going to the **old containers**; then the ports change hands. No app moves yet.

1. In `/etc/zyphron/system.yaml` give `zyphron-caddy` the ports
   127.0.0.1:8081 and 127.0.0.1:8444 before the agent's first start.
2. A domain behind Cloudflare's proxy needs Cloudflare connected
   (see [INSTALL.md](INSTALL.md#behind-cloudflares-proxy)), and later
   `zyphron projects cloudflare <project> on`.
3. Adopt every container that serves a site, also those that become services
   later. Zyphron only connects it to its network:

   ```sh
   zyphron projects create shop
   zyphron adopt shop shop-app-1
   ```

4. Write one route per site into `plan.json`, with the headers and redirects of
   the old configuration, and apply it. Keep the file: steps 2 and 4 edit it.

   ```json
   {"containers": [], "routes": [{
     "hosts": ["shop.example.com"],
     "http": {
       "request_headers": {"Cf-Connecting-Ip": "", "X-Real-IP": "{client_ip}"},
       "redirects": [{"from": "/old", "to": "/new", "status": 301}]
     },
     "upstreams": [{"service": "shop-app-1", "port": 8080, "weight": 1}]
   }]}
   ```

   ```sh
   zyphron plan apply -f plan.json
   ```

   `"cloudflare": true` on a route believes the visitor's address Cloudflare
   sends. Plain `http://` is redirected to HTTPS, and a hostname without a route
   gets 404: a catch-all site of the old edge does not come along. Files the
   old edge served itself (a holding page) need a small container of their own.

   Paths that go elsewhere, get a fixed answer or a header, and compression, are
   part of `http`; the first path that matches wins:

   ```json
   "compress": true,
   "paths": [
     {"path": "/auth/v1/admin*", "status": 404},
     {"path": "/auth/v1/*", "service": "shop-auth-1", "port": 9999, "strip_prefix": true}
   ]
   ```
5. Copy the old edge's certificates (it still owns port 80, so Zyphron's Caddy
   cannot get its own):

   ```sh
   docker run --rm -v <old caddy data volume>:/old:ro -v zyphron-caddy-data:/new alpine:3.22 \
     sh -c 'mkdir -p /new/caddy && cp -a /old/caddy/certificates /new/caddy/'
   ```

6. Compare each site on both edges: status, headers, redirects, and one path
   under each path rule.

   ```sh
   curl -sI --resolve <hostname>:8444:127.0.0.1 https://<hostname>:8444/
   ```

7. Hand the ports over with
   [deploy/edge-handover](../deploy/edge-handover/README.md): `switch`, `drain`,
   stop the old edge, real ports for Zyphron's Caddy, `finish`.

- **Check:** k6 on each hostname through the switch; `handover.sh` itself
  checks every site before it moves traffic and after.
- **Undo:** the same commands with the edges swapped (see its README).

### 2. Stateless apps (monitoring and the smaller services)

For each Compose project:

```sh
zyphron import compose <compose-project> --into <project>          # dry run: read it
zyphron import compose <compose-project> --into <project> --apply  # services deployed next to the old containers
```

The same on the dashboard: *Server*, *Bring an app that runs here into Zyphron*.
A container that Compose did not start is `container:<name>`.

The dry run lists each container, what it becomes and what to check first
(published host ports, volumes shared during the switch, several exposed
ports). `--adopt <name>` keeps a container as it is instead of moving it.
Containers with settings a service has no equivalent for (another user or working
directory, host networking, devices, extra hosts, privileges) are adopted by
themselves, with the reason; `--service <name>` moves one anyway, without them.

Each new service runs the exact image of the container it replaces, with the
same env, command, volumes and networks; it joins the old project's network,
so the names it used still resolve. Then, per hostname:

```sh
zyphron domains add <project>/<service> <hostname>   # verified at once: DNS already points here
```

The hostname moves to the new service when the domain is verified: a project's
domain goes before the route in `plan.json`, which stays as the way back. A name
under Zyphron's own base domain is not a custom domain but a project's address, and
moves the same way: `zyphron projects address <project> <label> --take`, and back with
the project's name as the label. A `nip.io` or `sslip.io` name moves when it spells
this server's IP. Header
rules, path rules and redirects in `plan.json` do not follow: the service answers the
whole hostname from then on. Give them to the service **before** adding the domain
(paths to an adopted container with `--path '/auth/v1/* shop-auth-1:9999'`):

```sh
zyphron services set <project>/<service> --request-header '-Cf-Connecting-Ip' --request-header 'X-Real-IP: {client_ip}'
```

- **Check:** k6 on the hostname through the move and the watch period.
- **Then:** take its route out of `plan.json`, `zyphron plan apply -f plan.json`,
  `zyphron adopted forget <project> <container>` (refused while it is still
  routed), and stop the old container (*Stop* on its page, where *Start* brings it
  back, or `docker stop <container>`; not `docker
  compose down`, which would also remove adopted containers). Once the whole
  project runs on Zyphron:

  ```sh
  zyphron import archive <compose-project> --into <project>
  ```

  The Compose directory becomes `<dir>.migrated-<date>` with its compose files
  renamed `*.migrated`, so `docker compose` cannot run in either place. It is
  refused while a container still mounts files from the directory.
- **Undo:** `zyphron domains remove <project> <hostname>` (the old container
  is still there until you stop it: start it again with `docker start`).

### 3. Stateful services (databases, the object store)

Adopted, never restarted (design §7.17). The import adopts known databases
and stores on its own; anything else:

```sh
zyphron adopt <project> <container> [--memory MB] [--cpus N] [--restart unless-stopped]
zyphron adopted list <project>   # its id, Compose labels and spec, recorded at the agent's next pass
```

Zyphron connects it to the project's network and sets limits live. It reports when
the container stops, turns unhealthy, disappears or differs from what was
recorded (recreated, another image, env, mounts or ports), or when a network
or limit cannot be applied. A container that `docker compose up` replaces is back on
the network at once, so an app that is only adopted can still be deployed the old
way. Zyphron never starts,
restarts or recreates it. Its backups join Zyphron's (`databases:` in
`backup.yaml`, see [INSTALL.md](INSTALL.md)); run `zyphron backup run` and
`zyphron backup test` and check both pass before going on.

- **Check:** `zyphron adopted list` shows the spec; the database's uptime in
  `docker ps` is unchanged.
- **Undo:** `zyphron adopted forget <project> <container>` (the container is
  left exactly as it is).

A hostname served by an adopted container (an object store's API) is routed
by the owner's plan: a route whose upstream names the container and its port.

### 4. The app that pays

Its web and worker containers through step 2, its database through step 3.
Its cron jobs move from the host crontab into the service:

```sh
zyphron services set <project>/<service> --cron "nightly|0 2 * * *|app nightly-report|Asia/Kolkata"
```

A cron job runs in the stable version's image, env, networks and volumes, on
the agent (so it runs while Zyphron's server is down, as host cron does). A
job that starts failing is emailed once with its last output, and again when
it passes. One that was due while the agent restarted runs when it is back, and no
update of Zyphron cuts one off. Remove the host crontab line only after the job has run once under
Zyphron (`zyphron events` shows a failure; a pass is silent).

- **Check:** k6 through the cutover of each hostname; the first run of each
  cron job.
- **Undo:** as in steps 2 and 3; put the crontab line back.

### 5. Host cleanup

- The host crontab holds nothing that names an old container or pulls images.
- The old ballast container is replaced by the agent's ballast
  (`ZYPHRON_BALLAST_FLOOR_PERCENT`, see [INSTALL.md](INSTALL.md#ballast-hosts-that-reclaim-idle-machines)).
- No Compose project is left that is not archived.

## Rehearsal on the replica

`test/rehearsal/migration.sh` does all of the above on a throwaway Ubuntu VM
with three generic Compose projects, each step undone and done again, under
constant load with an 80 ms round trip (see
[DEVELOPMENT.md](DEVELOPMENT.md#tests)). It passes only with no failed request,
every visitor's own address, every confirmed write in the database and a
database that never restarted. Then rehearse your own projects:

The replica is a VM with the server's OS and architecture, the same Compose
projects and dummy data. For each step, on the replica:

1. Run the step exactly as written above, with k6 against the replica.
2. Run its undo, check the old setup serves again, run the step again.
3. Write down anything the runbook did not say. Fix the runbook first.

Only a step that passed its check twice on the replica, with its undo in
between, runs on the server, in a session the owner leads.
