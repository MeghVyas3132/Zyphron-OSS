# Installing Zyphron

> Status: pre-release. Phase 0 ships the agent, the server API, backups and the
> installer skeleton; the dashboard, deploys from GitHub and domains come in Phase 1.

Servers: Linux amd64 or arm64 with Docker Engine and systemd; 2 GB RAM minimum
(`lite`), 4 GB recommended. The CLI also runs on macOS and Windows.

## One command

```sh
curl -fsSL https://zyphron.art/install.sh | sh
sh install.sh --dry-run     # see every step first
```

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
   sudo install -d -m 0700 /etc/zyphron /etc/zyphron/secrets /var/lib/zyphron
   sudo install -m 0600 deploy/system.yaml /etc/zyphron/system.yaml
   head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' | sudo tee /etc/zyphron/secrets/postgres-password >/dev/null
   sudo chmod 0600 /etc/zyphron/secrets/postgres-password
   ```
   `system.yaml` lists the bootstrap components the agent runs (Postgres and
   Caddy). If something else already serves ports 80/443, change Caddy's host ports
   there and follow [the edge handover](../deploy/edge-handover/README.md).
5. Agent service:
   ```sh
   sudo install -m 0644 deploy/systemd/zyphron-agent.service /etc/systemd/system/
   sudo systemctl daemon-reload
   ```
6. Server and tokens (Postgres listens on `127.0.0.1:5433` once the agent runs):
   ```sh
   sudo zyphron server init --db "postgres://zyphron:$(sudo cat /etc/zyphron/secrets/postgres-password)@127.0.0.1:5433/zyphron"
   # put the printed agent token in /etc/zyphron/agent.token (mode 0600)
   sudo systemctl enable --now zyphron-agent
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
```
