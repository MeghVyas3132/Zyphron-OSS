# Installing Zyphron

> Status: pre-release. Phase 0 ships the agent, the server API, backups and the
> installer skeleton; the dashboard, deploys from GitHub and domains come in Phase 1.

Servers: Linux amd64 or arm64 with Docker Engine and systemd; 2 GB RAM minimum
(`lite`), 4 GB recommended. The CLI also runs on macOS and Windows.

## One command

```sh
curl -fsSL https://zyphron.art/install.sh | sh
sh install.sh --dry-run     # see every step first
sh install.sh --profile lite   # deploys images only (no BuildKit, no registry)
```

Two profiles: **full** (default) builds from your repositories (rootless
BuildKit, a registry, pipelines, GitHub); **lite** runs only Postgres and Caddy
and deploys images built elsewhere, for small hosts. The profile is
`ZYPHRON_PROFILE` in `/etc/zyphron/zyphron.env`, which the agent and server
units both read; `zyphron server init --profile` sets it too (restart both).

## The same steps by hand

1. Download `zyphron_<version>_linux_<amd64|arm64>.tar.gz` and `checksums.txt`
   from the [releases](https://github.com/MeghVyas3132/Zyphron-OSS/releases).
2. Verify: `sha256sum --ignore-missing -c checksums.txt`. With cosign installed,
   also verify the signature:
   ```sh
   cosign verify-blob --bundle checksums.txt.sigstore.json checksums.txt \
     --certificate-identity-regexp '^https://github.com/MeghVyas3132/Zyphron-OSS/' \
     --certificate-oidc-issuer https://token.actions.githubusercontent.com
   ```
3. Install the binary: `sudo install -m 0755 zyphron /usr/local/bin/zyphron`.
4. Configuration:
   ```sh
   sudo install -d -m 0700 /etc/zyphron /etc/zyphron/secrets /var/lib/zyphron /var/log/zyphron
   sudo install -m 0600 deploy/system.yaml /etc/zyphron/system.yaml
   head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' | sudo tee /etc/zyphron/secrets/postgres-password >/dev/null
   sudo chmod 0600 /etc/zyphron/secrets/postgres-password
   ```
   `system.yaml` lists the bootstrap components the agent runs (Postgres and
   Caddy). If something else already serves ports 80/443, change Caddy's host ports
   there and follow [the edge handover](../deploy/edge-handover/README.md).
5. Services:
   ```sh
   sudo install -m 0644 deploy/systemd/zyphron-agent.service deploy/systemd/zyphron-server.service /etc/systemd/system/
   sudo systemctl daemon-reload
   ```
6. Start the agent. It runs the system components (Postgres on `127.0.0.1:5433`,
   Caddy) before any token exists:
   ```sh
   sudo systemctl enable --now zyphron-agent
   ```
7. Create the tokens, then start the server. The agent notices its token file and
   starts fetching plans:
   ```sh
   # also writes the master key /etc/zyphron/secrets/master.key: back it up with the database
   sudo zyphron server init --db-password-file /etc/zyphron/secrets/postgres-password \
     --agent-token-file /etc/zyphron/agent.token \
     --base-domain zyphron.example                    # prints the owner token once
   # keep it in a file only you can read; the CLI reads ZYPHRON_TOKEN_FILE (or --token-file)
   sudo systemctl enable --now zyphron-server
   ```
   Dual stack? `--public-ip <v4>,<v6>`: custom domains may point at either.
   No DNS yet? `--quick-start --public-ip <this server's IP>` instead of
   `--base-domain`: projects answer at `<project>.<ip-with-dashes>.sslip.io`,
   which resolves without any setup, with certificates per name.

   If 80/443 already belong to another Caddy on the host, run Zyphron behind it:
   [deploy/staging/README.md](../deploy/staging/README.md).

## Names and custom domains

Projects answer at `<project>.<domain>`. Set the base domain and the server's
public IP in `/etc/zyphron/server.env` (read by the server's unit), with a
wildcard DNS record `*.<domain>` pointing at that IP:

```sh
ZYPHRON_DOMAIN=zyphron.example
ZYPHRON_PUBLIC_IP=203.0.113.7
```

Without a domain of your own, set only the IP: projects then answer at
`<project>.<ip-with-dashes>.sslip.io`, which resolves with no DNS set up.

A custom domain is routed only once its DNS points at this server:

```sh
zyphron domains add shop www.shop.example   # prints the record to create
zyphron domains list shop                   # pending, verified or failing, and why
zyphron domains remove shop www.shop.example
```

A subdomain gets a CNAME to `<project>.<domain>`; an apex domain gets an A
record to the server's IP. Zyphron checks pending domains every minute and
verified ones every six hours. A domain that stops pointing here keeps being
served for three days, then is unrouted and the owner is emailed.

## HTTPS

Caddy serves every site over HTTPS and redirects plain HTTP. A certificate is
obtained at a host's first visit, from Let's Encrypt (ZeroSSL if that fails),
and only for hosts Zyphron serves: a project's names and custom domains once
verified. Any other name gets no certificate, so nobody can make the server
request certificates for names of their choosing. Ports 80 and 443 must reach
Caddy. To get expiry notices, or to use another ACME CA, set in
`/etc/zyphron/agent.env`:

```sh
ZYPHRON_ACME_EMAIL=ops@example.com
# ZYPHRON_ACME_CA=https://acme-staging-v02.api.letsencrypt.org/directory
```

### One wildcard certificate (DNS-01)

By default each name gets its own certificate. With an API token from your DNS
provider, Caddy instead gets one certificate for `<domain>` and `*.<domain>`
by the DNS-01 challenge: new projects and previews are served over HTTPS at
once, and their names never appear in certificate transparency logs.
Providers: cloudflare, route53, hetzner, desec, gandi, namecheap.

```sh
# a Cloudflare token with Zone.DNS edit on that zone only
sudo zyphron dns set cloudflare --domain zyphron.example --token-file ./cf-token
# route53 also needs: --setting access_key_id=AKIA... --setting region=eu-west-1
sudo systemctl restart zyphron-agent
```

The token is sealed with the master key, like every stored credential (run
`server init` first). The agent then runs Zyphron's Caddy build
(`ghcr.io/meghvyas3132/zyphron-caddy`, published with each release), with the
token in its environment through a file on tmpfs (`/run/zyphron`), never in
Caddy's config or the plan. `sudo zyphron dns unset` goes back to one
certificate per name.

### Behind Cloudflare's proxy

With `zyphron dns set cloudflare`, a project can sit behind Cloudflare's proxy:

```sh
zyphron projects cloudflare shop on    # or off
```

This turns the proxy on for the project's records held in Cloudflare (it lists
any it cannot change, such as names under a wildcard record). While it is on,
the domain checks accept Cloudflare's addresses, and Caddy takes the visitor's
address from `CF-Connecting-IP`, only on requests coming from Cloudflare.

## Memory and CPU

Every app container has a memory and a CPU limit. A service that sets none gets
its stack's, from what its build detected: Node and Python apps 512 MB and half
a CPU, Go and static sites 256 MB and half a CPU; anything
else the server's default memory and one CPU. `zyphron services set` overrides
them (`--memory`, `--cpus`).

A service OOM-killed three times within 30 minutes gets half again as much
memory (once an hour at most, up to `--max-memory`, by default four times its limit
and never past the server's memory budget), if the host and the server's memory budget have room;
otherwise an incident is opened. Both are emailed.

The agent also watches the host every 30 seconds. Under 10 % of memory
available, under 10 % free on `/var/lib/docker` or `/var/lib/zyphron` (`--watch-disk`), or
tasks waiting for a CPU more than half the time, for 15 minutes, is emailed,
and so is its end.

Once a day the agent reads the certificate Caddy serves for each site and
emails when one expires within 14 days (Caddy renews 30 days ahead, so its
renewal is failing) or has expired. The server opens an incident, emailed,
when the agent has not reported for 3 minutes, and when the outside-in watcher
(`zyphron watch`, once it has reported) has been quiet for 5; both say when
they are back.

### Ballast (hosts that reclaim idle machines)

Some free tiers reclaim a machine that looks idle (Oracle's Always Free: CPU,
network and memory use all under 20 % over a week). With
`ZYPHRON_BALLAST_FLOOR_PERCENT=25` in `/etc/zyphron/agent.env`, the agent holds memory up to
25 % of the total in one container, `zyphron-ballast`, which shrinks as your
apps use more, goes away below 10 % available, and is the first thing the
kernel kills. Off by default.

## Email about releases

Every release decision is in the activity feed (`zyphron events --follow`).
To also get an email when a release is promoted, rolled back or fails, or an
incident opens, give Zyphron a mailer and addresses in
`/etc/zyphron/zyphron.env`, which the server and the agent both read (the
agent emails a failed release of Zyphron's own server itself, since the
server it would ask may be the broken one). The SMTP URL can hold a password,
so it is read from the environment only, never from a flag:

```sh
# either a mail server
ZYPHRON_SMTP_URL=smtps://user:password@smtp.example.com:465
# or Resend, with the API key in a file only the server can read
ZYPHRON_RESEND_KEY_FILE=/etc/zyphron/secrets/resend.key

ZYPHRON_MAIL_FROM="Zyphron <ops@example.com>"
ZYPHRON_MAIL_TO=you@example.com
# optional: which events email (default: promoted, rolled back, failed, incidents, domain.unrouted, resource.raised, host pressure, certificates)
ZYPHRON_MAIL_EVENTS=release.rolled_back,release.failed,incident.*
```

Resend only sends from a domain you have verified with them (DNS records).
An email that cannot be sent after several tries is recorded in the feed.

## Deploying on every push (GitHub)

Zyphron builds from GitHub through its own GitHub App (no personal tokens).
GitHub must reach the server over https, so give it a public URL and route
that host to the server's listen address (`127.0.0.1:7800`) in your proxy:

```sh
zyphron server --public-url https://zyphron.example.com
```

Then create the app and connect a service:

```sh
zyphron github setup            # prints a link; open it signed in to GitHub
                                # (--org acme to create it in an organization)
# install the app on your repositories (the page after creation links there)
zyphron services link shop/web --repo acme/shop --branch main
```

A push to `main` now runs the pipeline (checkout, tests, build, release). A
pull request from the same repository is built, tested and deployed as a
preview at `pr-<n>-<project>.<domain>` (256 MB, linked from a comment on the
pull request), never to production; closing it removes the preview and its
images. A project keeps three previews: a fourth removes the oldest.
Previews do not get the service's environment: anyone who can open a pull
request runs code in them, so production's secrets stay out. They get only
the literal values under `preview: env:` in `zyphron.yaml` (point them at a
test database, never production); `preview: enabled: false` turns previews off. Pull requests from forks are ignored. `zyphron run shop/web`
runs the deploy branch by hand. The app's private key and webhook secret are
stored encrypted with the master key (`/etc/zyphron/secrets/master.key`).

## Upgrading the agent

```sh
sudo zyphron agent upgrade                    # to the version the server runs
sudo zyphron agent upgrade --version v0.2.0
```

It downloads the release from where the install did (GitHub, or the mirror
given to `install.sh --release-url`, kept in `/etc/zyphron/zyphron.env`),
checks the archive against `checksums.txt` and, when `cosign` is installed,
that file's signature, made by the release workflow for a `v*` tag; nothing on
disk changes unless every check passes. The running binary is kept as
`/usr/local/bin/zyphron.prev`, then the agent restarts; containers and Caddy
keep running. An install made with `install.sh --require-signature` refuses an
unsigned or unverifiable release on every upgrade, and no flag waives it. An
older release is refused unless you pass `--allow-downgrade`.

## Zyphron deploying itself

Zyphron's server can run as project `zyphron`, service `server`: every push to
its repository is tested, built (`deploy/server/Dockerfile`) and released
blue-green by Zyphron itself, with the agent as keeper. Before the switch the
new server's `/healthz` (which pings Postgres) must answer 200 on its own
address; after it, the agent's next long-poll, now through the new server,
must succeed. If either fails within a minute the previous server keeps or
takes back the traffic, the failed one is stopped and kept for inspection, and
the owner is emailed. Migrations only add (a test refuses `drop`, `rename` or
a type change without a `-- contract: <release>` comment), so the previous
server always works against the newer schema. The server answers at the base
domain and `zyphron.<domain>`.

Switching an install from the host server to the container (once):

```sh
zyphron projects create zyphron
zyphron services set zyphron/server --port 7800 --health-path /healthz \
  --env ZYPHRON_DOMAIN=zyphron.example --env ZYPHRON_PUBLIC_IP=203.0.113.7   # and the mail settings
zyphron services link zyphron/server --repo <owner>/Zyphron-OSS
zyphron run zyphron/server            # the host server builds and releases the container
# then: stop the host server, let Caddy serve the agent's door on 127.0.0.1:7800
sudo systemctl disable --now zyphron-server
# in /etc/zyphron/system.yaml, zyphron-caddy ports: add {host_ip: 127.0.0.1, host: 7800, container: 7800}
echo ZYPHRON_CADDY_INTERNAL_LISTEN=:7800 | sudo tee -a /etc/zyphron/agent.env
sudo systemctl restart zyphron-agent
```

The agent keeps using `http://127.0.0.1:7800`, which Caddy now sends to
whichever server version is current.

## Watching from outside

The server cannot tell you it is down. Run `zyphron watch` on another machine
(any small VM): it probes every site Zyphron routes once a minute, sends the
server heartbeats, keeps the list of sites on disk, and emails you itself when
the server stops answering. The server opens `incident.site_down` when a site
fails twice in a row from outside, and `incident.watch_silent` when the watcher
stops reporting.

```sh
# on the Zyphron server
sudo zyphron server token create --kind watch     # heartbeats and targets only
# on the other machine
sudo install -d -m 0700 /etc/zyphron
echo '<the token>' | sudo tee /etc/zyphron/watch.token >/dev/null && sudo chmod 0600 /etc/zyphron/watch.token
cat <<'ENV' | sudo tee /etc/zyphron/watch.env
ZYPHRON_SERVER=https://zyphron.example
ZYPHRON_SMTP_URL=smtps://user:pass@smtp.example:465
ZYPHRON_MAIL_FROM=Zyphron watch <watch@example.com>
ZYPHRON_MAIL_TO=you@example.com
ENV
sudo install -m 0644 deploy/systemd/zyphron-watch.service /etc/systemd/system/
sudo systemctl enable --now zyphron-watch
```

## Backups

Create `/etc/zyphron/backup.yaml` (any restic repository: a local path, S3,
SFTP), then:

```sh
zyphron backup init && zyphron backup run && zyphron backup test
```

```yaml
target:
  repo: s3:https://<endpoint>/<bucket>/zyphron
  password_file: /etc/zyphron/secrets/restic-password
  env: {AWS_ACCESS_KEY_ID: "...", AWS_SECRET_ACCESS_KEY: "..."}
sources:
  postgres_container: zyphron-postgres
  db_name: zyphron
  db_user: zyphron
  paths: [/etc/zyphron]
  # Optional: adopted app databases, each with its own snapshots and restore test.
  databases:
    - name: shop                 # snapshots tagged zyphron-db-shop
      container: legacy-db-1     # the adopted Postgres container
      db: app
      user: app
      restore_image: postgres:16-alpine   # its major version or newer (default postgres:17-alpine)
```

`zyphron backup test` restores Zyphron's database (it must have `schema_migrations` rows) and each
listed database (it must have tables) into throwaway containers. A database that fails to back up
or restore does not stop the others; the command fails and names it.
