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
make check            # what CI's lint and security jobs run (Docker, Node, golangci-lint)
```

## Pull requests
- Tests first: new behaviour comes with a test that failed before the change.
- Keep PRs focused; update docs in the same PR when behaviour changes.
- Start the title with the kind of change: `feat`, `fix`, `docs`, `test`,
  `refactor`, `perf`, `build`, `ci`, `chore` or `revert`, with an optional part,
  such as `fix(agent): count one OOM kill once`.
- The `ci` check must be green. Each job's summary page says what failed and how
  to run it yourself; [DEVELOPMENT.md](docs/DEVELOPMENT.md#ci) says what each does.

## Code of conduct
This project follows the [CNCF Code of Conduct](CODE_OF_CONDUCT.md).
