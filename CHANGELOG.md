# Changelog

All notable changes to Symmetry are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project intends to
adopt [Semantic Versioning](https://semver.org/spec/v2.0.0.html) with the first tagged
release.

## [Unreleased]

### Added — Kubernetes readiness primitives and the cloud-agnostic Helm chart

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
- New cloud-agnostic chart `deploy/helm/symmetry/` (version `0.2.0`, Kubernetes `>=1.29`): external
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
- Goal `0023` is archived after its Stage 3 review: the fresh-install hook deadlock and the
  EKS/ACK/GKE, security-context, and HPA findings above are fixed on the same branch.

### Added — Traefik v3 default edge and layered Compose

- `compose.production.yaml` now runs the pinned `traefik:v3.8.2` edge instead of Nginx.
  `SYMMETRY_TLS_MODE` selects `custom-cert` (default, operator files), `acme-http`,
  `acme-dns` or `tailscale`; Compose `configs` render the mode's static configuration (including
  `SYMMETRY_TRAEFIK_TRUSTED_IPS`, `SYMMETRY_TRAEFIK_ACME_EMAIL`, and
  `SYMMETRY_TRAEFIK_DNS_PROVIDER`), the Host-pinned routers, and the TLS store while
  `docker/traefik/dynamic/policy.yaml` stays the single home for middlewares, headers, CSP, and
  TLS options.
- Edge parity with the retired Nginx configuration: TLS 1.2/1.3 only with `sniStrict: true` on
  `tls.options.default` (unknown/missing SNI rejected during handshake), unknown `Host` rejected
  with `404` on both `:80` and `:443`, permanent HTTP→HTTPS redirect for `PHX_HOST` that still
  answers `/.well-known/acme-challenge/`, all five security headers on every proxied response, no
  body-rewriting middleware (the smoke forwards a 64 KiB webhook body byte for byte) so GitHub
  HMAC-SHA256 verification sees the raw bytes, WebSocket `/socket` upgrades, and
  `X-Forwarded-Proto: https` asserted by Traefik itself so Azure DevOps ingress works with
  `SYMMETRY_WEBHOOK_TRUSTED_PROXIES`. `forwardedHeaders.insecure` is never enabled; trusted
  upstream CIDRs stay empty unless `SYMMETRY_TRAEFIK_TRUSTED_IPS` is set.
- `compose.byo-proxy.yaml` is the BYO opt-out: it never starts Traefik and publishes `control`
  on `127.0.0.1:${SYMMETRY_BIND_PORT}` for Caddy, Nginx, Cloudflare Tunnel or Envoy. The
  runbook documents the full reverse-proxy contract with reference snippets, including solo
  mode behind a host-level proxy.
- `docker/edge-nginx.conf` is deleted; the BYO reference snippets live in the deployment
  runbook.
- New harness coverage: `containers.traefik-gateway` audits every mode file, the shared policy
  and the Compose rendering; `containers.traefik-compose` resolves the four TLS modes plus the
  bundled-PG and BYO overlays; `containers.traefik-tls-modes` boots all four modes in
  `traefik:v3.8.2` with the rendered TLS store and routers and proves each one attempts
  `PHX_HOST` issuance (unreachable ACME CA, absent tailnet socket), and that a world-readable
  `acme.json` is refused; `containers.traefik-edge` runs the real stack in `custom-cert` mode
  (TLS 1.2/1.3, `301`/`308` redirects, five security headers with the hash list from
  `frontend/index.html`, assets, `410 protocol_retired`, a real `101` WebSocket handshake, webhook
  trust both ways, unknown Host/SNI); `containers.byo-proxy` proves the overlay starts no Traefik
  and enforces the trusted-proxy contract. The `release` audit now fails when the edge CSP
  inline-script hash drifts from `frontend/index.html`.

### Fixed — Traefik v3 tailnet issuance and edge verification

- `tailscale` mode could never obtain a certificate: Traefik's tailnet provider discovers domains
  only from a router whose `tls.certResolver` names its resolver, so `routers-tailscale` sets
  `certResolver: symmetry` and the mode renders no TLS store (`defaultGeneratedCert` is ACME-only
  and would make every handshake fall back to the internal certificate).
- The stage-1 probe hid that bug by skipping the real store and router configs; it now mounts the
  rendered files and fails unless the provider logs `Unable to fetch certificate for domain
  "PHX_HOST"` and the ACME modes log `Unable to obtain ACME certificate for domain`.
- The host daemon socket is mounted read-only through `SYMMETRY_TAILSCALE_SOCKET_DIR` (placeholder
  default so other modes never fail) instead of a `TS_AUTHKEY` that did nothing inside the
  Traefik container; the runbook documents host enrollment and `tailscale cert`.
- `SYMMETRY_BACKEND_SUBNET` pins the internal `backend` network (default `172.30.0.0/24`) and
  `.env.production.example` points `SYMMETRY_WEBHOOK_TRUSTED_PROXIES` at it, so Azure DevOps
  ingress survives `down`/`up`. The runbook states that a host BYO proxy appears as the Compose
  bridge gateway, never `127.0.0.1`, and shows how to read it.
- `containers.traefik-edge` replaces the vacuous `/socket` 403 with a live-credential `101`
  handshake (the same credential without `Upgrade`/`Connection` fails with `400`), asserts the
  exact inline-script hash on the wire and the `301` GET redirect, and the Cloudflare Tunnel
  snippet no longer points at the cloudflared container's own loopback.

### Added — multi-mode Docker packaging and `symmetry-solo`

- `docker/solo.Dockerfile` builds `ghcr.io/wxxb789/symmetry-solo`: real PostgreSQL 18 plus the
  production control release in one container behind one `/var/lib/symmetry` volume, with a Go
  PID 1 supervisor (idempotent cluster init, migrations before serving, ordered SIGTERM shutdown,
  fail-closed child crashes) and a healthcheck covering PostgreSQL and `/healthz`.
- `compose.solo.yaml` with `.env.solo.example`, plus the `compose.bundled.yaml` overlay, document
  the solo, bundled-PostgreSQL 18 and external-PostgreSQL 18 deployment modes; the deployment
  runbook compares all three.
- The release workflow publishes `ghcr.io/wxxb789/symmetry-solo`, and CI builds the image and runs
  the zero-human lifecycle smoke: cold boot, `/healthz` version from `control/mix.exs`, portal
  assets, `410 protocol_retired`, Entra auth config, loopback-only PostgreSQL, durable data across
  `docker stop`/`start`/recreate, and non-zero exits when either managed child dies.

### Fixed — `symmetry-solo` shutdown and first-boot durability

- The solo release starts with `RELEASE_DISTRIBUTION=none`: nothing listens on `4369`, the node
  cookie cannot open a remote shell, no reparented `epmd` daemon delays shutdown, and graceful
  stops log a stable `solo: shutdown complete` line before exiting 0 within Docker's default
  stop grace period.
- `initdb` now runs in a staging directory that is renamed into place only after success, so an
  interrupted first boot discards the partial cluster instead of leaving a `PG_VERSION`-bearing
  volume that later boots would adopt.
- `SIGTERM`/`SIGINT` during migrations stops the migration child first and then PostgreSQL in
  dependency order; managed children run in their own process group, and a child that has to be
  killed makes the container exit non-zero.
- `compose.solo.yaml` sets `stop_grace_period: 60s` for the ordered shutdown.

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

[Unreleased]: https://github.com/wxxb789/symmetry/compare/v0.2.0...HEAD
[0.2.0]: https://github.com/wxxb789/symmetry/releases/tag/v0.2.0
