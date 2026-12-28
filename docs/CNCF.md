# Zyphron and the CNCF

Research notes, 2026-12-04. Check the live sources before acting on any of this.

## Two different things

1. **The CNCF Landscape** (landscape.cncf.io) is a map of cloud-native tools. Any
   open-source project can be listed by a pull request to `landscape.yml` in
   `cncf/landscape` (alphabetical entry, SVG logo in `hosted_logos`), submitted
   by an owner or maintainer. Being listed is **not** joining the CNCF.
2. **A CNCF project** (Sandbox → Incubating → Graduated) is owned by the
   foundation. Entry is through the **Sandbox**: an issue form in `cncf/sandbox`,
   then a vote by the Technical Oversight Committee (TOC), then a signed
   contribution agreement that transfers the trademark and project assets.

## Sandbox requirements we know

| Requirement | Zyphron today |
|---|---|
| Apache-2.0 (or CNCF-allowlisted) licence before applying; no "will convert later" | ✅ Apache-2.0 since 2026-12-04 |
| Dependencies compatible with the CNCF IP policy | to check: Garage (AGPL) is run as a separate container, not linked; verify that is acceptable or keep it optional |
| A `MAINTAINERS` file with Name, GitHub ID and Company/Organization | ❌ to add |
| A reusable project, not a reference architecture or implementation | ✅ |
| Fits the cloud-native landscape | partly: Zyphron targets Docker hosts, not Kubernetes; it builds on CNCF projects (OpenTelemetry, Prometheus, Jaeger, zot, containerd via Docker) |
| Code of conduct (CNCF's), security policy, contributing guide | ❌ to add |

Reported by other projects but **not verified** in official docs: the TOC reviews
applications about every two months, first in first out; applications from very
young repositories (under ~6 months) get closed; applications have been postponed
for a single-company maintainer base, no adopters and early maturity.

## Honest assessment

- **Landscape listing: realistic** now that the Go version has a first release (v0.2.0).
  Zyphron fits the PaaS / application platform area next to other self-hosted
  platforms.
- **Sandbox: possible later, not now.** The TOC looks for real adopters, more
  than one maintainer (ideally from different organizations) and a working
  release. A single-maintainer project in a rewrite would very likely be
  postponed. Applying early and being postponed costs months.

## Path

1. **Now** (Phase 0): Apache-2.0 ✅, `MAINTAINERS`, `CODE_OF_CONDUCT.md` (CNCF's),
   `SECURITY.md`, `CONTRIBUTING.md`, DCO sign-off on commits, a public roadmap ✅.
2. **First release** (end of Phase 1–2): signed releases, docs site, install
   guide → open the CNCF Landscape PR.
3. **Adoption**: real installs beyond the reference server, issues and PRs from
   other people, at least one co-maintainer from another organization; an
   `ADOPTERS.md`; an OpenSSF Scorecard and Best Practices badge.
4. **Sandbox application** when the repo is mature (well past six months of
   public development), has adopters, and has more than one maintainer.

## Sources
- [cncf/sandbox: applications](https://github.com/cncf/sandbox)
- [CNCF project lifecycle and process](https://contribute.cncf.io/projects/lifecycle/)
- [Submitting a project](https://contribute.cncf.io/projects/submit-project/)
- [cncf/landscape](https://github.com/cncf/landscape)
- [Updating project information](https://contribute.cncf.io/projects/update)
