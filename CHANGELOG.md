# Changelog

All notable changes to Symmetry are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project intends to
adopt [Semantic Versioning](https://semver.org/spec/v2.0.0.html) with the first tagged
release.

## [Unreleased]

### Added — Symmetry v2 baseline

The first public release publishes the v2 baseline delivered by goals `0011`–`0018` as version
`0.2.0` (tag `v0.2.0`), after the owner's live Entra ID acceptance (`0019`). "v2" names the
architecture generation; releases then default to patch bumps (`0.2.1`, `0.2.2`, ...).

- **Team-native control plane**: PostgreSQL 18 schema for workrooms, tasks, runs,
  leases, GDD intents, harness bundles, session archive and Dreaming claims; Phoenix
  Channels carry wake hints only.
- **Zero-secret Microsoft Entra ID auth**: server-bound browser PKCE login transaction,
  daemon Device Code Flow enrollment, four credential classes (`user_session`,
  `instance_token`, `run_token`, `recall_mcp_token`), use-time revocation and bounded
  group revalidation.
- **Solid 2.0 portal**: Workroom, Board, Sessions/Dreaming and Fleet Console surfaces,
  fine-grained Channel deltas, idempotent commands, sanitized untrusted Markdown and a
  built static shell served by the release.
- **Workrooms and collaboration**: scoped threads, server-derived attribution,
  epoch-bounded agent hops, physical `(instance_id, worktree_id)` writer locks, human
  relay, snapshot relay, and same-worktree agent switching with `WaitStopped` proof.
- **Session archive, recall and Dreaming**: pre-emission scrubbing with quarantine and
  rotation, immutable turn ingestion, PostgreSQL 18 FTS + GIN indexes, bounded recall
  MCP tools, and attributed Team Dreaming proposals with per-attempt spend reservations.
- **Harness sync and supervision**: honest runtime capability matrices, managed bundle
  projection without overwriting user files, explicit approval for executable skills and
  stdio MCP definitions, Windows Job Objects / POSIX process groups.
- **GDD autonomous pipeline and PR review automation**: immutable commit-OID subject
  binding, pause/take-over reconciliation, native `git`/`gh`/`az` publication with live
  PR head readback, and externally isolated PR review automation.
- **Wire contracts**: canonical JSON Schema Draft 7 in `contracts/v2/`, a strict raw-JSON
  scanner, and shared Elixir/Go/TypeScript validation with a positive/negative fixture
  corpus.
- **Release engineering**: `symmetryd version` with `-ldflags` build injection;
  tag-driven `.github/workflows/release.yml` producing `linux/amd64`, `darwin/arm64` and
  `windows/amd64` archives plus `SHA256SUMS`; GHCR images
  `ghcr.io/wxxb789/symmetry-control` and `ghcr.io/wxxb789/symmetryd`; CI gates for both
  Dockerfiles and a PostgreSQL 18 full-stack release smoke.
- **Operator documentation**: `CHANGELOG.md`, `.env.production.example`, a v2 deployment
  runbook, a `symmetryd` onboarding runbook, and refreshed `README.md` /
  `README_zh-cn.md`.

### Changed

- `/api/v2/*` and `contracts/v2/` are the only supported wire surface; `/api/v1/*`
  answers `410 protocol_retired` before body parsing.
- External effects run on the instance through native `git`, `gh` and `az` instead of a
  server-side VCS mutation broker.
- The control plane serves the prebuilt Solid 2.0 portal from the release; the Vite
  development server is only a local development tool.
- Production deployment documents `compose.production.yaml` with a deployment-provided
  PostgreSQL 18 database, Nginx TLS edge, Entra App Registration and ordered Cloak key
  ring.

### Removed

- The v1 wire protocol and its shared static operator/enrollment tokens.
- The React 19 + Effect-TS frontend and coarse whole-view invalidation refetches.
- Exact executable SHA-256 promotion gates as a harness trust mechanism.
- The dual-UID Linux containment stack and custom VCS mutation broker.
- The custom `subject.go` tree-digest ceremony for GDD subject binding.

### Security

- Production startup fails closed on a present `SYMMETRY_DEV_AUTH_BYPASS`, blank Entra
  IDs, a non-HTTPS public origin (except explicit loopback development), a missing Cloak
  primary key id, or a malformed Cloak key ring.
- The pre-emission scrubber withholds unresolved chunks and quarantines affected turns
  instead of leaking content.
- Release workflow permissions are limited to `contents: write` and `packages: write`
  using the standard `GITHUB_TOKEN`; no long-lived static secrets are required.

[Unreleased]: https://github.com/wxxb789/symmetry/commits/main
