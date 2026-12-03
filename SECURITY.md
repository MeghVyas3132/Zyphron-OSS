# Security Policy

## Reporting a vulnerability

Please **do not open a public issue** for security problems. Report them
privately through GitHub's
[private vulnerability reporting](https://github.com/MeghVyas3132/Zyphron-OSS/security/advisories/new).

You will get an acknowledgement within 72 hours and a status update within
7 days. Fixes are released as soon as they are ready, with credit to the
reporter unless they prefer otherwise.

## Supported versions

Zyphron is being rewritten in Go and has no stable release yet. Once releases
exist, the latest minor release receives security fixes.

## Design notes

The [architecture](docs/ARCHITECTURE.md#4-security-model) describes the security
model: only the node agent can reach Docker, tokens are stored hashed, secrets
are encrypted at rest, and nothing phones home.
