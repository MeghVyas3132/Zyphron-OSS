# Edge handover

Moves ports 80 and 443 from an existing edge proxy (for example a Caddy
container started by Docker Compose) to Zyphron's Caddy without failing a
request. Rehearsed by `make test-rehearsal`
(`test/rehearsal/edge_handover_test.go`), under steady load, with a host
firewall that only opens 22, 80 and 443.

## How it works

1. Zyphron's Caddy is already running with the same sites, listening on
   alternate ports (below: 8081 and 8444). Those ports are not reachable from
   outside.
2. `handover.sh 8081 8444` inserts, at the top of the chains, rules tagged
   `zyphron-edge-handover`:
   - `nat PREROUTING`: new connections to 80/443 are redirected to 8081/8444.
     They come before Docker's own `DOCKER` jump, so they win.
   - `nat OUTPUT`: the same for connections from the host to its own public
     address (mirrors Docker's OUTPUT rule).
   - `filter INPUT`: accepts 8081/8444 **only for redirected connections**
     (`--ctstate DNAT`). A redirect rewrites the port before INPUT sees it, so a
     firewall that only opens 80/443 would otherwise reject every redirected
     connection. The rehearsal fails without these rules; direct access to
     8081/8444 stays rejected.
3. Established connections stay on the old edge (connection tracking). Stop it
   gracefully (`docker stop -t 30 <old-edge>`): Caddy finishes in-flight
   requests and closes idle keep-alive connections, and clients reconnect to
   the new edge.
4. Undo at any time with `rollback.sh`, after starting the old edge again.

## Commands

```sh
# 0. check the new edge answers locally
curl -sI http://127.0.0.1:8081/ -H 'Host: example.com'

# 1. switch (prints what it verified)
sudo deploy/edge-handover/handover.sh 8081 8444

# 2. watch from outside the server for a few minutes, then stop the old edge
docker stop -t 30 <old-edge-container>

# rollback (old edge first, then the rules)
docker start <old-edge-container>
sudo deploy/edge-handover/rollback.sh
```

Both scripts are idempotent. `PUBLIC_ADDR=<address>` overrides the address
`handover.sh` verifies through (default: the source address of the default
route). If that check fails, the script rolls back by itself.

## Making it permanent

iptables rules do not survive a reboot. After the handover is verified,
Zyphron's Caddy is moved to ports 80/443 directly (publish the real ports, then
run `rollback.sh`); the redirect exists only to make the switch gap-free.
