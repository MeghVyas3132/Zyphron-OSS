# Staging behind an existing Caddy edge

Run Zyphron on a host whose ports 80 and 443 already belong to another Caddy
(the "edge"), without touching the sites the edge serves. This is how Zyphron
runs before an [edge handover](../edge-handover/README.md) makes its own Caddy
the edge.

What changes on the host, and how to undo each step:

| Step | Change | Undo |
| --- | --- | --- |
| 1 | Zyphron's Caddy runs without host ports | `systemctl stop zyphron-agent` |
| 2 | the edge container joins the `zyphron` Docker network (no restart) | `docker network disconnect zyphron <edge>` |
| 3 | the edge gets one site file and an `on_demand_tls` global option; graceful reload | delete both, reload |

Other sites on the edge keep their certificates and config: only sites with
`tls { on_demand }` use the ask check, and only this file has it.

## 1. Zyphron's Caddy behind the edge

In `/etc/zyphron/system.yaml`, remove the `ports:` of `zyphron-caddy` (the edge
reaches it over the Docker network). Then run the agent with HTTPS off (the edge
terminates TLS) and the ask check on the network:

```sh
# /etc/zyphron/agent.env (the agent unit passes these flags)
ZYPHRON_AGENT_FLAGS=--caddy-https=false --caddy-ask-listen :7801
```

Keep Zyphron small next to the apps already on the host. Every container
Zyphron starts has memory and CPU limits; cap the two processes too:

```ini
# systemctl edit zyphron-server (and zyphron-agent)
[Service]
CPUQuota=50%
MemoryMax=512M
```

Install with `sh install.sh --profile lite` if the host cannot spare 2 GB for
BuildKit; lite deploys images built elsewhere.

## 2. Join the networks

```sh
docker network connect zyphron <edge-container>
```

`docker network connect` does not restart the container.

## 3. The site file and the ask check

Copy `zyphron-staging.caddy` next to the edge's other site files and set
`ZYPHRON_BASE_DOMAIN` in the edge's environment (or replace
`{$ZYPHRON_BASE_DOMAIN}` with the domain). In the edge's main Caddyfile, add
to the global options block (create one at the top if there is none):

```caddyfile
{
	on_demand_tls {
		ask http://zyphron-caddy:7801/ask
	}
}
```

This was checked with `caddy validate` and `caddy adapt` on Caddy 2.11: only
the Zyphron names get the on-demand policy. Check yours, then reload without
dropping connections:

```sh
docker exec <edge-container> caddy validate --config /etc/caddy/Caddyfile
docker exec <edge-container> caddy reload --config /etc/caddy/Caddyfile
```

## 4. DNS and the first deploy

Point `<base>` and `*.<base>` at the host. Initialise with the base domain:

```sh
sudo zyphron server init --profile lite --base-domain <base> \
  --db-password-file /etc/zyphron/secrets/postgres-password --agent-token-file /etc/zyphron/agent.token
```

A name gets its certificate on the first request to it, once Zyphron serves it;
names Zyphron does not serve get no certificate (the ask check says 404), so
strangers cannot use up the CA's rate limit.

## Checking it

```sh
curl -sI https://<project>.<base>/          # served by Zyphron, through the edge
curl -s 'http://zyphron-caddy:7801/ask?domain=nope.<base>'   # from the edge: 404
```

The sites the edge already served answer exactly as before.
