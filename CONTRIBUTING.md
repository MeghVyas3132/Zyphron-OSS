# Contributing to Zyphron

Thanks for helping. Zyphron is being rewritten in Go; see the
[roadmap](docs/ROADMAP.md) and [progress](docs/PROGRESS.md) for where things stand.

## Before you start
- For anything bigger than a small fix, open an issue first so we can agree on
  the approach.
- Read the [architecture](docs/ARCHITECTURE.md) and the
  [design](docs/design/2026-12-04-zyphron-design.md).

## Developer Certificate of Origin
Every commit must be signed off (`git commit -s`), certifying the
[DCO](https://developercertificate.org/).

## Build and test
See [docs/DEVELOPMENT.md](docs/DEVELOPMENT.md). In short:

```bash
make build            # bin/zyphron
make test             # unit tests
make test-integration # needs a local Docker daemon
```

## Pull requests
- Tests first: new behaviour comes with a test that failed before the change.
- Keep PRs focused; update docs in the same PR when behaviour changes.
- CI must pass on amd64 and arm64.

## Code of conduct
This project follows the [CNCF Code of Conduct](CODE_OF_CONDUCT.md).
