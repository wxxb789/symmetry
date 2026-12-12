# Goals Index

Read [fixed design](../design/README.md) and root `AGENTS.md` before executing.
Goal payloads define completion, not implementation plans; a listed dependency is
a prerequisite for starting, never permission to merge a partial or broken state.

- **Next unsuffixed goal number:** `0024` (`0001`–`0022` are archived in `docs/goals/archive/`; `0023` is active).
- **Archived carryovers:** refactor-acceptance contracts such as
  `archive/rf-acc-pi-subject-hash-carrier.md` are dated records, not active directives.
- **Full historical closure narratives:** verbatim closure paragraphs and owner
  annotations for archived goals `0006b`–`0010` live in [archive/CLOSURES.md](archive/CLOSURES.md).

## Active Directives & Boundaries

- **Zero-human release verification:** strict release verification is fully automated — the
  Layer 1 groups plus the Layer 2 `bun run e2e/run.ts` full-stack container E2E (J1–J6) against
  the production images. A manual live Microsoft Entra tenant click-through is an optional
  diagnostic, never a release gate; the real-tenant gap stays disclosed (archived Goal `0019`).
- **Latest-stable harness tracking:** every harness goal tracks latest stable (Pi, OMP, Codex,
  Claude Code, OmO `oh-my-openagent`, OpenCode V2); OpenCode V1.x is skipped (no V1 adapter).
  Symmetry v2 retires exact executable SHA-256 promotion gates: probes report an honest runtime
  Capability Matrix, and a `--help`/semver observation is discovery, never sandbox proof.
- **v2 wire and auth cutover:** `contracts/v2/` Draft 7 schemas plus the strict raw-JSON scanner are
  the only binding wire protocol; `/api/v1/*` answers `410 protocol_retired`. Authentication is
  zero-secret Microsoft Entra ID (browser-bound PKCE login transaction and delegated API device
  enrollment), with four credential classes and use-time revocation checks described in
  [architecture-and-auth.md](../design/architecture-and-auth.md).
- **Harness runtime honesty:** probes report an observed Capability Matrix per harness; the v1
  exact-binary pin, dual-UID Linux containment workflow and `linux-native-v2-acceptance` gate are
  retired with Goal 0011. v2 containment is the Windows Job Object / POSIX process group proof
  described in [architecture-and-auth.md](../design/architecture-and-auth.md).
- **Sizing & PR contract:** each active goal is one independently meaningful outcome sized for ~12 hours of the agent's own work (including evidence) in one complete PR — a feedback-window guide, not a deadline; waiting/other parties' decisions do not count and elapsed time never proves success. Every PR must keep the repo runnable standalone.
- **Series receipts & owner verdicts:** each series ends with one release receipt from its last lettered goal (no `-final` goal; `0006-final` is historical). Runs separate `Done when` evidence from owner review; no model signs for the owner. Missing user-only input at start means stop and report the exact item.
- **Verification boundaries:** native credentialed verification requires the named binary, credentials, provider identity, and permitted spend; missing inputs stay explicit blockers and synthetic evidence is never promoted. `0007d`/`0007e` use `fixtures_only` (real Portal API/DB + fixtures, not native verification). `0008` uses `reuse_existing` routing with observed models, provenance, and total known usage.
- **Cloud & deployment boundaries (`0020`–`0023`):** PostgreSQL stays strictly **PostgreSQL 18**
  (never downgraded to PG 16/17); **PGlite is dropped** in favor of single-container
  `symmetry-solo` (`docker/solo.Dockerfile`) with real PG 18 + 1 persistent volume; production
  Compose defaults to **Traefik v3 (`v3.8.2`)** with a clean BYO reverse-proxy opt-out; Kubernetes
  ships one lightweight cloud-agnostic Helm chart (`deploy/helm/symmetry/`) with zero vendor CRD
  bloat; all JS-ecosystem harness/E2E/release scripts use strict TypeScript on Bun (`<= 1,000 LOC`
  per hand-written source file) with 100% automated CI verification.

## Series Order

| Series | Default serial order | Status |
| --- | --- | --- |
| 0006 | `0006d`–`0006k`, then `0006-final` (`0006a`–`0006c` archived) | Archived; series review accepted with F1–F8 unmet |
| 0007 | `0007a`–`0007i`; `0007i` produces series release receipt | All nine archived at owner's verdict (2026-11-18) |
| 0008 | `0008a`–`0008d`; `0008d` produces series release receipt | Archived; `0008b`/`0008d` accepted, `0008c` awaiting verdict |
| 0009 | Achieve-contract amendments A/B/C (prereq only for `0007h`) | Archived; accepted by owner (2026-11-17) |
| 0010 | Whole-repository refactor program (W1–W5, tail W6) | Archived 2026-12-02 with owner's verdict |
| 0011–0017 | Symmetry v2 Redesign (`0011` → `0012` → `0013` / `0014` → `0015` → `0016` / `0017`) | `0011` archived 2026-12-09, `0012`–`0017` archived 2026-12-10 |
| 0018–0019 | Symmetry v2 First Release (`0018` → `0019` release acceptance) | `0018` archived 2026-12-11, `0019` archived 2026-12-12; owner authorized direct `v0.2.0` release on zero-human automated verification |
| 0020–0023 | Cloud PG 18, Multi-Mode Docker/Solo, Traefik v3 & Kubernetes Helm (`0020` → `0021` → `0022` → `0023`) | `0020` archived 2026-12-12 (`VERDICT: APPROVED`, 0 blocking); `0021` archived 2026-12-12 (independent Opus 5.5 review `VERDICT: APPROVED`, 0 blocking; Codex P2 resolved); `0022` archived 2026-12-12 (Stage 3 `CHANGES_REQUESTED` on tailnet issuance plus Codex P1s, all fixed); `0023` ready, Stage 1 committed (not yet accepted) |

## Active Goals

Default serial execution order under Strict GDD Route A is now `0023`.
Goals `0020`–`0022` are archived (2026-12-12), so `0023` is next on the accepted `v0.2.0`
baseline (`0018`–`0019`); it inherits Goal `0020`'s database contract, Goal `0021`'s Compose and
release conventions, and Goal `0022`'s Traefik v3 edge/BYO proxy surface, and is ready to be
refined and activated. `0023` is refined to `Status: ready`; its Stage 1 implementation is
committed on `wxxb789/goal-0023-k8s-helm` and awaits independent review before acceptance.

| Goal | Outcome | Prerequisite | Status |
| --- | --- | --- | --- |
| [0023](0023-kubernetes-helm-deployment-readiness.md) | Lightweight cloud-agnostic Helm chart (`deploy/helm/symmetry/`) for AKS/EKS/GKE/ACK (migration Job, `/healthz/live` & `/healthz/ready`, `dns_cluster` headless Service, standard `Ingress`, workload-identity/sidecar hooks) + automated `.harness/` lint/template/policy checks | `0022` archived (builds on archived `0020`/`0021`/`0022`) | **Implemented** (Stage 1 committed 2026-12-12; awaiting review and Stage 2/3 acceptance) |

## Cloud & Deployment Goals (`0020`–`0023`)

### Archived

| Goal | Outcome | Evidence | Status & owner verdict |
| --- | --- | --- | --- |
| [0020](archive/0020-cloud-pg18-auth-and-tls.md) | Cloud-managed PostgreSQL 18 TLS (`disable`–`verify-full`, custom CA) and pluggable IAM/token auth across Azure Flexible Server, AWS RDS, GCP Cloud SQL, Alibaba Cloud RDS, and Snowflake Postgres | Goal 0020 pull request (PR #405; gates and CI recorded there) | **Archived 2026-12-12**; independent Opus 5.5 Stage 3 re-review `VERDICT: APPROVED` (0 blocking findings) |
| [0021](archive/0021-multi-mode-docker-and-solo-image.md) | Single-container `symmetry-solo` image (real PostgreSQL 18 + 1 persistent volume; PGlite dropped), solo/bundled-PG/external-PG Compose modes, three-image GHCR release parity and the zero-human solo lifecycle smoke | Goal 0021 pull request (gates and CI recorded there) | **Archived 2026-12-12**; independent Opus 5.5 Stage 3 review `VERDICT: APPROVED` (0 blocking findings); Codex P2 shutdown finding resolved before archival |
| [0022](archive/0022-traefik-v3-gateway-and-layered-compose.md) | Default Traefik v3 (`v3.8.2`) production gateway with four `SYMMETRY_TLS_MODE` sources (`custom-cert`, `acme-http`, `acme-dns`, host-daemon `tailscale`), clean BYO reverse-proxy opt-out (`127.0.0.1:4000` + `SYMMETRY_WEBHOOK_TRUSTED_PROXIES`), `compose.byo-proxy.yaml` layering and the zero-human Traefik container checks | Goal 0022 pull request (PR #408; gates and CI recorded there) | **Archived 2026-12-12**; independent Opus 5.5 Stage 3 review `CHANGES_REQUESTED` (P1 tailnet issuance + 3 P2 + 6 P3) and two Codex P1 threads on the same bug were fixed before archival |

## Symmetry v2 First Release Goals (`0018`–`0019`)

### Archived

| Goal | Outcome | Evidence | Status & owner verdict |
| --- | --- | --- | --- |
| [0018](archive/0018-release-readiness-and-packaging.md) | Release workflow (`symmetryd` multi-platform binaries + GHCR images), verified Docker/compose production smoke, `.env.production.example`, `CHANGELOG.md`, and v2 README/runbooks | Goal 0018 pull request (gates, CI & merge SHA recorded there) | **Archived 2026-12-11**; independent review `VERDICT: APPROVED` (Gemini 4 Neon Round 2, 0 P0 / 0 P1 / 0 P2 / 0 P3) |
| [0019](archive/0019-first-release-live-acceptance-and-tag.md) | Direct `v0.2.0` release acceptance under the zero-human policy: Layer 1 suites plus the `bun run e2e/run.ts` full-stack container E2E (J1–J6) and CI browser tests; live Entra click-through recorded as an external-environment gap | Goal 0019 archive pull request (checks and commit recorded there) | **Archived 2026-12-12**; owner authorized the release without the manual live tenant click-through and set fully automated strict verification as standing policy |

## Symmetry v2 Goals (`0011`–`0017`)

Governed by the [Symmetry v2 Core Design](../design/README.md) (authored by Gemini 4 Carbon, adversarially reviewed across 5 rounds by GPT-6.2-Astra). Goals `0015` and `0016` (Solid 2.0 frontend UI/UX/DX) are owner-routed to `m365/claude-opus-5.5` or `ghc/gemini-4-neon`; backend/daemon/protocol Goals (`0011`–`0014`, `0017`) follow the DeepSeek GDD route.

### Archived

| Goal | Outcome | Evidence | Status & owner verdict |
| --- | --- | --- | --- |
| [0011](archive/0011-v2-cutover-simplification-and-entra-auth.md) | v2 clean-break cutover, deadweight deletion, Draft 7 contracts, PG 18 baseline & zero-secret Entra auth | Goal 0011 pull request (gates, CI & merge SHA recorded there) | **Archived 2026-12-09**; independent review `VERDICT: APPROVED` (GPT-6.2-Sol, 0 P0 / 0 P1 / 0 P2) |
| [0012](archive/0012-daemon-harness-worktree-sync-and-scrubber.md) | Dynamic harness probing, host-fs physical worktree lock, Team Harness Bundle sync & fail-closed pre-emission scrubber | Goal 0012 pull request (gates, CI & merge SHA recorded there) | **Archived 2026-12-10**; independent review `VERDICT: APPROVED` (GPT-6.2-Sol, 0 P0 / 0 P1 / 0 P2 / 0 P3) |
| [0013](archive/0013-workrooms-relay-and-agent-switching.md) | Multi-agent Workrooms, epoch bounds, in-place Human Relay, Worktree Snapshot Relay, same-worktree Agent Switching & Phoenix Channel snapshot-cut replay | Goal 0013 pull request (gates, CI & merge SHA recorded there) | **Archived 2026-12-10**; independent review `VERDICT: APPROVED` (GPT-6.2-Sol, 0 P0 / 0 P1 / 0 P2 / 0 P3) |
| [0014](archive/0014-session-archive-recall-mcp-and-dreaming.md) | Centralized session collector, PG 18 FTS, Funes Recall MCP, quarantine & Team Dreaming Memory | Goal 0014 pull request (gates, CI & merge SHA recorded there) | **Archived 2026-12-10**; independent review `VERDICT: APPROVED` (GPT-6.2-Sol, 0 P0 / 0 P1 / 0 P2 / 1 P3) |
| [0015](archive/0015-solid2-frontend-foundation-and-perf-gates.md) | Solid 2.0 foundation, two-step `@ui-sdk/solid` + StyleX/Tailwind 4 spike, Channel reducer & 5,000-row virtualizer perf gate | Goal 0015 pull request (gates, CI & merge SHA recorded there) | **Archived 2026-12-10**; independent review `VERDICT: APPROVED` (GPT-6.2-Sol, 0 P0 / 0 P1 / 0 P2 / 0 P3) |
| [0016](archive/0016-solid2-product-surfaces-and-hci-polish.md) | Complete Solid 2.0 product surfaces (Workroom, Board, Sessions/Dreaming, Fleet Console) matching Stitch visual spec & HCI craft | Goal 0016 pull request (gates, CI & merge SHA recorded there) | **Archived 2026-12-10**; independent review `VERDICT: APPROVED` (GPT-6.2-Sol Round 8, 0 P0 / 0 P1 / 0 P2 / 0 P3) |
| [0017](archive/0017-gdd-autonomous-and-pr-review-automation.md) | GDD autonomous pipeline, native `git`/`gh`/`az` publication & externally isolated PR review automation | Goal 0017 pull request (gates, CI & merge SHA recorded there) | **Archived 2026-12-10**; independent review `VERDICT: APPROVED` (GPT-6.2-Sol Round 15, 0 P0 / 0 P1 / 0 P2 / 0 P3) |

## Archived Goals

### Durable engineering work (0006)

| Goal | Outcome | Evidence | Status & owner verdict |
| --- | --- | --- | --- |
| [0006b](archive/0006b-crash-safe-process-containment.md) | Crash-safe process containment | [closure](../evidence/goal-0006b-iteration-closure-2026-10-10.md) | Owner-approved bounded iteration (2026-10-10); deferred checks unpassed |
| [0006c](archive/0006c-retained-session-continuity.md) | Retained session continuity | [receipt](../evidence/goal-0006c-retained-session-continuity-2026-11-11.md) | Owner-approved preserved-unsupported (2026-11-11); Linux v2 resume pending |
| [0006d](archive/0006d-codex-native-capability.md) | Codex native capability | [note](archive/CLOSURES.md#goal-0006d) | Owner-approved Windows-only (`0.168.0`, 2026-11-13); Linux unsupported |
| [0006e](archive/0006e-claude-native-capability.md) | Claude Code native capability | [note](archive/CLOSURES.md#goal-0006e) | Owner-scoped Windows closure (`2.1.323`, 2026-11-14); Linux unsupported |
| [0006f](archive/0006f-pi-native-capability.md) | pi native continuity | [note](archive/CLOSURES.md#goal-0006f) | Owner-scoped Windows closure (`1.5.2`, 2026-11-14); Linux fail-closed |
| [0006g](archive/0006g-opencode-support-decision.md) | OpenCode V2 support decision | [note](archive/CLOSURES.md#goal-0006g-0006j-and-0006k) | Recording closure (2026-11-17); superseded by Q6=F2 `2.4.1` (2026-11-25) |
| [0006h](archive/0006h-credentialed-provider-accounting.md) | Credentialed provider accounting | [note](archive/CLOSURES.md#goal-0006h) | Owner-scoped closure (2026-11-14); billable usage unverified, ADO unrun |
| [0006i](archive/0006i-exact-subject-release-acceptance.md) | Exact-subject release acceptance | [receipt](../evidence/goal-0006i-exact-subject-release-acceptance-2026-11-15.md) | Recording closure (2026-11-15) for `8ded771`; Linux v2 dispatch pending |
| [0006j](archive/0006j-omp-native-capability.md) | Oh My Pi native capability | [receipt](../evidence/goal-0006j-omp-native-capability-2026-11-14.md) | Recording closure (2026-11-17); incomplete, Windows addendum & Linux partial |
| [0006k](archive/0006k-omo-native-capability.md) | OmO native capability | [note](archive/CLOSURES.md#goal-0006g-0006j-and-0006k) | Recording closure (2026-11-17); PR #22 merged, no goal receipt or witness |
| [0006-final](archive/0006-final.md) | Series-review record (legacy) | [review](../evidence/goal-0006-final-series-review-2026-11-15.md) | **Accepted by owner** (wxxb789, 2026-11-17); F1–F8 remain unmet |

### Modern workspace (0007)

| Goal | Outcome | Evidence | Status & owner verdict |
| --- | --- | --- | --- |
| [0007a](archive/0007a-deployable-workspace-shell.md) | Authenticated workspace shell | [series](../evidence/goal-0007i-portal-cutover-series-receipt-2026-11-17.md) | Merged & archived at owner's verdict (2026-11-18) |
| [0007b](archive/0007b-readable-work-views.md) | Project, board & work-detail views | [receipt](../evidence/goal-0007b-readable-work-views-2026-11-15.md) | Merged & archived at owner's verdict (2026-11-18) |
| [0007c](archive/0007c-safe-work-planning.md) | Safe project & work-item editing | [receipt](../evidence/goal-0007c-safe-work-planning-2026-11-16.md) | Merged & archived at owner's verdict (2026-11-18) |
| [0007d](archive/0007d-connection-management.md) | GitHub & ADO connections | [receipt](../evidence/goal-0007d-connection-management-2026-11-16.md) | Merged & archived (`fixtures_only`); owner's verdict (2026-11-18) |
| [0007e](archive/0007e-resource-binding-and-sync.md) | Resource binding & sync | [receipt](../evidence/goal-0007e-resource-binding-and-sync-2026-11-17.md) | Merged & archived (`fixtures_only`); owner's verdict (2026-11-18) |
| [0007f](archive/0007f-runtime-control.md) | Runtime visibility & control | [receipt](../evidence/goal-0007f-runtime-control-2026-11-16.md) | Merged & archived at owner's verdict (2026-11-18) |
| [0007g](archive/0007g-scoped-engineering-chat.md) | Scoped engineering conversation | [receipt](../evidence/goal-0007g-scoped-engineering-chat-2026-11-17.md) | Merged & archived at owner's verdict (2026-11-18) |
| [0007h](archive/0007h-goal-attention-workspace.md) | Goal & attention workspace | [receipt](../evidence/goal-0007h-goal-attention-workspace-2026-11-17.md) | Merged & archived at owner's verdict (2026-11-18) |
| [0007i](archive/0007i-portal-cutover.md) | Real-time Portal cutover & receipt | [series](../evidence/goal-0007i-portal-cutover-series-receipt-2026-11-17.md) | **Accepted by owner** (wxxb789, 2026-11-18); compose/`pwsh` limits stand |

### Model-independent quality (0008), Achieve (0009), Refactor (0010)

| Goal | Outcome | Evidence | Status & owner verdict |
| --- | --- | --- | --- |
| [0008a](archive/0008a-auditable-acceptance-workflow.md) | Auditable acceptance workflow | [receipt](../evidence/goal-0008a-auditable-acceptance-workflow-2026-11-15.md) | Archived; runner in [`docs/evaluations/model-routing/`](../evaluations/model-routing/README.md) |
| [0008b](archive/0008b-go-model-routing.md) | Go model routing evidence | [receipt](../evidence/goal-0008b-go-model-routing-2026-11-17.md) | **Accepted by owner** (wxxb789, 2026-11-18); class-B finding fixed by #56 |
| [0008c](archive/0008c-elixir-model-routing.md) | Elixir model routing evidence | [receipt](../evidence/goal-0008c-elixir-model-routing-2026-11-17.md) | Produced and awaiting owner's verdict |
| [0008d](archive/0008d-typescript-model-routing.md) | TS routing & 0008 series receipt | [closure](../evidence/goal-0008d-typescript-model-routing-2026-11-17.md), [series](../evidence/goal-0008d-series-release-receipt-2026-11-17.md) | **Accepted by owner** (wxxb789, 2026-11-17); strong-only, recorded limits |
| [0009](archive/0009-achieve-contract-amendments.md) | Achieve amendments A/B/C | [receipt](../evidence/goal-0009-achieve-contract-amendments-2026-11-15.md) | **Accepted by owner** (wxxb789, 2026-11-17) |
| [0010](archive/0010-refactor-program.md) | Whole-repo refactor program | [closure](../evidence/0010-refactor-program-closure-2026-12-01.md) | **Archived 2026-12-02** with owner's verdict; carries in `docs/TODO.md` |
