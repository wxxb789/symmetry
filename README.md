<div align="center">

<img src="docs/assets/symmetry-banner.png" alt="Symmetry — durable, self-hosted agent orchestration and execution platform for engineering work, with native coding-agent adapters" width="100%">

# Symmetry

**A self-hosted control plane for running AI coding agents on real engineering work.**

[![CI](https://github.com/wxxb789/symmetry/actions/workflows/ci.yml/badge.svg)](https://github.com/wxxb789/symmetry/actions/workflows/ci.yml)
[![Status: v0.3.0 released](https://img.shields.io/badge/status-v0.3.0%20released-blue.svg)](#project-status)
[![License: MIT](https://img.shields.io/badge/license-MIT-yellow.svg)](LICENSE)
[![Elixir 1.20](https://img.shields.io/badge/Elixir-1.20-4B275F?logo=elixir&logoColor=white)](https://elixir-lang.org/)
[![Go 1.27](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![PostgreSQL 18](https://img.shields.io/badge/PostgreSQL-18-4169E1?logo=postgresql&logoColor=white)](https://www.postgresql.org/)

[English](README.md) | [简体中文](README_zh-cn.md)

</div>

---

Symmetry is a **team-native engineering control plane and collaborative workspace** for
AI coding agents. It pairs a self-hosted Elixir/Phoenix control plane with a lightweight
Go daemon on each engineer's machine, turning isolated coding-agent sessions into durable,
auditable, shared engineering work.

It is not another chat wrapper. Symmetry separates **orchestration policy** from
**machine-local execution**: the control plane owns auth, authorization, workrooms, run
fences and PostgreSQL state, while the daemon supervises installed coding-agent CLIs —
**Codex**, **Claude Code**, **GitHub Copilot CLI**, **OMP**, **Pi**, **OmO**, **OpenCode**,
**DSH** and **Antigravity** — through their native protocols instead of a
lowest-common-denominator dialect.

> **Project status:** Symmetry v2 (`0011`–`0031`) is merged and verified. Current release:
> **`0.3.0`** (tag `v0.3.0`) — adding the TypeSpec / OpenAPI 3.1 / JSON Schema Draft 2020-12
> protocol seam, deepened Control/Daemon seams (`Execution.Fence`, `Worktrees.Occupancy`,
> `internal/harness`, `internal/supervise`, `RecordDecoder`, resident `symmetryd serve` over
> owner-only local IPC), and first-class GitHub Copilot CLI support. Accepted under the
> zero-human automated verification policy; real Microsoft Entra tenant click-through
> remains a disclosed external-environment gap.

## Table of contents

- [Why Symmetry](#why-symmetry)
- [Architecture](#architecture)
- [Portal](#portal)
- [Authentication](#authentication)
- [Coding-agent supervision](#coding-agent-supervision)
- [External effects and automation](#external-effects-and-automation)
- [Tech stack](#tech-stack)
- [Getting started](#getting-started)
- [Configuration and protocol](#configuration-and-protocol)
- [Platform support](#platform-support)
- [Project status](#project-status)
- [Repository layout](#repository-layout)
- [Documentation](#documentation)
- [Contributing](#contributing)
- [License](#license)

## Why Symmetry

- **Durable execution, not a long-lived terminal.** Tasks, runs, leases, generations,
  fences and commands are persisted in PostgreSQL. A restarted control plane rebuilds
  coordination state; a restarted daemon reconciles instead of losing work.
- **Machine-local credentials stay local.** Repository credentials, agent binaries,
  workspace paths and environment allowlists live on the execution machine. Native
  `git`, `gh` and `az` authenticate where the work runs; the control plane never stores
  provider tokens.
- **One owner per run.** Every run mutation is authorized by runtime epoch, run,
  generation, claim and lease together, with a separate grace window for terminal
  transitions and command acknowledgements. A newer generation always wins.
- **Collaboration without copy-paste.** Workrooms carry scoped threads, human relay,
  same-worktree agent switching and snapshot relay, with a physical
  `(instance_id, worktree_id)` writer lock behind every driver seat.
- **Zero-secret Microsoft Entra ID.** Browser sign-in uses a server-bound PKCE
  transaction; daemon enrollment uses the Device Code Flow and redeems only a delegated
  v2 API token. No shared static operator or enrollment secrets.
- **Evidence-bound work.** Runs surface outcome, findings, artifacts and delivery state,
  while raw history stays available for debugging. A model may propose; deterministic
  policy accepts.

## Architecture

```mermaid
flowchart LR
    OP["Team<br/>Portal + Workrooms"] -->|"HTTP /api/v2<br/>Phoenix Channels"| CP["Control Plane<br/>Elixir / Phoenix / OTP"]
    CP -->|"authoritative state"| DB[("PostgreSQL 18<br/>tasks · runs · leases · archive")]
    CP <-->|"wake hints + HTTP transitions"| DM["symmetryd<br/>Go · Linux / Windows"]
    DM -->|"leases · fences · process tree"| H["Native Harness Adapters"]
    H --> CX["Codex"]
    H --> CL["Claude Code"]
    H --> PI["pi"]
    H --> OC["OpenCode"]
    H --- WS["Machine-local workspaces,<br/>repository + agent credentials"]
```

The repository is a small monorepo with two independently deployable services:

- **`control/`** — the Elixir/OTP/Phoenix **control plane**. It owns authentication,
  workrooms, tasks, GDD runs, run fences, session archive search, and Team Dreaming.
- **`daemon/`** — the Go **instance supervisor** (`symmetryd`). It enrolls the machine,
  persists outbox/recovery state in a single-writer SQLite WAL database, and supervises
  installed coding-agent CLIs without implementing an agent loop.
- **`contracts/`** — canonical **TypeSpec** (`contracts/spec/`), generating OpenAPI 3.1
  and **JSON Schema Draft 2020-12** shared by Elixir, Go and TypeScript after a strict raw-JSON scan.
- **`frontend/`** — the **Solid 2.0** portal, built with Vite 8 and staged into
  `control/priv/static/portal/` for the single release binary.
- **PostgreSQL 18** is the authoritative store for control state, run fences, archive
  search, and Dreaming claims.

The control plane never executes coding agents directly, and the daemon never owns
shared orchestration truth. The cross-language contract is documented in
[design decisions](docs/design/README.md) and
[architecture and auth](docs/design/architecture-and-auth.md).

## Portal

`/portal` serves the built **Solid 2.0** application:

- **Workroom** — scoped threads, live turn timeline, artifact side panel, human relay
  and driver handoff.
- **Board** — projects and tasks with explicit start, guide, pause, take-over and
  retry controls.
- **Sessions & Dreaming** — searchable team session archive, provenance recall, and
  attributed Team Dreaming proposals.
- **Fleet Console** — instances, harness bundles, drift and capability matrices.

The server owns authorization and transition policy; the SPA only renders server state.
Portal commands are idempotent, and untrusted Markdown is sanitized before rendering.

## Authentication

Symmetry v2 uses **zero-secret Microsoft Entra ID**:

- **Browser:** a server-bound login transaction with SPA authorization code + PKCE.
  The `id_token` becomes an `HttpOnly` session cookie; no token touches browser storage.
- **Daemon:** Device Code Flow redeeming a **delegated v2 API access token** whose
  scope includes `Instance.Enroll`. Browser ID tokens and daemon API tokens are never
  interchangeable.
- **Credentials:** `user_session`, `instance_token`, `run_token` and `recall_mcp_token`
  are re-checked at every HTTP, WebSocket, MCP and run use against expiry,
  `users.disabled_at IS NULL`, parent revocation, and bounded group revalidation.

The control plane refuses to start in production with a dev auth bypass, blank Entra
IDs, an insecure public origin, or an unspecified Cloak primary key id.

## Coding-agent supervision

The daemon supervises installed CLIs rather than implementing its own agent loop. Each
adapter probes the installed binary and advertises an honest runtime Capability Matrix;
unsupported controls fail closed. v2 retired exact binary SHA-256 promotion gates.

- Managed **Harness Bundle** sync projects Skills, Rules, MCPs and profiles into
  Symmetry-owned paths without overwriting user-managed files; executable skills and
  stdio MCP definitions require explicit approval.
- A **pre-emission scrubber** runs before every WebSocket delta, outbox write, archive
  upload and MCP reply, withholding unresolved chunks instead of leaking them.
- Physical `(instance_id, worktree_id)` writer locks coordinate Symmetry-managed runs;
  they do not pretend to lock the developer's own editor.
- Process lifetime uses Windows Job Objects or POSIX process groups, with durable
  `WaitStopped` proof for agent switching.

## External effects and automation

- **GDD (optional)** — the driver grants the Workroom's agents an approved team skill and an
  instruction; they work in ordinary turns until done or until the driver takes over. The skill
  owns the workflow, including commits and pull requests. Today the code is still a fixed
  Implement → Simplify → Review → Gates → PR pipeline with no portal control;
  [ADR-0007](docs/adr/0007-teamwork-core-and-automation-plugins.md) replaces it.
- **Native VCS** — external effects run on the instance through `git`, `gh` and `az`,
  with all-state `action_key` reconciliation and live PR source-ref readback.
- **PR review automation** — webhook/CRM triggers execute in an externally isolated
  automation profile over exported evidence packets with narrow posting credentials.
  It is moving into an optional plugin (ADR-0007).
- **Webhooks** — GitHub HMAC and Azure DevOps Basic service hooks persist
  `webhook_deliveries` in the same PostgreSQL transaction as their Oban jobs.

## Tech stack

| Layer | Technology |
| --- | --- |
| Control plane | Elixir 1.20, Erlang/OTP 29, Phoenix 1.8, Ecto, Oban, Bandit |
| Execution daemon | Go 1.27, supervised native CLIs, Windows Job Objects / POSIX process groups, modernc SQLite WAL |
| State | PostgreSQL 18 (authoritative), Phoenix Channels for wake hints only |
| Contracts | TypeSpec, OpenAPI 3.1, JSON Schema Draft 2020-12, strict raw-JSON scanner, `jsv` / `jsonschema/v6` / `Ajv2020` |
| Portal | Solid 2.0, Vite 8, Tailwind 4, `@ui-sdk` primitives |
| Deployment | Docker Compose for development; Traefik v3 TLS edge (four TLS modes) or a BYO reverse proxy + GHCR images for production; cloud-agnostic Helm chart for AKS, EKS, GKE and ACK |
| Verification | ExUnit on PostgreSQL 18, `go test -race`, `pnpm contracts:check`, `pnpm --filter @symmetry/frontend build`, full-stack container smoke |

## Getting started

Prerequisites: **Elixir 1.20 / Erlang OTP 29** for `control/`, **Go 1.27** for
`daemon/`, **Node 26 + pnpm 12.17** for `frontend/` and `contracts/`, and
**PostgreSQL 18** (or compatible). For the container path, install Docker with Compose.

### Release artifacts

Tag releases (`v*`) publish, from `.github/workflows/release.yml`:

- `symmetryd_<version>_linux_amd64.tar.gz`, `symmetryd_<version>_darwin_arm64.tar.gz`,
  `symmetryd_<version>_windows_amd64.zip`, plus `SHA256SUMS`.
- `ghcr.io/wxxb789/symmetry-control:<version>` — the production control-plane image.
- `ghcr.io/wxxb789/symmetryd:<version>` — the daemon image (`status` by default).
- `ghcr.io/wxxb789/symmetry-solo:<version>` — real PostgreSQL 18 + the control plane in
  one container behind one persistent volume (`:latest` on stable tags).

`workflow_dispatch` runs the same builds as a dry run without publishing. Verify a
downloaded daemon archive before running it:

```sh
sha256sum -c SHA256SUMS --ignore-missing
```

### Docker Compose (trusted-local development)

`compose.yaml` is a trusted-local stack: PostgreSQL 18, a migration container, and the
production control release on `http://localhost:4000` (bound to `127.0.0.1:4000`).
The build compiles the Solid portal into the release. The release runs with
`MIX_ENV=prod`, so it needs non-empty Entra IDs even for local use.

Register one Microsoft Entra app with:

- a **Single-page application** redirect URI
  `http://localhost:4000/portal/auth/callback` (Entra rejects Web/Public-client
  redirect URIs for browser PKCE POSTs);
- **Allow public client flows** enabled for RFC 8628 daemon enrollment;
- an exposed API scope `api://<client_id>/Instance.Enroll` and
  `api.requestedAccessTokenVersion: 2` in the app manifest.

```sh
export ENTRA_TENANT_ID="00000000-0000-0000-0000-000000000000"
export ENTRA_CLIENT_ID="00000000-0000-0000-0000-000000000000"
docker compose config
docker compose up --build
# open http://localhost:4000/portal
docker compose down
```

The daemon deliberately does not run inside this stack: enrollment must reach a loopback
control origin, so run `symmetryd enroll --control http://localhost:4000` on the host.
PostgreSQL data is kept in the `postgres_data` volume; use `docker compose down -v` only
when intentionally deleting it.

### Local development

Start PostgreSQL 18, then run the services from separate terminals:

```sh
cd control
mix deps.get
mix ecto.setup
mix phx.server
```

The control plane listens on `http://localhost:4000`; `/portal` serves the built Solid
shell (run `pnpm --filter @symmetry/frontend build` first) and `/api/v2/*` exposes the v2
API.

Daemon enrollment is interactive:

```sh
cd daemon
go test -race ./...
go run ./cmd/symmetryd enroll --automation
# open the printed verification URL and enter the user code
go run ./cmd/symmetryd status
```

`symmetryd` keeps its single-writer SQLite WAL state at
`$XDG_STATE_HOME/symmetry/v2/state.db` (Windows: `%LOCALAPPDATA%\symmetry\v2\state.db`).
Plain HTTP control URLs are accepted only on loopback. The 90-day `instance_token` lives
in the OS credential store (Windows Credential Manager, macOS Keychain, or Linux Secret
Service; headless CI may opt into a `0600` file store only with
`SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1`). After a crash,
`symmetryd recover` replays durable receipts against the persisted control URL.

### Production deployment modes

Three Compose entrypoints share the same control release and the same real PostgreSQL 18
engine:

- **Solo** (`compose.solo.yaml`): one `symmetry-solo` container with bundled PostgreSQL 18
  and one persistent volume for single-host, small-team deployments.
- **Bundled PostgreSQL 18** (`compose.production.yaml` + `compose.bundled.yaml`): the
  production containers plus a `postgres:18.7-alpine` service and its volume.
- **External PostgreSQL 18** (`compose.production.yaml`): the production containers against
  a deployment-provided PostgreSQL 18 through `DATABASE_URL` or the split `PG*` settings.

```sh
# Solo: one container, one volume
cp .env.solo.example .env.solo   # replace every placeholder
docker compose -f compose.solo.yaml --env-file .env.solo up -d --build
```

`compose.production.yaml` is the full production topology: the pinned Traefik v3 `edge` is the
only public service, terminating TLS on `${SYMMETRY_HTTP_PORT}` / `${SYMMETRY_HTTPS_PORT}`,
while the control plane stays on private Docker networks. `SYMMETRY_TLS_MODE` selects
`custom-cert`, `acme-http`, `acme-dns` or `tailscale`; the `compose.byo-proxy.yaml` overlay
stops Traefik and binds `control` to `127.0.0.1` for Caddy, Nginx, Cloudflare Tunnel or Envoy.
PostgreSQL 18 is deployment-provided through `DATABASE_URL`, or started by the bundled overlay.
The `backend` subnet is pinned by `SYMMETRY_BACKEND_SUBNET` so the edge address (and therefore
`SYMMETRY_WEBHOOK_TRUSTED_PROXIES`) stays stable across restarts; `tailscale` mode mounts the
host daemon's socket via `SYMMETRY_TAILSCALE_SOCKET_DIR` and never reads an auth key inside the
container.

```sh
cp .env.production.example .env.production
# replace every placeholder: DATABASE_URL, PHX_HOST, SECRET_KEY_BASE,
# SYMMETRY_PUBLIC_ORIGIN, ENTRA_*, Cloak keys, SYMMETRY_TLS_MODE (and the custom-cert paths)
docker compose -f compose.production.yaml --env-file .env.production config
docker compose -f compose.production.yaml --env-file .env.production up -d --build

# Bundled PostgreSQL 18 instead of an external database: add the overlay.
docker compose -f compose.production.yaml -f compose.bundled.yaml \
  --env-file .env.production up -d --build

# Bring your own reverse proxy instead of the Traefik edge.
docker compose -f compose.production.yaml -f compose.byo-proxy.yaml \
  --env-file .env.production up -d --build
```

`up -d --build` compiles the control-plane image from this checkout. Set
`SYMMETRY_CONTROL_IMAGE` to a published tag (for example
`ghcr.io/wxxb789/symmetry-control:0.3.0`) and run `docker compose … pull control
control-migrate` to run the released image instead; `up -d` then starts without building.

The migration container runs `SymmetryControl.Release.migrate()` before the control
container starts. When rotating Cloak keys, keep the old primary's id/key in
`SYMMETRY_CLOAK_RETIRED_KEY_IDS` / `SYMMETRY_CLOAK_RETIRED_KEYS` and assign a new distinct
`SYMMETRY_CLOAK_PRIMARY_KEY_ID`, so existing `AES.GCM.V1.<id>` ciphertext stays
decryptable. Optional Team Dreaming pricing and PR-review automation settings are
documented in the same template.

### Kubernetes (Helm)

`deploy/helm/symmetry/` deploys the released control-plane image on AKS, EKS, GKE or ACK
with standard Kubernetes APIs only (no vendor CRDs). Secrets stay in an externally managed
Secret, a pre-install/pre-upgrade Job runs `SymmetryControl.Release.migrate()`, and
`livenessProbe`/`readinessProbe` use `/healthz/live` and `/healthz/ready`.

```sh
helm upgrade --install symmetry deploy/helm/symmetry \
  --namespace symmetry --create-namespace \
  --values deploy/helm/symmetry/examples/values-aks.yaml \
  --timeout 10m
```

The chart is distributed in-repo; [Kubernetes (Helm)](docs/runbooks/kubernetes.md) covers the
AKS, EKS, GKE and ACK overlays, external Secrets, clustering, and Traefik/BYO Ingress.

See [deployment](docs/runbooks/deployment.md) and
[symmetryd onboarding](docs/runbooks/symmetryd-onboarding.md).

## Configuration and protocol

- **Wire contracts** — canonical TypeSpec definitions in `contracts/spec/*.tsp` compiling
  to OpenAPI 3.1 and JSON Schema Draft 2020-12, validated identically in Elixir (`jsv`),
  Go (`santhosh-tekuri/jsonschema/v6`) and TypeScript (compile-time zero-`eval` `valibot`
  validators for the browser SPA, plus the shared corpus) after a strict raw-JSON scan that
  rejects duplicate members, invalid UTF-8, and integers outside the IEEE-754 safe range.
  Verify with `pnpm contracts:check`.
- **Authentication** — see [Authentication](#authentication).
- **Runs** — PostgreSQL owns `execution_requests`, `runs` and `leases` fences. Terminal
  settlement accepts a new unsuperseded transition within `lease_expires_at + 8
  minutes`, keeps an exact `(run_id, transition_id)` plus canonical-body replay
  idempotent, and recovers after restart with the durable `instance_token`.
- **Production guards** — dev/test auth bypass modules and routes do not exist in a
  `MIX_ENV=prod` build.

See the [design decisions](docs/design/README.md),
[architecture and auth](docs/design/architecture-and-auth.md), and
[quality gates](docs/design/quality.md).

## Platform support

- **Control plane** — native **Linux**. Run it on Windows or macOS through Docker;
  Kubernetes uses the same Linux container image.
- **Execution daemon** — native **Linux** and **Windows**, verified in CI. Release
  archives also include **darwin/arm64**, but native macOS daemon acceptance is not yet
  verified; treat macOS as unsupported until it is. FreeBSD is unsupported.
- **Requirements** — on Linux each supervised tree is a process group, signalled and
  probed by its numeric group ID. PID 1 must reap orphans: in a container use
  `docker run --init` or tini (the published daemon image does). Otherwise killed
  grandchildren stay zombies and the daemon reports the tree as still running.
- **Time** — execution machines must synchronize with NTP. Clock skew beyond the lease
  safety margin is reported as a diagnostic warning.

See [`daemon, harness and automation`](docs/design/daemon-harness-and-automation.md) for
the owned process-group/Windows Job boundary.

## Project status

> **Symmetry v2 current release is `0.3.0` (tag `v0.3.0`, following `v0.2.0` and `v0.2.1`),
> accepted under the zero-human automated verification policy: Layer 1 gates plus the
> full-stack container E2E (J1–J6), solo/Traefik/TLS container smokes, Helm static audit,
> and CI browser tests. Real Microsoft Entra tenant click-through was not run and remains
> a disclosed external-environment gap
> ([Goal 0019](docs/goals/archive/0019-first-release-live-acceptance-and-tag.md)).**

Implemented and continuously verified on `main`:

- Durable orchestration core: instances, runtimes, tasks, runs, leases, transitions,
  commands and events in PostgreSQL, with fenced claims, workspace isolation,
  process-tree supervision, wake notification, reconciliation and durable local outboxes.
- Zero-secret Entra ID auth, four credential classes, use-time revocation checks, and
  pre-emission scrubbing with quarantine.
- Solid 2.0 portal surfaces: Workroom, Board, Sessions/Dreaming and Fleet Console.
- Team Harness Bundle sync, honest capability matrices, Windows Job Object / POSIX
  process-group containment, workrooms, relay and same-worktree agent switching.
- Session archive with PostgreSQL 18 FTS, recall MCP, Team Dreaming proposals, and
  optional GDD and PR review automation.
- TypeSpec / OpenAPI 3.1 / JSON Schema Draft 2020-12 contracts with generated TypeScript/Go
  bindings, zero-`eval` browser validators, resident `symmetryd serve` over owner-only local
  IPC, first-class GitHub Copilot CLI support, and an executable 3-runtime fixture corpus.
- Release packaging: cross-platform `symmetryd` archives, `SHA256SUMS`, GHCR images,
  CI Docker builds and a full-stack PostgreSQL 18 release smoke.

The next stage is recorded in [goals](docs/goals/README.md); historical goals are under
[`docs/goals/archive/`](docs/goals/archive/).

## Repository layout

```text
symmetry/
├── control/                 # Elixir/Phoenix control plane
│   └── lib/symmetry_control_web/   # HTTP API, channels, portal controllers
├── daemon/                  # Go execution daemon (symmetryd)
│   └── internal/harness/    # native coding-agent adapters
├── contracts/               # JSON Schema sources + generated TS/Go types
├── frontend/                # Solid 2.0 portal
├── docs/                    # design, goals, runbooks, evidence
├── docker/                  # container builds and the Traefik v3 edge configuration
├── deploy/helm/symmetry/    # cloud-agnostic control-plane Helm chart + cloud value fixtures
├── .harness/                # gate entrypoint, per-toolchain check groups, self-tests
├── scripts/                 # product asset generator (SEO/social assets)
├── compose.yaml             # trusted-local development stack
├── compose.production.yaml  # Traefik v3 TLS edge production topology
├── compose.byo-proxy.yaml   # overlay: BYO reverse proxy, loopback control binding
├── .env.production.example  # production environment template
└── CHANGELOG.md
```

## Documentation

`docs/runbooks/` is current operations, `docs/design/` is normative, and
`docs/goals/archive/` holds archived contracts. `docs/protocol-v1.md` is historical
evidence of the retired v1 protocol. Until 1.0 there is no compatibility or
data-migration path ([ADR-0006](docs/adr/0006-pre-1-0-no-compatibility.md)).
`docs/evidence/` is valid only for its own date,
Subject and proof scope; `docs/TODO.md` holds only undone or in-progress work, with done
items moved to `docs/archive/CLOSED-TODO.md`.

| Document | Contents |
| --- | --- |
| [Design decisions](docs/design/README.md) | Fixed core architecture and boundaries |
| [Architecture and auth](docs/design/architecture-and-auth.md) | Topology, PostgreSQL 18 schema, Entra PKCE/device auth, credential classes |
| [Sessions, memory and dreaming](docs/design/sessions-memory-dreaming.md) | Archive FTS, quarantine, recall MCP and Dreaming claims |
| [Daemon, harness and automation](docs/design/daemon-harness-and-automation.md) | Probes, harness sync, the GDD grant, PR review isolation |
| [Quality gates](docs/design/quality.md) | Required checks, invariants and evidence rules |
| [Deployment](docs/runbooks/deployment.md) | Entra app registration, production Compose, TLS and redeployment |
| [symmetryd onboarding](docs/runbooks/symmetryd-onboarding.md) | Install, verify, enroll, serve and recover the daemon |
| [Runbooks](docs/runbooks/README.md) | All operator procedures and opt-in verification recipes |
| [CHANGELOG](CHANGELOG.md) | The v2 baseline for the first release |

## Contributing

This project follows the contributor contract in [`AGENTS.md`](AGENTS.md): bounded changes
with a complete behavior contract, preserved fences and idempotency, and evidence-bound
verification. Read the applicable `AGENTS.md` and design documents before editing, and
run the checks that the changed risk surface requires. Missing checks remain missing —
never assumed passed.

## License

Released under the [MIT License](LICENSE).

Copyright (c) 2026 Symmetry contributors.
