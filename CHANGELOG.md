# Changelog

All notable changes to Symmetry are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project intends to
adopt [Semantic Versioning](https://semver.org/spec/v2.0.0.html) with the first tagged
release.

## [Unreleased]

No unreleased changes yet.

## [0.3.0] - 2026-12-17

### Added — TypeSpec Protocol Seam, Draft 2020-12 & Zero-JS Tooling (Goal `0024`, `#412`, `#414`)

- Declared all 99 HTTP routes, 3 Phoenix channel namespaces, primitives, shared models, and the
  closed wire-error catalog in `contracts/spec/*.tsp`, with `contracts/scripts/generate.ts`
  (`--check` drift gate) compiling OpenAPI 3.1, JSON Schema Draft 2020-12 schemas,
  `protocol-manifest.json`, `errors.json`, `openapi.d.ts`, zero-`eval` compile-time Valibot
  validators for the browser SPA, and Go wire bindings (`types.gen.go`).
- Cut over all three runtimes to Draft 2020-12 with explicit format assertions: Elixir (`jsv`
  precompiled at compile time, removing `ex_json_schema` and the `rewrite_codepoint_lengths`
  workaround), Go (`santhosh-tekuri/jsonschema/v6` embedded singleton), and TypeScript/SPA
  (`@symmetry/contracts/browser` zero-`eval` Valibot validators; `ajv` + `ajv-formats` remain
  dev/CI parity-only). Enforced the `X-Symmetry-Protocol-Version` / `protocol_version` (`2.0.0`)
  handshake across HTTP and channels, and proved 3-runtime fixture parity across all 350 shared
  fixtures.
- Canonicalized `claude_code` across PostgreSQL and SQLite with idempotent data migrations
  (preserving collector cursor/outbox continuity and archived turn/incarnation references) and
  retired hand-authored `contracts/v2/`.
- Converted residual JavaScript tooling scripts to strict TypeScript on Bun/pnpm and added the
  `hygiene.no-javascript` gate forbidding tracked `.js`/`.mjs`/`.cjs` files and `npm`/`npx`
  invocations in scripts, workflows, and tooling.

### Added — Control Plane Deepening: Protocol/WireErrors, Typed Schemas, Fence & WriterLock (Goals `0025`–`0026`, `#416`, `#418`)

- Routed HTTP controllers and channels through compile-time `Protocol` and `WireErrors`
  adapters with closed per-operation response DTOs, structured `context.field_errors`, and
  test-mode schema assertions against the compiled OpenAPI/JSON Schema manifest.
- Added typed Ecto schemas for tasks, workrooms, runs, execution requests, leases, and
  worktree claims; converged task creation on `Tasks.create!/2` and stage settlement on
  `Gdd.Intents.record_receipt/3` with cycle-free `Gdd.Advance` / `ReceiptValidation`.
- Consolidated the 6-tuple run fence into `Execution.Fence` (`:mutate` `FOR UPDATE` chain and
  `:stream_verify` `FOR KEY SHARE` inside read-write snapshots with mandatory `runtime_epoch`
  and in-lock lease-token re-verification) covering Runs, Workrooms, Approvals, GDD freeze/admit,
  and command acknowledgments.
- Made `Worktrees.WriterLock` the sole reader/mutator of `worktree_claims` with stop-proof
  receipt binding, routed all workroom mutations through `Workrooms.Command.run/7`, and
  isolated PubSub publication behind `Workrooms.Notify` on dedicated `workroom:events:<id>`
  topics to close join/event gaps and duplicate delivery.

### Added — Daemon Deepening: Transport/PHX, Adapter Registry, RecordDecoder & Resident `symmetryd serve` (Goals `0027`–`0030`, `#413`, `#415`, `#417`, `#419`, `#420`)

- Consolidated Control HTTP traffic and wire validation into `internal/control` (pre-emission
  content scrubbing, ambiguous `2xx`/`425` reconciliation, auth-denial preservation), isolated
  Phoenix V2 WebSocket framing/auth/heartbeat/backoff in `internal/phx`, unified OS locks in
  `internal/oslock`, and standardized SQLite WAL hygiene (`PRAGMA synchronous=FULL`,
  `journal_mode=WAL`, `busy_timeout=5000`, `foreign_keys=ON`, `_txlock=immediate`).
- Unified coding-agent adapters behind `internal/harness` (`Adapter`/`Spec` registry, shared
  `internal/tomlsubset`, adapter-owned discovery/capabilities/invocation/stream parsing) and
  centralized supervised process execution in `internal/supervise.Run` (unified environment
  policy, EOF-first stdin close, bounded live workroom emitter with contiguous `chunk_seq`,
  stop proof, and durable stop receipts).
- Introduced the pure record-scoped `RecordDecoder` / `DeferredDecoderSession` seam and
  engine-owned `Defer`/`Flush` queue and `SnapshotSource` row ledger; added fallible scrubbing
  with durable plaintext-free quarantine receipts persisted atomically in SQLite and serialized
  replay delivery; co-located all harness decoders under `internal/harness/adapters/<kind>`.
- Introduced resident single-owner `symmetryd serve` owning the unified `state.db` (absorbing
  legacy `collector.db` in a single fail-closed migration transaction), sync/collector loops,
  in-memory team-secret scrubbing boundary (including child launch stdout/stderr streaming), and
  owner-only local IPC (`0600` Unix socket in a `0700` runtime directory; Windows Named Pipe
  with `FILE_FLAG_FIRST_PIPE_INSTANCE`, `PIPE_REJECT_REMOTE_CLIENTS`, user-SID DACL, and peer
  PID/SID verification). Runtime subcommands run as fail-closed thin IPC clients; removed
  cross-process file lock namespaces and file-based scrub custody.

### Added — First-Class GitHub Copilot CLI (`copilot`) Adapter & Collector (Goal `0031`, `#421`)

- Added the native `copilot` harness adapter in `daemon/internal/harness/adapters/copilot`
  supporting bounded version/flag probing, ACP over stdio and headless JSONL execution with
  read-only tool policy, per-run MCP/skills projection without mutating `~/.copilot`, and
  session-state `events.jsonl` transcript decoding with deferred-chunk flushing, model-change
  boundaries, and opaque continuation hashes.
- Activated `copilot` across Control admission and the Solid 2.0 portal (board task creation,
  sessions harness filter, and workroom agent-switch dialog).

### Added — Harness Quality Guards (`#422`)

- Added `hygiene.loc` (`.harness/checks/loc.ts`) enforcing `<= 1,000` LOC on maintained
  hand-written source, workflow, Compose, and Docker files, and extended `.harness/checks/lockfile.ts`
  to catch corporate `ms-feed` lockfile registries.

### Fixed — Frontend Browser Test Synchronization (`#423`)

- Fixed a CI flake in `frontend/src/shell/shell-auth-presence.browser.test.tsx` where closing
  the `LeftRail` account popover (`240ms` spring exit transition) followed by an `80ms` settle
  left its closing `Sign out` span mounted when `CommandPalette` opened. Synchronized on real
  popover/dialog unmount state (`waitFor` + `within(dialog)`).

### Changed — Dependencies (`#396`–`#401`, `#403`)

- Bumped `@solidjs/web` (`2.0.5`), `@types/phoenix` (`1.6.8`), `valibot` (`1.6.0`), `shiki`
  (`4.6.1`), `phoenix_ecto` (`4.7.1`), `golang.org/x/sys` (`0.51.0`), and `modernc.org/libc`
  (`1.83.1`).

## [0.2.1] - 2026-12-13

### Added — Cloud PostgreSQL 18 authentication and TLS hardening (Goal `0020`, `#405`, `#406`)

- `control` resolves either `DATABASE_URL` or split `PG*` (`PGHOST`, `PGPORT`, `PGDATABASE`,
  `PGUSER`, `PGPASSWORD`, `PGSSLMODE`, `PGSSLROOTCERT`) with fail-closed production TLS
  modes (`require`, `verify-ca`, `verify-full`, `prefer`), PEM/DER certificate validation,
  SNI handling for DNS hosts vs. IP SAN verification, and contradiction checks.
- Added per-connection dynamic credential refresh through a DBConnection `configure` hook
  (`SYMMETRY_DB_AUTH_PROVIDER`) supporting Azure Managed/Workload Identity, AWS RDS IAM
  SigV4, GCP metadata, `token_file`, and HTTP providers with node-scoped miss serialization,
  `Req`-backed HTTP transport (`redirect: false`, `retry: false`), and secret-free
  diagnostics.
- Added TLS-enabled PostgreSQL 18 container verification (`containers.postgres-tls`) and
  loopback `SSLRequest` tests covering TLS modes, certificate validation, and migrations.

### Added — Multi-mode Docker packaging and `symmetry-solo` (Goal `0021`, `#407`)

- `docker/solo.Dockerfile` builds `ghcr.io/wxxb789/symmetry-solo`: real PostgreSQL 18 plus the
  production control release in one container behind one `/var/lib/symmetry` volume, with a Go
  PID 1 supervisor (atomic `initdb` staging, migrations before serving, ordered `SIGTERM`
  shutdown with `RELEASE_DISTRIBUTION=none`, fail-closed child crashes) and a healthcheck
  covering PostgreSQL and `/healthz`.
- `compose.solo.yaml` (with `stop_grace_period: 60s` and `.env.solo.example`) plus the
  `compose.bundled.yaml` overlay document the solo, bundled-PostgreSQL 18, and
  external-PostgreSQL 18 deployment modes; `docs/runbooks/deployment.md` compares all three.
- The release workflow publishes `ghcr.io/wxxb789/symmetry-solo`, and CI runs the zero-human
  lifecycle smoke (`containers.solo-lifecycle`): cold boot, `/healthz` version from
  `control/mix.exs`, portal assets, `410 protocol_retired`, Entra auth config, loopback-only
  PostgreSQL, durable data across stop/start/recreate, and non-zero exits on child death.

### Added — Traefik v3.8.2 default gateway and layered Compose (Goal `0022`, `#408`)

- `compose.production.yaml` runs the pinned `traefik:v3.8.2` edge instead of Nginx.
  `SYMMETRY_TLS_MODE` selects `custom-cert` (default), `acme-http`, `acme-dns`, or
  `tailscale`; Compose `configs` render mode-specific static configs, Host-pinned routers
  (with `certResolver: symmetry` and read-only host socket mount via
  `SYMMETRY_TAILSCALE_SOCKET_DIR` for `tailscale`), and TLS stores while
  `docker/traefik/dynamic/policy.yaml` owns middlewares, security headers, CSP, and TLS
  options.
- Preserved edge parity: TLS 1.2/1.3 with `sniStrict: true`, unknown `Host` rejected with
  `404`, permanent HTTP→HTTPS redirect preserving `/.well-known/acme-challenge/`, all five
  security headers with `frontend/index.html` inline-script CSP hash auditing, raw webhook
  body forwarding for GitHub HMAC-SHA256, WebSocket `/socket` upgrades, `X-Forwarded-Proto:
  https` for Azure DevOps ingress with pinned `SYMMETRY_BACKEND_SUBNET`
  (`172.30.0.0/24`), and `forwardedHeaders.insecure` never enabled.
- Added `compose.byo-proxy.yaml` BYO opt-out publishing `control` on
  `127.0.0.1:${SYMMETRY_BIND_PORT}` for Caddy, Nginx, Cloudflare Tunnel, or Envoy, removed
  `docker/edge-nginx.conf`, and added harness coverage (`containers.traefik-gateway`,
  `containers.traefik-compose`, `containers.traefik-tls-modes`, `containers.traefik-edge`,
  `containers.byo-proxy`).

### Added — Kubernetes readiness primitives and cloud-agnostic Helm chart (Goal `0023`, `#409`)

- `control` splits Kubernetes probes without changing existing monitors: `GET /healthz` still
  answers `{"status":"ok","version":"..."}`, `GET /healthz/live` reports process liveness without
  touching PostgreSQL, and `GET /healthz/ready` runs a 2-second `SELECT 1` and fails closed with
  `503 {"status":"unavailable","version":"..."}` when the database is unreachable.
- `DNS_CLUSTER_QUERY` wires `DNSCluster` into `SymmetryControl.Application`. Unset or blank keeps
  `:ignore` and starts no child; `compose.production.yaml` defaults `RELEASE_DISTRIBUTION=none`
  (override it for multi-replica Compose) and the solo image pins the same, so single-node boots
  open no epmd. A set value is trimmed into the DNS query. Bandit binds `{0, 0, 0, 0}` so kubelet
  probes and Service traffic reach every pod, and Oban pins the explicit `Oban.Peers.Database`
  peer (database election, no Erlang distribution required).
- New cloud-agnostic chart `deploy/helm/symmetry/` (version `0.2.1`, Kubernetes `>=1.29`): external
  Secrets only (`secrets.existingSecret` and per-key references), Goal `0020`'s exact
  `PG*`/`SYMMETRY_DB_*` database contract, non-root `65532:65532` security contexts, `/healthz/live`
  and `/healthz/ready` probes, a pre-install/pre-upgrade migration Job that inherits the
  Deployment's env, ServiceAccount, labels, volumes and native sidecars, opt-in `DNSCluster`
  headless Service with Downward-API `RELEASE_NODE` and Secret-backed `RELEASE_COOKIE`, standard
  `networking.k8s.io/v1` Ingress, and optional `policy/v1` PDB / `autoscaling/v2` HPA. A strict
  `values.schema.json` rejects inline credentials, non-65532 UIDs, and non-`Always` sidecars.
- `examples/values-aks.yaml`, `values-eks.yaml`, `values-gke.yaml`, `values-ack.yaml` and
  `values-traefik-cluster.yaml` cover Workload Identity, IRSA, Cloud SQL Auth Proxy, RRSA, and a
  three-replica Traefik v3 cluster, with rejected invalid fixtures for schema negative tests.
- The migration `ServiceAccount` is itself a `pre-install,pre-upgrade` hook (weight `-10`,
  recreated by Helm's `before-hook-creation` policy) so a fresh `helm install` no longer waits on
  a nonexistent account; the migration Job (weight `-5`) and the Deployment share it.
- `values.schema.json` now requires every pinned security-context key (a `null` cannot bypass the
  non-root contract) and `resources.requests.cpu` whenever the CPU HPA is enabled. The EKS overlay
  uses `authProvider: token_file` with an IRSA `aws rds generate-db-auth-token` native sidecar
  (Goal `0020`'s `aws` provider needs static credentials, which IRSA does not inject); the ACK
  overlay uses `pod-identity.alibabacloud.com/role-name`, the injection label, and the
  `sts.aliyuncs.com` token audience; the GKE overlay selects its Ingress with
  `kubernetes.io/ingress.class: gce`; the Cloud SQL Auth Proxy and RDS token sidecars carry
  `startupProbe`s so dependent containers wait for them.
- New `release.helm` check lints, renders, and policy-audits every fixture (standard API versions
  only, Job/Deployment parity, probes, security contexts, clustering polarity, Ingress, cloud
  identity) with `Bun.YAML.parse`; CI's `release` job installs Helm 3.22.2 through SHA-pinned
  `azure/setup-helm`. `DNS_CLUSTER_QUERY` joins the production/solo env templates and the Compose
  forwarding audit, and `docs/runbooks/kubernetes.md` documents AKS, EKS, GKE, ACK, external
  Secrets, clustering, and Traefik/BYO Ingress.

### Changed — Stitch UI visual and UX fidelity (`#410`)

- Restored Stitch visual system and layout rhythm across the Solid 2.0 portal: bound
  `@ui-sdk/solid` segmented control indicator variables, restored the compact Left Rail footer,
  account popover, and active sapphire cues, removed opaque canvas overrides, and added
  `SelectPopover` with full ARIA listbox semantics and keyboard navigation.
- Refined Workroom header/composer pills, telemetry ribbon (writer lock, branch, OID), live
  human author/driver display-name resolution, active-only `.tool-shimmer`, collapsible tool
  trace controls, tabular code line-number gutters, and collapsible Inspector Diff cards with
  28px virtualized row parity.
- Compacted Sessions filters into a 32px popover strip with `profileLabel` harness formatting,
  de-cluttered Dreaming Memory cards and Transcript Reader turns, restored the two-section
  Instances table with expandable row diagnostics, replaced native Board selects with
  `SelectPopover`, and removed the redundant Inbox KPI grid.

## [0.2.0] - 2026-12-12

### Added — Symmetry v2 baseline

The first public release publishes the v2 baseline delivered by goals `0011`–`0018` as version
`0.2.0` (tag `v0.2.0`). The owner accepted the release (`0019`) on the zero-human automated
verification suite — Layer 1 suites plus the Layer 2 full-stack container E2E (J1–J6) and CI
browser tests — not on a manual live Microsoft Entra tenant click-through. "v2" names the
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
- **Zero-human full-stack E2E**: `bun run e2e/run.ts` — the `containers` CI group — boots
  the production control and daemon images in an isolated Compose network with an ephemeral
  Entra-compatible identity provider and runs J1–J6: browser PKCE sign-in and group policy,
  daemon device-code enrollment and live Fleet Presence, Workroom turn/approval/scrubbing/diff
  projection, two-browser driver handoff through `take_driver`, virtualized timeline with live
  redaction, and logout/group-revalidation/revocation (`#391`, `#392`).
- **Bun + TypeScript harness**: `.harness/check.ts` is the single gate in strict TypeScript on
  Bun 1.4.5, with per-group CI parity, `--list`/`--json`, CWD-independent self-tests, and
  SHA-pinned action enforcement. The release smoke also runs on Bun + TypeScript with
  non-vacuous assertions and cleaned lockfiles (`#390`, `#393`).
- **CI browser tests**: the `frontend` group runs Playwright Chromium and the vitest browser
  suite on every pull request (`#392`).
- **Live Entra smoke helper**: `scripts/release/live-entra-smoke.ts` (strict TypeScript on Bun)
  automates `.env.production` preflight, health and auth-config checks, the two owner clicks,
  and cleanup. It is an optional diagnostic, not a release gate, and never cuts or pushes a tag
  (`#392`).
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

### Fixed

- `symmetryd` agent switching decodes the stock `ccc` JSON report (`state`, `conversion`,
  `installation`, `verification.load`, `target_session.session_id`); the legacy flat report
  remains supported as a fallback. `no-transferable-conversation` is classified from either
  shape, and a failed process or a report missing `target_session.session_id` never publishes
  a seeded target session (`#383`).

### Security

- Production startup fails closed on a present `SYMMETRY_DEV_AUTH_BYPASS`, blank Entra
  IDs, a non-HTTPS public origin (except explicit loopback development), a missing Cloak
  primary key id, or a malformed Cloak key ring.
- The pre-emission scrubber withholds unresolved chunks and quarantines affected turns
  instead of leaking content.
- Release workflow permissions are limited to `contents: write` and `packages: write`
  using the standard `GITHUB_TOKEN`; no long-lived static secrets are required.

[Unreleased]: https://github.com/wxxb789/symmetry/compare/v0.3.0...HEAD
[0.3.0]: https://github.com/wxxb789/symmetry/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/wxxb789/symmetry/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/wxxb789/symmetry/releases/tag/v0.2.0
