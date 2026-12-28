# Zyphron's Caddy: Caddy with graceful-reload.patch, plus the DNS provider
# modules for wildcard certificates by the ACME DNS-01 challenge.
#
# The patch: every deploy loads a new configuration, and Caddy then shuts the
# old one's servers down while some connections have not sent their first request
# yet (a TLS handshake over the internet takes 100 ms or more). net/http closes
# those without an answer. With the patch the old servers wait for them. Drop it
# once Caddy does this itself; TestCaddyReloadKeepsNewConnections tells.
#
# shed-when-full.patch: an app with all the open requests it may have is refused
# more at once. Stock Caddy holds them for the time it retries (5 seconds), and
# two overloaded apps then use up its memory. TestCaddyBoundsAnOverloadedApp tells.
# Every module is pinned; a module
# whose repository has had no release in 18 months is left out (digitalocean,
# porkbun, ovh as of 2026-12). The list matches internal/proxy/dns.go.
#
# Servers replace their Caddy when this file or a patch changes. To give them
# Alpine's security fixes alone, change this date: 2026-12-28.
ARG CADDY_VERSION=2.11.9

FROM caddy:2.11-builder-alpine AS build
ARG CADDY_VERSION
COPY graceful-reload.patch shed-when-full.patch /src/
RUN git clone --quiet --depth 1 --branch v${CADDY_VERSION} https://github.com/caddyserver/caddy /src/caddy && \
    cd /src/caddy && git apply ../graceful-reload.patch ../shed-when-full.patch
# Fixed versions of what Caddy's own go.mod still has vulnerable versions of.
# Remove a line once Caddy requires at least that; scripts/scan-image.sh tells.
RUN cd /src/caddy && go get golang.org/x/net@v0.64.0 github.com/klauspost/compress@v1.20.2 && go mod tidy
RUN xcaddy build v${CADDY_VERSION} \
    --with github.com/caddyserver/caddy/v2=/src/caddy \
    --with github.com/caddy-dns/cloudflare@v0.2.4 \
    --with github.com/caddy-dns/route53@v1.6.3 \
    --with github.com/caddy-dns/hetzner/v2@v2.0.1 \
    --with github.com/caddy-dns/desec@v1.1.0 \
    --with github.com/caddy-dns/gandi@v1.2.1 \
    --with github.com/caddy-dns/namecheap@v1.0.0

FROM caddy:2.11-alpine
# Alpine's security fixes since that image was built.
RUN apk upgrade --no-cache
COPY --from=build /usr/bin/caddy /usr/bin/caddy
LABEL org.opencontainers.image.source=https://github.com/MeghVyas3132/Zyphron-OSS \
      org.opencontainers.image.description="Caddy with DNS provider modules, for Zyphron" \
      org.opencontainers.image.licenses=Apache-2.0
