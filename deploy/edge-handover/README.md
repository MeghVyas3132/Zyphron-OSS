# Edge handover

Moves ports 80 and 443 from an existing edge proxy (for example a Caddy
container started by Docker Compose) to Zyphron's Caddy without failing a
request, and back. `make test-rehearsal` rehearses all of it, the undo
included, under HTTP/1.1, HTTP/2 and HTTP/3 load over IPv4 and IPv6, behind a
host firewall that opens only 22, 80 and 443.

## How it works

Two containers cannot publish the same port, so a third one carries the
traffic while they change places:

1. `handover.sh switch` starts `zyphron-caddy-handover`, a copy of Zyphron's
   Caddy with the same configuration, certificates and networks. It checks
   that the copy serves every site, then adds firewall rules that send **new**
   connections for this host's ports 80 and 443 (TCP and UDP) to the copy.
   Established ones stay on the old edge.
2. `handover.sh drain` lets the old edge finish the requests it is answering and what it is sending. It is then stopped, which frees the ports, and Zyphron's Caddy is
   started again with the real ports.
3. `handover.sh finish` checks that whichever container now publishes 443
   serves every site the copy still serves, removes the rules, and stops the copy once its requests
   are done.

The undo is the same three steps with the two edges swapped.

- Visitors keep their own address: the packets are forwarded to the container,
  not proxied.
- Containers' own connections to other sites on ports 80 and 443 (payment
  APIs, ACME) are left alone, and containers can still reach this server's
  sites by their public names.
- Rules are tagged `zyphron-edge-handover`; only those are ever removed. They
  do not survive a reboot, nor does the switch need to: finish it in one
  sitting.
- A check that fails moves no traffic, or moves it back.

## Zyphron's own Caddy

`replace.sh IMAGE` uses the same steps to give Zyphron's Caddy another image, and
goes back to the old one when the new one does not serve every site. An update of
Zyphron runs it by itself when `deploy/caddy` changed; run again, it goes on where
an earlier run was cut off. It changes nothing while another edge has port 443 or
a handover by hand is not finished. The dashboard, which the agent answers, is
away for some seconds meanwhile; the sites are not. `test/rehearsal/migration.sh` rehearses it.

## Before

- Zyphron's Caddy runs beside the old edge: in `/etc/zyphron/system.yaml` its
  `ports` are

  ```yaml
  ports:
    - {host_ip: 127.0.0.1, host: 8081, container: 80}
    - {host_ip: 127.0.0.1, host: 8444, container: 443}
  ```

  and it has `update: recreate` (the shipped file does). Without it the agent
  refuses to change the ports, and says so in `journalctl -u zyphron-agent`.

- It has every site the old edge has, and **valid certificates for all of
  them**. ACME challenges reach whichever edge owns ports 80 and 443, so it
  cannot get them by itself yet: copy the old Caddy's `/data/caddy/certificates`
  into its data volume, or use DNS-01.
- `conntrack` is installed (`apt-get install conntrack`), so HTTP/3 visitors
  move at once instead of after a timeout.
- Pick a quiet hour: WebSockets and other connections that stay open are cut
  when their edge stops, and their clients reconnect. Deploy nothing until the
  end.

## Commands

```sh
export CHECK_HOSTS="example.com www.example.com"    # every site

sudo -E ./handover.sh switch
# watch from outside for a few minutes, then:
sudo -E ./handover.sh drain          # downloads in progress reach their visitors
docker stop -t 60 <old-edge>
# in /etc/zyphron/system.yaml: zyphron-caddy's ports back to 80, 443 and 443/udp
sudo systemctl restart zyphron-agent
docker ps --filter label=zyphron.service=zyphron-caddy   # publishes 80 and 443?
sudo -E ./handover.sh finish
```

`docker stop` keeps the old edge's container, for the undo. If its restart
policy is `always`, set it to `unless-stopped` first (`docker update`), or a
reboot would start it again.

**Undo before `finish`:** `docker restart <old-edge>` (after `drain` it has no
sites until then) (if Zyphron's Caddy already
has the real ports, put the 8081/8444 ones back first), then `finish`.

**Undo after `finish`:** `switch`; `systemctl stop zyphron-agent`; `drain`; put
the 8081/8444 ports back in `system.yaml` and start the agent; `docker start <old-edge>`; `finish`.

Every command is safe to run again. `handover.sh status` says where things
are. `PUBLIC_ADDR` and `PUBLIC_ADDR6` override the addresses the script checks
through (default: this host's source addresses towards the internet).
