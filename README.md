<div align="center">

<img src="docs/assets/symmetry-banner.png" alt="Symmetry — durable, self-hosted agent orchestration and execution platform for engineering work, with native Codex, Claude Code, pi and OpenCode adapters" width="100%">

# Symmetry

**A self-hosted control plane for running AI coding agents on real engineering work.**

[![CI](https://github.com/wxxb789/symmetry/actions/workflows/ci.yml/badge.svg)](https://github.com/wxxb789/symmetry/actions/workflows/ci.yml)
[![Status: pre-0.0.1](https://img.shields.io/badge/status-pre--0.0.1-orange.svg)](#project-status)
[![License: MIT](https://img.shields.io/badge/license-MIT-yellow.svg)](LICENSE)
[![Elixir 1.20](https://img.shields.io/badge/Elixir-1.20-4B275F?logo=elixir&logoColor=white)](https://elixir-lang.org/)
[![Go 1.27](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![PostgreSQL 18](https://img.shields.io/badge/PostgreSQL-18-4169E1?logo=postgresql&logoColor=white)](https://www.postgresql.org/)

[English](README.md) | [简体中文](README_zh-cn.md)

</div>

---

Symmetry is an **agent orchestration and execution platform** that turns one-off
coding-agent sessions into durable, auditable engineering work. It gives a single
operator a project and Kanban workspace, starts and supervises agent runs, routes
work to execution machines, and keeps authoritative state in PostgreSQL so that
crashes, restarts and stale workers cannot corrupt the record.

It is not another chat wrapper. Symmetry separates **orchestration policy** from
**machine-local execution**: an Elixir/OTP control plane decides what may happen
next, a Go daemon owns the machine, credentials and process tree, and native
adapters speak each coding agent's own protocol — **Codex**, **Claude Code**,
**pi** and **OpenCode** — instead of forcing them through a lowest-common-denominator
dialect.

> **Project status:** actively developed, **pre-0.0.1**, no released version.
> Interfaces, contracts and storage are still changing. Do not deploy this as a
> production system of record yet. See [Project status](#project-status).

## Table of contents

- [Why Symmetry](#why-symmetry)
- [Architecture](#architecture)
- [Coding-agent supervision](#coding-agent-supervision)
- [Portal](#portal)
- [External effects and connections](#external-effects-and-connections)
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

- **Durable execution, not a long-lived terminal.** Tasks, runs, leases,
  generations, fences and commands are persisted in PostgreSQL. A restarted
  control plane rebuilds coordination state; a restarted daemon reconciles and
  resumes instead of losing work.
- **Machine-local credentials stay local.** Repository credentials, agent
  binaries, workspace paths and environment allowlists live on the execution
  machine. GitHub and Azure DevOps tokens are requested at call time by the
  control plane and never persisted or passed to daemons.
- **One owner per run.** Every run mutation is authorized by runtime epoch, run,
  generation, claim and lease together, with a separate grace window for terminal
  transitions and command acknowledgements. A newer generation always wins.
- **Outcome-first, evidence-bound.** Runs surface outcome, findings, artifacts
  and delivery state, while paginated raw history remains available for
  debugging. A model may propose; deterministic policy accepts.
- **Native harnesses, verified capabilities.** Each adapter probes the installed
  agent version and advertises only the controls it can actually perform —
  no claimed pause, resume or approval that the native tool does not support.
- **Operator control without ambiguity.** Start, guide, pause, resume, cancel and
  retry are explicit, persisted commands with acknowledgement receipts rather
  than fire-and-forget messages.

## Architecture

```mermaid
flowchart LR
    OP["Operator<br/>Portal + Chat"] -->|"HTTP API<br/>Idempotency-Key"| CP["Control Plane<br/>Elixir / Phoenix / OTP"]
    CP -->|"authoritative state"| DB[("PostgreSQL<br/>tasks · runs · leases · audit")]
    CP <-->|"wake hints (Phoenix Channels)<br/>HTTP state transitions"| DM["Execution Daemon<br/>Go · Linux / Windows"]
    DM -->|"leases · fences · process tree"| H["Native Harness Adapters"]
    H --> CX["Codex"]
    H --> CL["Claude Code"]
    H --> PI["pi"]
    H --> OC["OpenCode"]
    H --- WS["Machine-local workspaces,<br/>repository + agent credentials"]
```

The repository is a small monorepo with two independently deployable services:

- **`control/`** — the Elixir/OTP/Phoenix **control plane**. It owns authentication,
  teams, projects, tasks, workrooms, run fences, archive FTS, and Team Dreaming.
- **`daemon/`** — the Go **instance supervisor** (`symmetryd`). It enrolls the machine,
  persists outbox/recovery state in a single-writer SQLite WAL database, and later
  supervises installed coding-agent CLIs without implementing an agent loop.
- **`contracts/`** — canonical **JSON Schema Draft 7** (`contracts/v2/`) shared by
  Elixir, Go, and TypeScript after a strict raw-JSON scan.
- **PostgreSQL 18** is the authoritative store for control state, run fences,
  archive search, and Dreaming claims.

The control plane never executes coding agents directly, and the daemon never
owns shared orchestration truth. The cross-language contract is documented in
[design decisions](docs/design/README.md) and
[architecture and auth](docs/design/architecture-and-auth.md).

## Coding-agent supervision

Symmetry supervises installed coding-agent CLIs (Claude Code, Codex, OMP, Pi,
OmO, OpenCode, DSH, Antigravity) instead of implementing an agent loop. v2
retires exact-binary SHA-256 promotion gates: probes report an honest Capability
Matrix and unsupported controls fail closed. Dynamic probing, managed harness
bundle sync, and fail-closed pre-emission scrubbing land in Goal 0012.

## Portal

`/portal` serves a Vite 8 + TypeScript shell that implements the zero-secret
Entra PKCE login flow. Goal 0015 replaces it with the Solid 2.0 Workroom, Board,
Sessions/Dreaming, and Fleet Console surfaces, and Goal 0016 completes the
product experience. The server owns authorization and transition policy; the
SPA only renders server state.

## External effects and connections

External effects run on the instance through native `git`, `gh`, and `az`, with
live pull-request head readback and all-state `action_key` reconciliation. The
v1 server-side VCS mutation broker is retired. GitHub HMAC and Azure DevOps
Basic service-hook receivers persist `webhook_deliveries` in the same PostgreSQL
transaction as their Oban jobs.

## Tech stack

| Layer | Technology |
| --- | --- |
| Control plane | Elixir 1.20, Erlang/OTP 29, Phoenix 1.8, Ecto, Oban, Bandit |
| Execution daemon | Go 1.27, supervised native CLIs, Windows Job Objects / Unix process groups, modernc SQLite WAL |
| State | PostgreSQL 18 (authoritative), Phoenix Channels for wake hints only |
| Contracts | JSON Schema Draft 7 (`contracts/v2/`), strict raw-JSON scanner, `ex_json_schema` / `jsonschema` / valibot |
| Portal | Vite 8 + TypeScript Entra PKCE shell; Solid 2.0 target in Goal 0015 |
| Deployment | Docker Compose for development, Nginx TLS edge for production |
| Verification | ExUnit, `go test -race`, `pnpm contracts:check`, `pnpm --filter @symmetry/frontend build` |

## Getting started

Prerequisites: **Elixir 1.20 / Erlang OTP 29** for `control/`, **Go 1.27** for
`daemon/`, and **PostgreSQL 18** (or compatible). For the container path, install
Docker with Compose.

### Docker Compose (trusted-local development)

The default `compose.yaml` is a trusted-local stack. It migrates PostgreSQL and
starts `control` on `http://localhost:4000` (bound to `127.0.0.1:4000`) over HTTP.
Before starting, configure one Microsoft Entra app registration with:

- **Single-page application (`spa`) platform** redirect URI `http://localhost:4000/portal/auth/callback`
  (required for cross-origin browser PKCE token redemption via CORS; Web/Public-client redirect URIs are rejected by Entra for browser POSTs).
- **Allow public client flows (`isFallbackPublicClient: true`)** enabled for RFC 8628 daemon device-code enrollment.
- **Exposed API v2 access tokens**: expose scope `api://<client_id>/Instance.Enroll` and set
  `api.requestedAccessTokenVersion: 2` in the app manifest so Entra issues `ver: "2.0"` access tokens matching the pinned `aud`.

The daemon deliberately does not
run inside this stack: an enrollment-initiated daemon must see a loopback control
origin, so `symmetryd enroll --control http://localhost:4000` runs on the host.
PostgreSQL data is kept in the `postgres_data` volume.

```sh
export ENTRA_TENANT_ID="00000000-0000-0000-0000-000000000000"
export ENTRA_CLIENT_ID="00000000-0000-0000-0000-000000000000"
docker compose config
docker compose up --build
# open http://localhost:4000/portal
docker compose down
```

Use `docker compose down -v` only when intentionally deleting local database
data. The daemon image is a static Go binary and deliberately contains no
machine-local coding-agent, repository, or provider credentials.

### Local development

Start PostgreSQL 18 locally, then run the services from separate terminals:

```sh
cd control
mix deps.get
mix ecto.setup
mix phx.server
```

The control plane listens on `http://localhost:4000`. `/portal` serves the Vite login shell and
`/api/v2/*` exposes the v2 API; `/api/v1/*` is retired and answers `410 protocol_retired`.

Daemon enrollment is interactive:

```sh
cd daemon
go test -race ./...
go run ./cmd/symmetryd enroll --automation
# open the printed verification URL and enter the user code
go run ./cmd/symmetryd status
```

`symmetryd` keeps its single-writer SQLite WAL state at
`$XDG_STATE_HOME/symmetry/v2/state.db` (Windows: `%LOCALAPPDATA%\symmetry\v2\state.db`). Plain
HTTP control URLs are accepted only on loopback; every other control and Entra authority URL must
use HTTPS. The 90-day `instance_token` lives in the OS credential store (Windows Credential
Manager, macOS Keychain via `security`, or Linux Secret Service via `secret-tool`; headless CI/test
hosts may opt into a `0600` file store only with `SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1`); only its
lookup reference and SHA-256 digest are stored in SQLite. Legacy plaintext SQLite rows are dropped
and vacuumed on open, and operators must revoke the old instance token on Control and re-run
`symmetryd enroll --re-enroll` (passing `--instance-id <uuid>` if local state was cleared). After a
crash, `go run ./cmd/symmetryd recover` replays durable terminal, stop-proof, and external-effect
receipts byte-identically against the persisted enrolled Control URL and acknowledges each one only
after Control confirms it with a schema-validated receipt.

### Production topology

`compose.production.yaml` is an independent production topology: Nginx is the only public service,
terminating TLS on ports `80` and `443`, while the control plane remains on a private Docker
network. It requires deployment-provided PostgreSQL, `SECRET_KEY_BASE`, `SYMMETRY_PUBLIC_ORIGIN`,
the Microsoft Entra app registration (`ENTRA_TENANT_ID`, `ENTRA_CLIENT_ID`, optional
`ENTRA_REQUIRED_GROUP_ID`), and the ordered `SYMMETRY_CLOAK_PRIMARY_KEY` /
`SYMMETRY_CLOAK_PRIMARY_KEY_ID` plus `SYMMETRY_CLOAK_RETIRED_KEYS` /
`SYMMETRY_CLOAK_RETIRED_KEY_IDS` key ring. When rotating keys, keep the old primary's ID in
`SYMMETRY_CLOAK_RETIRED_KEY_IDS` alongside its key in `SYMMETRY_CLOAK_RETIRED_KEYS` and assign a
new distinct ID to `SYMMETRY_CLOAK_PRIMARY_KEY_ID` so existing `AES.GCM.V1.<id>` ciphertext stays
decryptable.

## Configuration and protocol

- **Wire contracts** — canonical JSON Schema Draft 7 in `contracts/v2/`, validated identically in
  Elixir (`ex_json_schema`), Go (`santhosh-tekuri/jsonschema`), and TypeScript (`valibot` plus the
  shared corpus) after a strict raw-JSON scan that rejects duplicate members, invalid UTF-8, and
  integers outside the IEEE-754 safe range. Verify with `pnpm contracts:check`.
- **Authentication** — zero-secret Microsoft Entra ID. Browser sign-in uses a server-bound PKCE
  login transaction and an `HttpOnly` session cookie; daemon enrollment uses the Device Code Flow
  and redeems only a delegated v2 API access token carrying `Instance.Enroll`.
- **Credentials** — `user_session`, `instance_token`, `run_token`, and `recall_mcp_token` are
  re-checked at every HTTP, WebSocket, MCP, and run use against expiry, `users.disabled_at IS NULL`,
  parent-credential revocation, and bounded Entra group revalidation.
- **Runs** — PostgreSQL owns `execution_requests`, `runs`, and `leases` fences. Terminal settlement
  accepts a new unsuperseded transition within `lease_expires_at + 8 minutes`, keeps an exact
  `(run_id, transition_id)` plus canonical-body replay idempotent, and recovers after restart with
  the durable `instance_token`.

See the [design decisions](docs/design/README.md), [architecture and auth](docs/design/architecture-and-auth.md),
and [quality gates](docs/design/quality.md).

## Platform support

- **Control plane** — native **Linux**. Run it on Windows or macOS through
  Docker; Kubernetes uses the same Linux container image.
- **Execution daemon** — native **Linux** and **Windows**. FreeBSD is
  unsupported. Native macOS daemon support and verification are deferred and
  must not be treated as supported.
- **Requirements** — Linux execution requires `PIDFD_SIGNAL_PROCESS_GROUP`
  (Linux 6.9 or later, permitted by the host security policy). The daemon checks
  this capability before launch and fails closed without numeric-PID fallback.
- **Time** — execution machines must synchronize with NTP. Clock skew beyond the
  lease safety margin is reported as a diagnostic warning.

See [`docs/runbooks/daemon-process-stop.md`](docs/runbooks/daemon-process-stop.md) for
the owned process-group/Windows Job boundary and restart-recovery limitations.

## Project status

> **Symmetry is in active development and is not ready for a 0.0.1 release.**
> There is no supported release, tag or upgrade path yet. Wire contracts,
> database migrations, configuration keys and APIs may change between commits
> without notice. Treat every checkout as a development snapshot, keep backups,
> and do not use it as a production system of record.

What is implemented and continuously verified:

- The durable orchestration core: machines, runtimes, tasks, runs, leases,
  transitions, commands and events persisted in PostgreSQL, with fenced claims,
  workspace isolation, process-tree supervision, wake notification, polling
  fallback, reconciliation, human input and durable local outboxes.
- The operator portal, GitHub/Azure DevOps connections, scoped chat and
  supervisory controls.
- Native Codex, Claude Code, pi and OpenCode adapters with capability probing
  and retained-session recovery.
- JSON Schema contracts with generated TypeScript/Go types and an executable
  fixture corpus.

The next-stage design and work plan are normative targets, not completion
claims:

- [Design decisions](docs/design/README.md) — the fixed architecture and
  boundaries.
- [Goals](docs/goals/README.md) — the bounded outcomes currently being delivered;
  historical goals 0001–0005 are archived under
  [`docs/goals/archive/`](docs/goals/archive/).

## Repository layout

```text
symmetry/
├── control/                 # Elixir/Phoenix control plane and operator portal
│   └── lib/symmetry_control_web/   # HTTP API, channels, portal HTML
├── daemon/                  # Go execution daemon
│   └── internal/harness/    # Codex, Claude Code, pi, OpenCode adapters
├── contracts/               # JSON Schema sources + generated TS/Go/Effect types
├── browser/                 # Playwright acceptance tests
├── frontend/                # React/Vite frontend target (goal 0007)
├── docs/                    # design, goals, runbooks, evidence
├── docker/                  # container and edge configuration
├── compose.yaml             # trusted-local development stack
└── compose.production.yaml  # Nginx TLS edge production topology
```

## Documentation

`docs/runbooks/` is current operations, `docs/design/` is normative,
`docs/protocol-v1.md` is historical evidence of the retired v1 protocol,
`docs/goals/archive/` holds archived contracts (distinct from
`docs/archive/CLOSED-TODO.md`), and `docs/evidence/` is valid only for its own
date, Subject and proof scope; `docs/TODO.md` holds only undone or in-progress
work, with done items moved to `docs/archive/CLOSED-TODO.md`, whose entries older
than six months may be deleted.

| Document | Contents |
| --- | --- |
| [Design decisions](docs/design/README.md) | Fixed core architecture and boundaries |
| [Architecture and auth](docs/design/architecture-and-auth.md) | Topology, PG 18 schema, Entra PKCE/device auth, credential classes |
| [Sessions, memory and dreaming](docs/design/sessions-memory-dreaming.md) | Archive FTS DDL, quarantine, recall MCP and Dreaming claims |
| [Simplification audit](docs/design/simplification-audit.md) | v1 census, deletion sets and package custody |
| [Quality gates](docs/design/quality.md) | Required checks, invariants and evidence rules |
| [Runbooks](docs/runbooks/README.md) | Operator procedures and opt-in verification recipes |
| [Control plane and daemon](docs/runbooks/control-plane-and-daemon.md) | Historical v1 release build and operations notes |
| [Portal](docs/runbooks/portal.md) | Historical v1 workspace notes |
| [Connections](docs/runbooks/connections.md) | Historical v1 provider-client notes |
| [Quality policy](docs/design/quality.md) | Risk routing, evidence and acceptance standards |

## Contributing

This project follows the contributor contract in [`AGENTS.md`](AGENTS.md):
bounded changes with a complete behavior contract, preserved fences and
idempotency, and evidence-bound verification. Read the applicable
`AGENTS.md` and the design documents before editing, and run the checks that the
changed risk surface requires. Missing checks remain missing — never assumed
passed.

## License

Released under the [MIT License](LICENSE).

Copyright (c) 2026 Symmetry contributors.
