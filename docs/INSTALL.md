# Installing Zyphron

> Status (2026-12-28): v0.2.1 is the first public release. It has not run in production
> yet, so try it on a server you can afford to rebuild.

Servers: Linux amd64 or arm64 with Docker Engine and systemd; 2 GB RAM minimum
(`lite`), 4 GB recommended. The CLI also runs on macOS and Windows.

## One command

```sh
curl -fsSLO https://raw.githubusercontent.com/MeghVyas3132/Zyphron-OSS/main/install.sh
sh install.sh --dry-run        # see every step first
sh install.sh
sh install.sh --profile lite   # deploys images only (no BuildKit, no registry)
sh install.sh --version main   # the newest change that passed every check, instead of a release
```

Two profiles: **full** (default) builds from your repositories (rootless
BuildKit, a registry, pipelines, GitHub); **lite** runs only Postgres and Caddy
and deploys images built elsewhere, for small hosts. The profile is
`ZYPHRON_PROFILE` in `/etc/zyphron/zyphron.env`, which the agent and server
units both read; `zyphron server init --profile` sets it too (restart both).

Running the script again upgrades, and keeps the profile, the mirror and the signature
rule of the first time. `--prefix DIR` installs the program alone, as a CLI for a
server elsewhere: no units and no containers.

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
   # the folders the server and the containers share, now and after a reboot
   sudo install -m 0644 deploy/tmpfiles.d/zyphron.conf /etc/tmpfiles.d/zyphron.conf
   sudo systemd-tmpfiles --create /etc/tmpfiles.d/zyphron.conf
   # the image registry's settings
   sudo install -d -m 0755 /etc/zyphron/zot
   sudo install -m 0644 deploy/zot-config.json /etc/zyphron/zot/config.json
   ```
   On Ubuntu 24.04 and other hosts that have `/etc/apparmor.d/abi/4.0`, BuildKit needs
   its AppArmor profile:
   ```sh
   sudo install -m 0644 deploy/apparmor/zyphron-buildkit /etc/apparmor.d/zyphron-buildkit
   sudo apparmor_parser -r /etc/apparmor.d/zyphron-buildkit
   sudo sed -i 's/apparmor=unconfined/apparmor=zyphron-buildkit/' /etc/zyphron/system.yaml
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

## The dashboard

The server serves three things to a browser: Zyphron's landing page at `/`, a
login page, and the dashboard behind it. There is no sign-up page: an install
has one owner, who logs in with a passkey. The first one is added with a link
from the server, which works once, for 15 minutes:

```sh
sudo zyphron server passkey
```

Open it on the device whose passkey you want to use. More passkeys are added in
the dashboard's Settings; run the command again if you lose them all.

Passkeys belong to one address, and browsers want HTTPS for it. Zyphron's Caddy
serves the dashboard at `https://<domain>` from the start (point the domain itself
at this server, not only `*.<domain>`), or at `https://zyphron.<ip>.sslip.io` without
a domain. The server listens on `127.0.0.1:7800` only; Caddy reaches it through a
socket that the agent makes, so no port is opened. With Cloudflare connected,
`www.<domain>` leads there too. For another address, whose DNS you point here:

```sh
echo ZYPHRON_DASHBOARD_URL=https://ops.example.com | sudo tee -a /etc/zyphron/server.env
sudo systemctl restart zyphron-server
```

To keep it off the internet, use `ZYPHRON_DASHBOARD_URL=http://localhost:7800`
and an SSH tunnel (`ssh -L 7800:127.0.0.1:7800 <server>`). Changing the address
later means adding the passkeys again. A self-deployed server takes the setting
from its own service: `zyphron services set zyphron/server --env
ZYPHRON_DASHBOARD_URL=...`, then a deploy.

`ZYPHRON_NO_LANDING=1` sends `/` to the login page instead of the landing page.

## Names and custom domains

An app answers at `<address>.<domain>`. A new app is asked for its address; the
repository's name is suggested, and a name something already uses is refused. Set
the base domain and the server's public IP in `/etc/zyphron/server.env` (read by
the server's unit):

```sh
ZYPHRON_DOMAIN=zyphron.example
ZYPHRON_PUBLIC_IP=203.0.113.7
```

Without a domain of your own, set only the IP: apps then answer at
`<address>.<ip-with-dashes>.sslip.io`, which resolves with no DNS set up.

**With Cloudflare**, connect it once: in the dashboard under Settings, or

```sh
zyphron cloudflare connect --api-token-file ./cf-token
zyphron cloudflare status
```

The token needs one permission, Zone, DNS, Edit, for the base domain's zone (in
Cloudflare: My Profile, API Tokens, the template "Edit zone DNS"). Zyphron stores it
encrypted, makes the record `*.<domain>` for this server, and gets one certificate
for `<domain>` and `*.<domain>`, so every new app is online over HTTPS at once.
Nothing restarts. It marks the records it makes with this server's own mark and never
changes or removes any other, another Zyphron's neither: a wildcard record that leads elsewhere is reported, not replaced, and a
name with a record of its own keeps it. `zyphron cloudflare disconnect` forgets the
token; the records stay. After the server's address changed, set `ZYPHRON_PUBLIC_IP` and
connect again: every record it made moves along.

**With another DNS provider**, make a wildcard record `*.<domain>` pointing at the
IP yourself.

```sh
zyphron apps create acme/shop --address shop   # project, service and first deploy
zyphron projects create shop --address store   # an empty project
zyphron projects address shop shop2            # change it; the old one stops answering
```

An app that is being moved here has a name in use elsewhere: `--take` (in the
dashboard: "Use it anyway") gives it to the new project. Visitors still go where the
name's own record leads until you change it.

A custom domain is routed only once its DNS points at this server:

```sh
zyphron domains add shop www.shop.example   # prints the record to create
zyphron domains list shop                   # pending, verified or failing, and why
zyphron domains remove shop www.shop.example
```

A subdomain gets a CNAME to `<address>.<domain>`; an apex domain gets an A
record to the server's IP. When Cloudflare is connected and its token covers the
domain, Zyphron makes that record; otherwise, and when the name has another record
already, it shows it to you. Zyphron checks pending domains every minute and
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

[Connecting Cloudflare](#names-and-custom-domains) does this by itself. For the other
providers, on the server:

```sh
sudo zyphron dns set hetzner --domain zyphron.example --token-file ./dns-token
# route53 also needs: --setting access_key_id=AKIA... --setting region=eu-west-1
```

The token is sealed with the master key, like every stored credential (run
`server init` first). Caddy reads it from a file only root can read, in
`/var/lib/zyphron/caddy`; it is never in Caddy's config or the plan. The agent uses a
new token within a minute, without a restart, and keeps the old one if Caddy refuses
the new. This needs Zyphron's own Caddy with that directory mounted, as in the shipped
`/etc/zyphron/system.yaml`; an older file needs the mount added, which
replaces Caddy once ([deploy/edge-handover](../deploy/edge-handover/README.md) does
that without a gap). `sudo zyphron dns unset` goes back to one certificate per name.

### Behind Cloudflare's proxy

With Cloudflare connected, a project can sit behind Cloudflare's proxy:

```sh
zyphron projects cloudflare shop on    # or off
```

This turns the proxy on for every name of the project, and for those of services
added later. It lists what it leaves alone: names whose DNS is elsewhere, and records
that still lead to another server. It refuses when a custom domain would stop
answering: Cloudflare turns away visitors of a CNAME from outside your Cloudflare
account, so give such a domain an address record first. While it is on,
the domain checks accept Cloudflare's addresses, and Caddy takes the visitor's
address from `CF-Connecting-IP`, only on requests coming from Cloudflare.

## Memory and CPU

Every app container has a memory and a CPU limit. A service that sets none gets
its stack's, from what its build detected: Node and Python apps 512 MB and half
a CPU, Go and static sites 256 MB and half a CPU; anything
else the server's default memory and one CPU. `zyphron services set` overrides
them (`--memory`, `--cpus`). Its release command and cron jobs run under the same limits.

A service OOM-killed three times within 30 minutes gets half again as much
memory (once an hour at most, up to `--max-memory`, by default four times its limit
and never past the server's memory budget), if the host and the server's memory budget have room;
otherwise an incident is opened. Both are emailed. The copies that run get it at once,
without a restart, as they do when you raise `--memory`; a lower limit applies with the
next deploy.

The agent also watches the host every 30 seconds. Under 10 % of memory
available, under 10 % free where Docker keeps its data or on `/var/lib/zyphron` (`--watch-disk`), or
tasks waiting for a CPU more than half the time, for 15 minutes, is emailed,
and so is its end.

Once a day the agent reads the certificate Caddy serves for each site and
emails when one expires within 14 days (Caddy renews 30 days ahead, so its
renewal is failing) or has expired. The server opens an incident, emailed,
when the agent has not reported for 3 minutes, and when the outside-in watcher
(`zyphron watch`, once it has reported) has been quiet for 5; both say when
they are back.

### Ballast (hosts that reclaim idle machines)

Some free tiers reclaim a machine that looks idle (CPU,
network and memory use all under some percentage for a week). With
`ZYPHRON_BALLAST_FLOOR_PERCENT=25` in `/etc/zyphron/agent.env`, the agent holds memory up to
25 % of the total in one container, `zyphron-ballast`, which shrinks as your
apps use more, goes away below 10 % available, and is the first thing the
kernel kills. Off by default.

## Email about releases

Every release decision is in the activity feed (`zyphron events --follow`).
To also hear of problems, repairs, releases and the week's report by email, give Zyphron
a mail server or a Resend key: under *Settings*, *Email*, or with
`zyphron email set --help`. The settings are stored, encrypted, only after a test email
went out with them. The agent keeps a copy: it emails when the server itself, or its
database, is down.

An install that is set up by scripts can put them in `/etc/zyphron/zyphron.env` instead,
which wins over the dashboard. The SMTP URL can hold a password, so it is read from the
environment only, never from a flag:

```sh
# either a mail server
ZYPHRON_SMTP_URL=smtps://user:password@smtp.example.com:465
# or Resend, with the API key in a file only the server can read
ZYPHRON_RESEND_KEY_FILE=/etc/zyphron/secrets/resend.key

ZYPHRON_MAIL_FROM="Zyphron <ops@example.com>"
ZYPHRON_MAIL_TO=you@example.com
# optional: which events email (default: promoted, rolled back, failed, incidents, domain.unrouted, resource.raised, host pressure, certificates, cron jobs, backups, restarts that did not help, the weekly report)
ZYPHRON_MAIL_EVENTS=release.rolled_back,release.failed,incident.*
```

Resend only sends from a domain you have verified with them (DNS records).
An email that cannot be sent after several tries is recorded in the feed.

## Full monitoring (optional)

Zyphron's own charts, logs and alerts need nothing extra. For Grafana, longer log search
and traces, turn it on under *Server*, *Full monitoring*, or with `zyphron monitoring on`.
Zyphron downloads, connects, limits and updates these programs itself:

| Program | Keeps | Memory at rest | Memory limit |
|---|---|---|---|
| VictoriaMetrics | metrics, 14 days | 10 MB | 256 MB |
| VictoriaLogs | what every container writes, 14 days and at most 3 GB | 15 MB | 256 MB |
| Jaeger | traces, 3 days | 12 MB | 256 MB |
| OpenTelemetry Collector | nothing; apps send to it | 25 MB | 128 MB |
| Grafana | its dashboards and users | 250 MB | 448 MB |

Memory at rest was measured on a small test server; it grows with traffic. The programs
take about 2.5 GB of disk.

- Grafana answers at `grafana.<your domain>`. Log in as `admin` with the password from the
  dashboard or `zyphron monitoring password`. Its login page is public: anyone can open it,
  nobody gets in without the password.
- Apps that use OpenTelemetry need no settings: from their next release on they get
  `OTEL_EXPORTER_OTLP_ENDPOINT`, unless they set their own. Nothing is restarted for it.
- Apps come first. It starts only with 700 MB of memory to spare, stops when less than 12 %
  of the memory has been free for two minutes or the disk fills up, and comes back after
  half an hour of room. If the server runs out of memory, the kernel ends these first.
- `zyphron monitoring off` stops it and keeps the data, in the Docker volumes
  `zyphron-metrics`, `zyphron-logs`, `zyphron-traces` and `zyphron-grafana`. They are not
  part of the backups.
- Logs hold what your apps write, personal data included, for as long as you set.

## Answers in plain words (optional)

Zyphron works without a language model, and no decision of it is ever made by one. If
you connect one, it can explain an incident, the logs or the week in plain words, and
answer questions about the server:

- Dashboard: *Settings*, *Plain-language answers*. Then use *Ask*, or *Explain it* beside
  an incident.
- Terminal: `zyphron explain "why did shop/web restart last night?"`

Choose Groq (suggested), OpenAI, OpenRouter, or Ollama on the server itself, which keeps
everything there. For another service that speaks OpenAI's chat API, put its address in
the server's settings file as `ZYPHRON_MODEL_URL` and choose it in the list. The key is
stored encrypted after a test question that holds nothing about your server.

With a question go the state of the server, recent incidents, the week's report and, when
you name a service, its releases and latest log lines. Values that look like passwords,
keys and tokens, and email and network addresses, are taken out first. That is done by
pattern, so a secret an app logs in an unusual form can get through: if your logs hold
such things, use a model on your own server. The model gets no tools and cannot change
anything. What it writes can be wrong and is marked as its own.

## Tokens

The installer makes one owner token for the `zyphron` command. Make another for each
machine or program, so that one can be revoked alone: under *Settings*, or

```sh
zyphron tokens create "my laptop"   # printed once
zyphron tokens                      # which there are, and when each was last used
zyphron tokens revoke 4
```

## Deploying on every push (GitHub)

Zyphron builds from GitHub through its own GitHub App (no personal tokens).
GitHub must reach the server over https. It uses the [dashboard's
address](#the-dashboard); if that is private, GitHub is off, unless you route another
host to `127.0.0.1:7800` in a proxy of your own and name it in
`/etc/zyphron/server.env` (`ZYPHRON_PUBLIC_URL=https://hooks.example.com`).

Create the app and connect a service:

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
test database outside the server: previews cannot reach its containers); `preview: enabled: false` turns previews off. Pull requests from forks are ignored. `zyphron run shop/web`
runs the deploy branch by hand.

GitHub sends each push once. One that arrives while Zyphron is down is not lost: at
its start, and every 15 minutes, Zyphron compares the branch with the last push it
heard of and runs what is missing.

With several services in one repository, `zyphron.yaml` has a section for each, by
its name in Zyphron; a run whose service is not among them fails:

```yaml
services:
  web: {build: {context: web}}
  api: {build: {dockerfile: api/Dockerfile}}
```

The app's private key and webhook secret are
stored encrypted with the master key (`/etc/zyphron/secrets/master.key`).

## Zyphron updating itself

The dashboard's page of the server says which version runs and whether a newer
one is out. Out of the box Zyphron looks four times a day, tells you once per
version (by email too), and installs nothing until you say so:

```sh
zyphron update                      # what runs, and what is out
zyphron update install              # install it now
zyphron update set --mode window --at 03:30 --zone Europe/Paris   # by itself, in the two hours after
zyphron update set --mode off       # do not even look
```

`--channel` chooses what counts as newer: `stable` (releases, the default),
`beta` (release candidates too), or `main` (every change that passed all
checks). Follow `main` only if you decide what is merged there: that code runs
as root on your server minutes later. For a fork, the release URL in
`/etc/zyphron/zyphron.env` says whose `main` it is.

What an update does, whoever started it:

1. It downloads the version and checks its signature, made by this repository's
   release workflow. Without `cosign` on the server it fetches one whose
   checksum is part of the running version. Nothing unsigned is installed.
2. It writes the database to `/var/lib/zyphron/update/before-<version>.sql.gz`
   (the newest three are kept), restores that into a copy and lets the new
   version bring the copy up to date and read it.
3. It waits for builds, releases and backups to end.
4. It puts the new version in place and restarts the agent, then the server.
   Both must run for 20 seconds without a restart, in touch with each other, and
   the agent may have no trouble the old one did not have.
5. If they do not, the old version returns by itself, and you get an email that
   says why. Zyphron does not try that version again unless you ask. An update
   that failed before anything changed, such as a download, is tried again after
   an hour, then once a day.
6. If the version comes with another Caddy, that is replaced last. A copy of the
   running one takes over new connections while the old one finishes its answers,
   and the new one must serve every site that answers now before it gets the
   ports. If it does not, the old Caddy returns, and you get an email.

Your apps are not part of any of this, and no request is refused. Only connections
that stay open for minutes, such as WebSockets, reconnect when Caddy is replaced. The
dashboard is away for a moment, or up to half a minute if the old version has to
return. A build that a restart cuts off anyway starts over. A crash or a power
cut in the middle is no special case: the update is finished or taken back when
the machine is up again.

To go back on purpose, use `zyphron agent upgrade --version v… --allow-downgrade`; a version works with the database of the next one.
The version you left is not installed by itself again, the one after it is.
A private mirror (`--release-url`) offers versions in `channels.json`, such as
`{"stable": "0.3.0"}`. One that serves builds nobody signed needs
`ZYPHRON_UNSIGNED_UPDATES=1` in `/etc/zyphron/zyphron.env`.

A Caddy of your own in `/etc/zyphron/system.yaml` is left alone. Postgres, the
registry and BuildKit are not updated by themselves; their versions are in the
same file.

## Upgrading by hand

```sh
sudo zyphron agent upgrade                    # to the version the server runs
sudo zyphron agent upgrade --version v0.2.1
```

It downloads the release from where the install did (GitHub, or the mirror
given to `install.sh --release-url`, kept in `/etc/zyphron/zyphron.env`),
checks the archive against `checksums.txt` and, when `cosign` is installed,
that file's signature, made by the release workflow for a `v*` tag; nothing on
disk changes unless every check passes. The running binary is kept as
`/usr/local/bin/zyphron.prev`, then the agent and the server restart; containers and Caddy
keep running. An install made with `install.sh --require-signature` refuses an
unsigned or unverifiable release on every upgrade, and no flag waives it. An
older release is refused unless you pass `--allow-downgrade`.

## Zyphron deploying itself

Zyphron's server can run as project `zyphron`, service `server`: every push to
its repository is tested, built (`deploy/server/Dockerfile`) and released
blue-green by Zyphron itself, with the agent as keeper. Before the switch the
new server's `/healthz` (which pings Postgres) must answer 200 on its own
address, within a minute of its container's start; after it, the agent's next
long-poll, now through the new server, must succeed within another minute. If
either fails the previous server keeps or takes back the traffic, the failed one
is stopped and kept for inspection, and the owner is emailed. Migrations only add (a test refuses `drop`, `rename` or
a type change without a `-- contract: <release>` comment), so the previous
server always works against the newer schema. The server answers at the base
domain and `zyphron.<domain>`.

The previous server stays warm for 15 minutes and finishes the builds it was
working on. One that it does not finish in that time is started over by the new
server, unless its branch has a newer commit by then.

Switching an install from the host server to the container (once). **The last command
takes every site down for some seconds**, because Caddy gets another port and two
cannot share 80 and 443: choose a quiet moment, or move the traffic to a copy
meanwhile with [the edge handover](../deploy/edge-handover/README.md).

```sh
zyphron projects create zyphron
zyphron services set zyphron/server --port 7800 --health-path /healthz \
  --env ZYPHRON_DOMAIN=zyphron.example --env ZYPHRON_PUBLIC_IP=203.0.113.7   # and the mail settings
zyphron services link zyphron/server --repo <owner>/Zyphron-OSS
zyphron run zyphron/server            # the host server builds and releases the container
zyphron releases zyphron/server       # go on only when it says promoted
# then: stop the host server, let Caddy serve the agent's door on 127.0.0.1:7800
sudo systemctl disable --now zyphron-server
# in /etc/zyphron/system.yaml, zyphron-caddy ports: add {host_ip: 127.0.0.1, host: 7800, container: 7800}
echo ZYPHRON_CADDY_INTERNAL_LISTEN=:7800 | sudo tee -a /etc/zyphron/agent.env
sudo systemctl restart zyphron-agent
```

The agent keeps using `http://127.0.0.1:7800`, which Caddy now sends to
whichever server version is current.

## Around the clock

The agent looks after live apps without being asked. Every 15 seconds it requests
each copy's health path (`/` without one) through Caddy; one that fails for a
minute is restarted. After three restarts that do not help you get an email, and
Zyphron tries once an hour. Give every service a health path that checks what it
needs: that is what Zyphron judges by.

```sh
zyphron status                 # what runs, what is wrong, how the server is doing
zyphron top                    # what the server and every app use now
zyphron services set shop/web --max-replicas 4   # add copies while their CPU is busy
zyphron learned                # what is usual for each app, what a core serves, slow leaks (--forget starts anew)
zyphron slo                    # requests answered in 30 days, and the error budget left
zyphron ps                     # every container on the server, yours too
zyphron logs shop/web -f --search error   # what an app writes; container:<name> for any other
zyphron metrics shop/web --last 7d   # CPU, memory, requests, errors and P95 over time
zyphron incidents --timeline   # each problem and what was done about it
zyphron report --days 30       # the report that is emailed on Mondays
zyphron services set shop/web --heal=false   # report this one, never restart it
```

The dashboard has the same under Incidents. On the host it watches disks, inodes,
memory, CPU, failed systemd units, the clock, pending reboots and security updates,
and leaves acting on those to you; Ubuntu's `unattended-upgrades` installs the last.

```sh
zyphron reboot                 # does the server need a restart?
zyphron reboot --quiet         # at the quietest hour of the next day; or --at, --now, --cancel
zyphron disk                   # what images take; --clean removes what old releases left
```

A planned restart waits up to two hours for releases, jobs and backups to end. Then it
notes what runs, restarts the server, and starts whatever does not come back, also
containers Docker leaves stopped. Activity, and your email, say how it went. The same
is on the Server page. Zyphron never restarts the server by itself.

Agent flags: `--care=false` turns restarts and live checks off, `--clean-images=false`
the removal of old images.

The agent leaves a sign of life on disk every 30 seconds. After a crash or a power cut
it says how long the whole server was off, and that time counts against uptime and
error budgets.

## A public status page

```sh
zyphron projects status-page shop on    # or the switch on the project's page
```

`https://<your dashboard>/status/shop` then shows anyone which of the project's
services answer, 90 days of history and the outages of the last two weeks. It never
says why, or what runs there: only the names of the services. It is off by default.
The page lives on the same server, so it is away when that is; with `zyphron watch` on
another machine, what visitors could not reach from outside counts as well.

## Trying an app out

```sh
zyphron drill load shop/web --path /products   # more and more requests until something gives
zyphron drill kill shop/web                    # one copy crashes
zyphron drill hang shop/web                    # one copy stops answering
zyphron drill last                             # how the last one went
```

or *Try it out* on the service's page. Only you start these, one at a time, and never
next to a release or a backup.

- **load** asks for one page with GET, 5 times a second at first, then twice as often
  every 8 seconds, up to 200 (`--max-rate`, at most 500). It ends as soon as requests
  fail or take over a second, visitors of any app get errors, or the server runs short
  of memory or CPU. Choose a page that changes nothing. These requests are not counted
  as visitors, and the hour is left out of what Zyphron learns.
- **kill** and **hang** hit one copy, time how long it is away, and ask for the site
  as a visitor meanwhile. With more than one copy nobody should notice. With only one,
  visitors do, so it wants `--anyway`; what they miss counts against the error budget.

With more than one copy, Zyphron sends visitors to a copy only while it answers: one that
restarts or hangs is left out within seconds, and is back once it answers again.

## Deleting

```sh
zyphron services delete shop/web   # asks for the name; --yes for scripts
zyphron projects delete shop
```

or at the bottom of the service's or project's page. Containers, releases,
variables and domains go; named volumes stay (`docker volume rm` deletes one). A
project that holds adopted containers is refused until you release them.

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

If the watcher's token or the agent's may have leaked, make a new one, put it in
place of the old one and revoke that on the Zyphron server:

```sh
sudo zyphron server token list                   # every kind, and when each was last used
sudo zyphron server token revoke 7
```

## Header rules, redirects, paths and compression

Each service can have header rules and redirects, which Caddy applies to all of
its hosts at once, without a deploy (previews get none):

```sh
zyphron services set shop/web \
  --request-header 'X-Real-IP: {client_ip}' --request-header '-Cf-Connecting-Ip' \
  --response-header 'X-Frame-Options: DENY' \
  --redirect 'www.shop.example/* https://shop.example/* 308' --redirect '/old /new 301'
zyphron services set shop/web --clear http    # remove them all
```

The flags of this section together replace the service's whole set of rules, so
give all of them each time. `-NAME` removes a header; `{client_ip}`, `{host}` and
`{scheme}` are filled in and any other brace is plain text. A redirect is
`FROM TO [STATUS]` (302 by default): one path, or everything under one with
`/*`, optionally on one host. The query is kept.

`--path` treats some paths of the service's hosts differently, and `--compress`
compresses answers (zstd or gzip, when the visitor accepts it):

```sh
zyphron services set shop/web --compress \
  --path '/api/* billing-api-1:3000 strip' \
  --path '/metrics 404' \
  --path '/assets/* header Cache-Control: public, max-age=31536000'
```

Put these rules on the service. A route in a hand-written `plan.json` that names a
deployed service is refused.

A path rule is one of `PATH NAME:PORT [strip]` (another service or adopted
container answers; `strip` removes the path's prefix first), `PATH STATUS` (an
empty answer) or `PATH header NAME: VALUE`, which wins over a `--response-header`
of the same name. The name of the container is the one
`zyphron adopted list` or the plan shows. Requests get 503 while nothing runs
behind it.

## Networks between projects

Each project's containers share a network of their own
(`<network>-app-<project>`), and its previews another
(`<network>-preview-<project>`). Containers of different projects cannot reach
each other, and a preview, which runs code from a pull request, cannot reach
the project's live containers or databases: give previews a test database
outside the server. To let a service reach another project on purpose:

```sh
zyphron services set shop/web --network project:billing
```

Docker's default address pools hold about 30 networks. For more projects, add
to `/etc/docker/daemon.json` before installing (Docker must restart to read it,
which restarts containers unless `live-restore` is on):

```json
{"default-address-pools": [{"base": "10.201.0.0/16", "size": 24}]}
```

On an existing install, upgrade the agent before the server: the server's plans
name networks that an older agent does not create.

## Backups

**From the dashboard.** Open *Backups*, give the address of an S3 bucket and its
keys (or a folder, such as a mounted disk), and Zyphron does the rest: it finds the
Postgres databases (every one in a server that has tables), volumes and writable
folders of the containers that run,
backs all of them up at once and then every night, and tests a restore now and
every week. The page says when something new is not backed up. Another kind of
database (MySQL, MongoDB, Redis) is copied as files while it runs, which may not
restore: give it a dump of its own.

**Save the recovery file** the page offers and keep it somewhere else. On a new
server, set backups up with the same place and keys and the password from that
file, and the list of backups is back. The new server makes no backup of its own
until you press *Back up now*: its empty databases would be the latest backup, and
push the real ones out. Restore first (see [Restoring](#restoring)).

The page also backs up, tests a restore, and restores a copy next to the live
database, each with a click. The same through the API: `GET` and `POST /v1/backups`.

**From a file**, for other kinds of storage and full control. It is used instead of
the dashboard's settings, which the dashboard then only shows. Create
`/etc/zyphron/backup.yaml` (any restic repository: a local path, S3, SFTP), then
create the repository and take and test the first backup:

```sh
sudo zyphron backup init && sudo zyphron backup run && sudo zyphron backup test
```

```yaml
target:
  repo: s3:https://<endpoint>/<bucket>/zyphron
  password_file: /etc/zyphron/secrets/restic-password
  env: {AWS_ACCESS_KEY_ID: "...", AWS_SECRET_ACCESS_KEY: "..."}
# All optional; these are the defaults, but for volumes and databases, which
# default to none. "off" turns a schedule off.
schedule: "0 3 * * *"        # five-field cron
test_schedule: "30 4 * * 0"  # restores the latest backup into throwaway containers
timezone: UTC
keep: {daily: 7, weekly: 4, monthly: 6}   # snapshots kept of each source
sources:
  postgres_container: zyphron-postgres
  db_name: zyphron
  db_user: zyphron
  # With the master key: without it a restored database cannot be read. A list
  # of your own replaces this one, so keep these two in it.
  paths: [/etc/zyphron, /var/lib/zyphron/agent]
  # Named Docker volumes, copied as they are at that moment. Certificates live
  # in Caddy's. Databases belong below, not here.
  volumes: [zyphron-caddy-data]
  # Adopted app databases, each with its own snapshots and restore test.
  databases:
    - name: shop                 # snapshots tagged zyphron-db-shop
      container: legacy-db-1     # the adopted Postgres container
      db: app
      user: app
      restore_image: postgres:16-alpine   # its major version or newer (default postgres:17-alpine)
```

A dump keeps owners, privileges and the roles they name, without the roles'
passwords: after a restore on another server set those again (`alter role app
password '...'`). `user` must be able to read everything, and to own what it
restores: usually the superuser. For Supabase that is `supabase_admin`, and
`restore_image` is the same `supabase/postgres` image as the container's, which
has its extensions. Backups made before this existed lack owners and privileges: run
`zyphron backup run` once after an upgrade.

**Keep two things somewhere other than this server:** the restic password (in the
recovery file; a
backup cannot be read without it) and the master key
(`/etc/zyphron/secrets/master.key`; without it the restored database's
credentials and environment stay sealed). With `/etc/zyphron` in `paths` both
are also inside the backup, encrypted with the restic password: whoever has
that password and the repository can read everything.

The agent backs up on the schedule, also while Zyphron's server is down, and
reads changes to the file within a minute. A backup missed while the machine
was off runs when it is back. Old snapshots are removed after each backup.
A failure is emailed at once, retried every hour, emailed again each day it
lasts, and once more when it passes. Storage that stays silent for five minutes
ends the backup, and is reported. Otherwise each source is backed up whatever happens
to the others, and a path or volume that does not exist is a failure, not an
empty backup: the others are backed up, and the message names it. When a file
cannot be read, the backup of the files is marked `zyphron-files-incomplete`: it
takes no complete one's place, and is restored only with `--snapshot`. A backup
folder inside a folder that is backed up is left out of it.

`zyphron backup test` restores Zyphron's database (it must have
`schema_migrations` rows) and each listed database (it must have tables) into
throwaway containers.

### Restoring

```sh
sudo zyphron backup list                      # every snapshot
sudo zyphron backup restore shop              # the latest, into app_restored_<time>
sudo zyphron backup restore shop --snapshot 1a2b3c4d --into app_monday
sudo zyphron backup restore-files /root/restored   # src/<path> and volumes/<name>
```

A restore never touches the live database: it fills a new one next to it, in
the same Postgres, and refuses one that has tables. If it fails, nothing is
left behind. A database you left out of the backups since, or that another
server backed up, goes into the Postgres that runs here under the same name; if
there is none, say which one: `zyphron backup restore shop --container <name>`.
Check the restored database, then switch, with the app stopped:

```sql
-- in psql, connected to the database "postgres"
alter database app rename to app_broken;
alter database app_restored_20260102_030405 rename to app;
```

or point the app's database URL at the new name. For Zyphron's own database
(`backup restore zyphron`), stop the server first. Files are never put back in
place for you: copy what you need out of the directory.

On a new server: install Zyphron, write `backup.yaml` with the same repository
and password, run `backup restore-files` and put `master.key` back, then
restore the databases. While the storage holds only another server's backups the
agent makes none, and says so by email and on the *Backups* page; `sudo zyphron
backup run`, once everything is back, is what starts them. Do not run it before:
the latest backup would then be the empty server's, and you would have to name the
right one with `--snapshot`. Two servers that both run need a place each. Rebuilding a whole server with one command is not built.
