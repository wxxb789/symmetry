# Goals Index

Read [fixed design](../design/README.md) and root `AGENTS.md` before executing.
Goal payloads define completion, not implementation plans; a listed dependency is
a prerequisite for starting, never permission to merge a partial or broken state.

- **Next unsuffixed goal number:** `0052`. [0050](0050-decouple-gdd-and-plugins.md) and [0051](0051-project-context-and-memory.md) are proposed in the [open queue](#open-goals).
  The [open queue](#open-goals) holds the deferred, unnumbered `0042` replacement model. The
  [archived execution lifecycle queue](#execution-lifecycle-queue) records D0–D9 and the delivered
  goals. [0045](archive/0045-default-deny-drain-with-operator-recovery.md) was withdrawn, not achieved.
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
  Claude Code, GitHub Copilot CLI, OmO `oh-my-openagent`, OpenCode V2); OpenCode V1.x is skipped (no V1 adapter).
  Symmetry v2 retires exact executable SHA-256 promotion gates: probes report an honest runtime
  Capability Matrix, and a `--help`/semver observation is discovery, never sandbox proof.
- **v2 wire and auth cutover:** `contracts/spec/*.tsp` (TypeSpec, compiling to OpenAPI 3.1,
  JSON Schema Draft 2020-12, `protocol-manifest.json`, and `errors.json`) plus the strict raw-JSON scanner are
  the only binding wire protocol. Authentication is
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
- **Architecture deepening & TypeSpec seam boundaries (`0024`–`0031`):** Governed by
  [architecture-refactor-v2.md](../design/architecture-refactor-v2.md), [GLOSSARY.md](../../GLOSSARY.md),
  and ADRs `0001`–`0003`. TypeSpec (`contracts/spec/*.tsp`) becomes the single authoritative
  **Protocol Contract** natively compiling to OpenAPI 3.1, JSON Schema Draft 2020-12 (Elixir `jsv`,
  Go `santhosh-tekuri/jsonschema/v6`, Bun/TS `Ajv2020` with format assertions; browser SPA uses
  compile-time zero-`eval` generated validators), `protocol-manifest.json`, and `errors.json`;
  all non-Elixir/non-Go scripts, configs, and tests move to strict TypeScript on Bun/pnpm with zero
  `.js`/`.mjs`/`.cjs` files and zero `npm` CLI invocations; clean-break rapid development (no
  backward-compatibility shims or multi-version projections); refactoring (`0027`–`0030`) stays
  orthogonal to new external CLI integration, with GitHub Copilot CLI (`copilot`) shipping in its
  own dedicated feature goal (`0031`) alongside unified `claude_code`.
- **Protocol simplification & formal verification (`0032`, `0033a`–`0034e`):** Governed by the
  [Enduring Design Principles](../design/README.md#enduring-design-principles) and
  [architecture-refactor-v2.md §5](../design/architecture-refactor-v2.md#5-protocol-simplification--formal-verification-00320034).
  Quint/TLC is limited to the Run Fence and release seam; the browser and collaboration ledger are outside the models.
  Locks and stateful channel sessions stay where they are simpler and safer, and duplicated paths go.
  Quint runs only under `bun run .harness/check.ts --group formal` and `.github/workflows/formal.yml`
  (manual and release-time), never in per-PR `ci.yml` or shipping artifacts.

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
| 0020–0023 | Cloud PG 18, Multi-Mode Docker/Solo, Traefik v3 & Kubernetes Helm (`0020` → `0021` → `0022` → `0023`) | `0020` archived 2026-12-12 (`VERDICT: APPROVED`, 0 blocking); `0021` archived 2026-12-12 (independent Opus 5.5 review `VERDICT: APPROVED`, 0 blocking; Codex P2 resolved); `0022` archived 2026-12-12 (Stage 3 `CHANGES_REQUESTED` on tailnet issuance plus Codex P1s, all fixed); `0023` archived 2026-12-12 (Stage 3 `CHANGES_REQUESTED`: 1 P1 + 5 P2, also flagged by Codex, all fixed; CI 8/8) |
| 0024–0031 | Architecture Deepening & TypeSpec Protocol Seam (`0024` → (`0025` → `0026`) ∥ (`0027` → `0028` → `0029` → `0030` → `0031`)) | All 8 archived 2026-12-13/14 (TypeSpec seam, Elixir track, Go track & Copilot CLI complete; all Neon `APPROVED`, 0 findings) |
| 0032–0033 | Protocol simplification and Run Fence verification (`0032` → `0033a` → `0033b`) | Archived; `0033c` superseded by the narrower M7 contract |
| 0034 | Executable collaboration coverage (`0034a` → `0034b` → `0034c` → `0034d` → `0034e`) | Completed in #473/#476/#477/#478/#479; no new formal models |
| 0035 | Legacy-Fleet Compatibility Bridge (`0035a` → `0035b`) | [0035a](archive/0035a-legacy-fleet-control-drain-and-inventory.md) shipped in #446 and [0035b](archive/0035b-legacy-fleet-attestation-cutover-gate-and-rehearsal.md) in #447 without #444; the bridge was retired in [#497](https://github.com/wxxb789/symmetry/pull/497) |
| 0036–0043 | Formal-gate and release-seam migration (M1–M8, prerequisites below) | M1–M8 completed |
| 0046–0049 | [Control–daemon execution lifecycle](#execution-lifecycle-queue) | `0046`, `0047a`, `0047b`, `0047c`, `0048a`, `0048b`, `0048c`, `0049a`, `0049b`, `0049c`, and `0040` completed |

## Open Goals

[0050](0050-decouple-gdd-and-plugins.md) is proposed under the accepted
[ADR-0007](../adr/0007-teamwork-core-and-automation-plugins.md), and [0051](0051-project-context-and-memory.md) under
[ADR-0008](../adr/0008-project-context-and-memory.md); they run in parallel. The `0042` replacement is deferred under ADR-0007 D6;
any new slice has a maximum 24h full cycle. This queue does not start any delivery.

| Proposal | Scope | Prerequisite | Status |
| --- | --- | --- | --- |
| [0050](0050-decouple-gdd-and-plugins.md) | Decouple the teamwork core from GDD and automation: core owns its outbox replay, Mode 2 deleted, GDD reduced to an autonomy grant, PR review moved to `plugins/pr-review` | [ADR-0007](../adr/0007-teamwork-core-and-automation-plugins.md) accepted | `proposed` |
| [0051](0051-project-context-and-memory.md) | Project context: project and repository creation, `PROJECT.md` brief revisions, team and project memory layers rendered as `MEMORY.md`, delivered frozen per native agent session | [ADR-0008](../adr/0008-project-context-and-memory.md) accepted | `proposed` |
| `0042` replacement (not yet numbered) | Two Runs, one worktree, Reserve before Admit, End/Expire/Forfeit, fallible evidence; prove eventual end and free under fair delivery/reaper/forfeit | [0049c](archive/0049c-derived-pause-and-drain.md) and revalidation against the shipped protocol tables | `deferred` (ADR-0007 D6: no goal exists only to add formal models) |

The [archived 0008c result](archive/0008c-elixir-model-routing.md) still awaits the owner's verdict.
Its archived status is not an acceptance or a request to restart delivery.

## Archived Collaboration and Migration Goals

Governed by [architecture-refactor-v2.md §5](../design/architecture-refactor-v2.md#5-protocol-simplification--formal-verification-00320034)
and [ADR-0004](../adr/0004-structured-gate-evidence.md).

| Goal | Outcome | Prerequisite | Status |
| --- | --- | --- | --- |
| [0034a](archive/0034a-quint-steer-settlement-and-causal-freshness.md) | Executable steer settlement, causal freshness (I3), held-draft, and command idempotency coverage | `0033b` accepted | Completed in #473 |
| [0034b](archive/0034b-quint-epoch-budgets-and-termination-bound.md) | Collaboration ledger II: human and zero-hop automation epochs, explicit Thread targeting, `wake` XOR `steer` per initial target, and the hop-budget termination bound (I2) | `0034a` accepted | Completed in #476 |
| [0034c](archive/0034c-quint-room-sync-and-redaction-non-leakage.md) | Collaboration ledger III: contiguous room sync with Sequence Tombstones and redaction non-leakage across every Control response | `0034b` accepted | Completed in #477 |
| [0034d](archive/0034d-quint-driver-seat-and-gdd-stage-intents.md) | Driver CAS and single-effect GDD intents; writer cases are SQL-bound | `0034c` accepted | Completed in #478 |
| [0034e](archive/0034e-quint-snapshot-relay-handoff.md) | Snapshot Relay handoff on SQL-bound tasks; real Bind coverage follows in `0047b` | `0034d` accepted | Completed in #479 |
| [0036 (M1)](archive/0036-structured-formal-gate.md) | Structured formal verdicts on Linux and Windows | M0 | Completed in #467 |
| [0037 (M2)](archive/0037-checker-trace-conformance.md) | TLC trace replay and injectable test clock | M1 | Completed in #470 |
| [0038 (M3)](archive/0038-run-fence-production-semantics.md) | Shared lease boundary and production-faithful Run Fence | M2 | Completed in #471 |
| [0039 (M4)](archive/0039-immutable-run-stops.md) | Immutable Control stops, evidence-only backfill, launch-bound pause; same-Run relaunch and unbound pause wedge are known defects | M3 | Completed in #472 |
| [0040 (M5)](archive/0040-one-wire-stop-proof.md) | One four-field StopProof, on the `0049b` head | `0049b` prerequisites and same authorized wire bump | Completed in [#493](https://github.com/wxxb789/symmetry/pull/493) |
| [0041 (M6)](archive/0041-structural-drain-and-outbox-sequence.md) | Monotonic daemon outbox sequence and forward-only replay | M4 | Completed in #474 |
| [0042 (M7)](archive/0042-release-seam-model.md) | Bounded historical release, replay, and ACK liveness model; not the wire contract | M3, M4, M6 | Completed in #475; any replacement is a separate goal |
| [0043 (M8)](archive/0043-retire-cutover-bridge.md) | Retire one-time bridge/WAL parser and upgrade rehearsal on fresh install; keep immutable stop evidence and derived predicates | Owner decision e5154 (fresh install) | Completed in [#497](https://github.com/wxxb789/symmetry/pull/497) |
| [0044](archive/0044-reconcile-historical-run-stops.md) | D8 append-only stop evidence set and retirement of old proof stores | M4 and lifted D0 freeze | Completed in [#489](https://github.com/wxxb789/symmetry/pull/489) |

### Execution lifecycle queue

The [Control–daemon execution protocol](../../contracts/protocol.md) records shipped semantics and
planned activation. Cross-boundary goals cite and update the sections they change.

**Historical D0 freeze (owner decision 2026-12-25):** Until `0046` landed, protocol-touching goals
and new Run/claim work (`0040`, `0044`, extensions to `0042` or `0034e` included) could not start.
Only the `0047` track could run in parallel with `0046`. A completed goal is not reopened.
See [ADR-0005](../adr/0005-control-daemon-execution-lifecycle.md)
and the [analysis and probe evidence](../evidence/symmetry-protocol-analysis-2026-12-25.md).

Completed order: `0046` ∥ (`0047a` → `0047b` → `0047c`), then `0048a` → `0048b` → `0048c`, then
`0049a` → (`0049b` + `0040`, one cutover) → `0049c`. `0044` landed after the freeze and before
`0049b`. Any replacement for `0042` is a separate proposal in the [open queue](#open-goals).

| Goal | One-line scope | Prerequisite | Status |
| --- | --- | --- | --- |
| [0046](archive/0046-written-protocol-and-conformance.md) | Written protocol, TypeSpec transition/key coverage and executable conformance | `0039`, `0041` | Completed in #481 |
| [0047a](archive/0047a-reject-unbound-writers.md) | D7 interim `binding_required` and new-task pause regression | `0039`; parallel with `0046` | Completed in #482 |
| [0047b](archive/0047b-explicit-worktree-binding.md) | Driver-consented Bind and real admitted writer/Relay coverage | `0047a`, `0034e` | Completed in [#484](https://github.com/wxxb789/symmetry/pull/484) |
| [0047c](archive/0047c-one-launch-per-run.md) | Reject same-Run reacquisition and remove legacy launch/claim/release CLI | `0047b`, `0039` | Completed in [#487](https://github.com/wxxb789/symmetry/pull/487) |
| [0048a](archive/0048a-settle-interactive-and-switch-runs.md) | Durable interactive End and atomic switch-source Stop/End; terminal request states | `0046`, `0047c`, and Bind conformance | Completed in [#488](https://github.com/wxxb789/symmetry/pull/488) |
| [0048b](archive/0048b-renew-and-expire-runs.md) | Supervisor Renew and Oban grace-expiry settlement | `0048a` | Completed in [#490](https://github.com/wxxb789/symmetry/pull/490) |
| [0048c](archive/0048c-forfeit-lost-instance.md) | Authorized Forfeit of a revoked or lost instance without fake stop proof | `0048b` | Completed in [#491](https://github.com/wxxb789/symmetry/pull/491) |
| [0049a](archive/0049a-replay-turn-start-and-publish.md) | Journaled Start/Publish/Hold with immutable replay | `0048c`, `0041` | Completed in [#492](https://github.com/wxxb789/symmetry/pull/492) |
| [0049b](archive/0049b-writer-occupancy-and-admission.md) + [0040](archive/0040-one-wire-stop-proof.md) | Reserve before replayable Admit; slim fence, WaitStopped proof and separate NoLaunchStop in one wire bump | `0049a`, `0044`, and cutover authorization | Completed in [#493](https://github.com/wxxb789/symmetry/pull/493) |
| [0049c](archive/0049c-derived-pause-and-drain.md) | Fact-derived pause/drain, history retirement and heartbeat reconciliation | `0049b` + `0040`, `0044` | Completed in [#494](https://github.com/wxxb789/symmetry/pull/494) |

### Superseded (`0033`, `0033c`, `0034`)

| Goal | Replaced by | Status |
| --- | --- | --- |
| [0033](archive/0033-quint-run-fence-writer-lock-and-agent-switch.md) | `0033a`–`0033b`, then M7 | **Superseded**; the combined run-authority scope was replaced by D1 |
| [0033c](archive/0033c-quint-writer-lock-and-agent-switch.md) | M7 | **Superseded 2026-12-24**, owner decision e4947 recorded in [#466](https://github.com/wxxb789/symmetry/pull/466) |
| [0034](archive/0034-quint-collaboration-ledger-and-room-sync.md) | `0034a`–`0034e` | **Superseded**; replacement goals use executable tests, not new formal models |

### Withdrawn

| Goal | Status & owner verdict |
| --- | --- |
| [0045](archive/0045-default-deny-drain-with-operator-recovery.md) | **Withdrawn 2026-12-28 (not achieved)**; owner decision e5169 (Orca item 197). [#497](https://github.com/wxxb789/symmetry/pull/497) retired the only Control drain; keep the `0049c` diagnostic views and existing settlement and recovery paths. |

### Archived (`0024`–`0033b`)

| Goal | Outcome | Evidence | Status & owner verdict |
| --- | --- | --- | --- |
| [0024](archive/0024-typespec-protocol-seam-and-ts-tooling.md) | TypeSpec single-source **Protocol Contract** (`contracts/spec/*.tsp`), OpenAPI 3.1 + closed Draft 2020-12 (`jsv`/`jsonschema/v6`/Bun `Ajv2020` with format assertions + zero-`eval` SPA validators) + `protocol-manifest.json` + `errors.json`, lockstep `claude_code` + DB migration / `protocol_version` / `runtime_epoch` alignment, and zero-JS / zero-`npm` CLI cutover | Goal 0024 pull request (gates and CI recorded there) | **Archived 2026-12-13**; independent Gemini 4 Neon Stage 3 R1 `CHANGES_REQUESTED` (4 P1 + 7 P2 + 2 P3) fixed; R2 `VERDICT: APPROVED` (0 P0/P1/P2/P3) |
| [0025](archive/0025-elixir-protocol-adapter-schemas-and-tasks.md) | Single Elixir `SymmetryControlWeb.Protocol` & `WireErrors` adapter (zero `decode_map`, `:test` response assertions across all controllers/channels, view-ready `allowed_actions` `can_takeover`), typed core Ecto schemas, unified `Tasks.create!/2`, and sole `Gdd.Intents.record_receipt/3` path | Goal 0025 pull request (gates and CI recorded there) | **Archived 2026-12-13**; independent Gemini 4 Neon Stage 3 R1 (2 P1 + 4 P2 + 2 P3) & R2 (3 P2 + 1 P3) fixed; R3 `VERDICT: APPROVED` (0 P0/P1/P2/P3) |
| [0026](archive/0026-elixir-fence-writerlock-and-command-pipeline.md) | Single 6-tuple `Execution.Fence` (`:mutate` `FOR UPDATE` + `:stream_verify` `FOR KEY SHARE`), sole `Worktrees.WriterLock`, deep `Workrooms.Command` pipeline + PubSub `Notify`, and dissolution of `Workrooms.Support` & pass-through facades | Goal 0026 pull request (gates and CI recorded there) | **Archived 2026-12-13**; independent Gemini 4 Neon Stage 3 R1 `CHANGES_REQUESTED` (2 P1 + 2 P2 + 1 P3) fixed; R2 verified all 5 functional fixes (only 1 P3 stale docstring fixed before archive) |
| [0027](archive/0027-go-transport-phx-and-durability-phase1.md) | Consolidated typed `internal/control` + `ContractFakeControl` + single `ProtocolError`, isolated `internal/phx` Phoenix V2 session (typed `run:chunk`/`run:turn_started`/`run:diff_update`/`steer/unapplied` senders), single `internal/oslock`, and SQLite WAL `_txlock=immediate` hygiene | Goal 0027 pull request (gates and CI recorded there) | **Archived 2026-12-13**; independent Gemini 4 Neon Stage 3 R1 `CHANGES_REQUESTED` (2 P1 + 3 P2 + 1 P3) fixed; R2 `VERDICT: APPROVED` (0 P0/P1/P2/P3) |
| [0028](archive/0028-go-harness-adapters-and-supervise.md) | Behavior-preserving refactor unifying all 8 existing CLIs under `internal/harness/<kind>` **Harness Adapter** registry (`ParseStreamEvent`, `internal/tomlsubset`) and single `internal/supervise.Run` lifecycle + non-blocking live workroom emitter draining `cmd/symmetryd/` | Goal 0028 pull request (gates and CI recorded there) | **Archived 2026-12-13**; independent Gemini 4 Neon Stage 3 R1 `CHANGES_REQUESTED` (2 P1 + 3 P2 + 1 P3) fixed; R2 `VERDICT: APPROVED` (0 P0/P1/P2/P3) |
| [0029](archive/0029-go-collector-decoder-split.md) | Pure record-scoped `RecordDecoder` seam, engine-owned `Defer/Flush` + `SnapshotSource` (proven on Codex & `opencode_sqlite`), fallible scrubbing with single-record quarantine, explicit `PollBudget`, and adapter co-location | Goal 0029 pull request (gates and CI recorded there) | **Archived 2026-12-13**; independent Gemini 4 Neon Stage 3 R1 `CHANGES_REQUESTED` (1 P1 + 2 P2 + 1 P3) fixed; R2 `VERDICT: APPROVED` (0 P0/P1/P2/P3) |
| [0030](archive/0030-resident-daemon-and-local-ipc.md) | Single resident `symmetryd serve` owner absorbing `collector.db` into unified `state.db` over owner-only `0600` UDS / hardened Windows Named Pipe IPC, thin CLI subcommands, and deletion of `scrub_custody` & cross-process locks | Goal 0030 pull request (gates and CI recorded there) | **Archived 2026-12-14**; independent Gemini 4 Neon Stage 3 R1 `CHANGES_REQUESTED` (1 P1 + 3 P2 + 1 P3) fixed; R2 `VERDICT: APPROVED` (0 P0/P1/P2/P3) |
| [0031](archive/0031-github-copilot-cli-adapter-and-collector.md) | Dedicated feature goal shipping first-class GitHub Copilot CLI (`copilot`) **Harness Adapter**, ACP/JSONL execution, managed MCP projection, and `events.jsonl` transcript collector as a single self-contained package proving the deepened seams | Goal 0031 pull request (gates and CI recorded there) | **Archived 2026-12-14**; independent Gemini 4 Neon Stage 3 R1 (1 P1 + 2 P2 + 1 P3) & R2 (1 P2) fixed; R3 `VERDICT: APPROVED` (0 P0/P1/P2/P3) |
| [0032](archive/0032-protocol-single-path-and-thin-browser-projection.md) | One canonical path and vocabulary per protocol transition (steer outcomes only over HTTP, retiring daemon `run:turn_started`, `run:diff_update` / `room:diff_updated`, and browser WS twins of HTTP commands), write-incremented room `state_version` replacing the read-path advisory lock, per-turn preview authorization replacing `ChunkTracker`, single-watermark thin browser projection, and typed `RoomEvent`/`RunCommand`/`RoomStateUpdated`/reply carriers | Goal 0032 pull request (gates and CI recorded there) | **Archived 2026-12-19**; independent Opus 5.5 R1 (4 P1 + 4 P2 + 6 P3) & R2 (1 P2 + 3 P3) fixed; R3 `VERDICT: APPROVED` (0 P0/P1/P2; 4 P3 noted) |
| [0033a](archive/0033a-quint-formal-gate-and-run-fence.md) | Quint formal gate (`--group formal`, pinned Quint 0.35.0 + Temurin JDK 25, manual `.github/workflows/formal.yml` outside `ci.yml`) proven on the Run Fence: exhaustive TLC with `CHECK_DEADLOCK TRUE` across 10 safety invariants, 11 seeded reachability witnesses with canonical ITF traces, 13 seeded mutants, and 16 must-fail fixtures | Goal 0033a pull request (gates, CI & `formal.yml` recorded there) | **Archived 2026-12-19**; independent Opus 5.5 R1 (2 P1 + 8 P2 + 9 P3) & R2 (2 P1 + 1 P2 + 5 P3) fixed; R3 `VERDICT: APPROVED` (0 P0/P1/P2; 4 P3 noted/addressed) |
| [0033b](archive/0033b-quint-run-fence-conformance-and-release-gate.md) | Run Fence conformance replay (`control/test/run_fence_conformance_test.exs`, 306 LOC `<= 400`) replaying all 11 witness ITF traces through `Admission.admit_next/3`, `Runs.record_progress/3`, `Runs.settle_terminal/4`, and `Accounts.revoke_instance/2` on PG 18 with must-fail cases, `Fence` `FOR SHARE` revocation serialization, `release.yml` calling `formal.yml` (gating `containers` and `publish`), and `--group containers` streaming tar inspection proving built control/daemon/solo images free of `java` and Quint | Goal 0033b pull request (gates, CI & `formal.yml` recorded there) | **Archived 2026-12-19**; independent Gemini 4 Neon R1 (2 P1 + 3 P2 + 3 P3) -> R2 `APPROVED` + GPT-6.2-Sol R1/R2 (2 P2 + 2 P3) -> R3 `VERDICT: APPROVED` (0 P0/P1/P2; `m365/claude-opus-5.5` HTTP 400 upstream outage documented) |

## Cloud & Deployment Goals (`0020`–`0023`)

### Archived

| Goal | Outcome | Evidence | Status & owner verdict |
| --- | --- | --- | --- |
| [0020](archive/0020-cloud-pg18-auth-and-tls.md) | Cloud-managed PostgreSQL 18 TLS (`disable`–`verify-full`, custom CA) and pluggable IAM/token auth across Azure Flexible Server, AWS RDS, GCP Cloud SQL, Alibaba Cloud RDS, and Snowflake Postgres | Goal 0020 pull request (PR #405; gates and CI recorded there) | **Archived 2026-12-12**; independent Opus 5.5 Stage 3 re-review `VERDICT: APPROVED` (0 blocking findings) |
| [0021](archive/0021-multi-mode-docker-and-solo-image.md) | Single-container `symmetry-solo` image (real PostgreSQL 18 + 1 persistent volume; PGlite dropped), solo/bundled-PG/external-PG Compose modes, three-image GHCR release parity and the zero-human solo lifecycle smoke | Goal 0021 pull request (gates and CI recorded there) | **Archived 2026-12-12**; independent Opus 5.5 Stage 3 review `VERDICT: APPROVED` (0 blocking findings); Codex P2 shutdown finding resolved before archival |
| [0022](archive/0022-traefik-v3-gateway-and-layered-compose.md) | Default Traefik v3 (`v3.8.2`) production gateway with four `SYMMETRY_TLS_MODE` sources (`custom-cert`, `acme-http`, `acme-dns`, host-daemon `tailscale`), clean BYO reverse-proxy opt-out (`127.0.0.1:4000` + `SYMMETRY_WEBHOOK_TRUSTED_PROXIES`), `compose.byo-proxy.yaml` layering and the zero-human Traefik container checks | Goal 0022 pull request (PR #408; gates and CI recorded there) | **Archived 2026-12-12**; independent Opus 5.5 Stage 3 review `CHANGES_REQUESTED` (P1 tailnet issuance + 3 P2 + 6 P3) and two Codex P1 threads on the same bug were fixed before archival |
| [0023](archive/0023-kubernetes-helm-deployment-readiness.md) | Lightweight cloud-agnostic Helm chart (`deploy/helm/symmetry/`) for AKS/EKS/GKE/ACK (migration Job, `/healthz/live` & `/healthz/ready`, `dns_cluster` headless Service, standard `Ingress`, workload-identity/sidecar hooks) + automated `.harness/` lint/template/policy checks | Goal 0023 pull request (PR #409; CI 8/8 and gates recorded there) | **Archived 2026-12-12**; independent Opus 5.5 Stage 3 review `CHANGES_REQUESTED` (P1 migration-hook deadlock + 5 P2; Codex flagged P1-1/P2-5) fixed on the same branch before archival |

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
