# Zyphron's Caddy: stock Caddy plus the DNS provider modules for wildcard
# certificates by the ACME DNS-01 challenge. Every module is pinned; a module
# whose repository has had no release in 18 months is left out (digitalocean,
# porkbun, ovh as of 2026-12). The list matches internal/proxy/dns.go.
ARG CADDY_VERSION=2.11.9

FROM caddy:2.11-builder-alpine AS build
ARG CADDY_VERSION
RUN xcaddy build v${CADDY_VERSION} \
    --with github.com/caddy-dns/cloudflare@v0.2.4 \
    --with github.com/caddy-dns/route53@v1.6.3 \
    --with github.com/caddy-dns/hetzner/v2@v2.0.1 \
    --with github.com/caddy-dns/desec@v1.1.0 \
    --with github.com/caddy-dns/gandi@v1.2.1 \
    --with github.com/caddy-dns/namecheap@v1.0.0

FROM caddy:2.11-alpine
COPY --from=build /usr/bin/caddy /usr/bin/caddy
LABEL org.opencontainers.image.source=https://github.com/MeghVyas3132/Zyphron-OSS \
      org.opencontainers.image.description="Caddy with DNS provider modules, for Zyphron" \
      org.opencontainers.image.licenses=Apache-2.0
