# Goal 0035b — Legacy-Fleet Compatibility Bridge II: Read-Only Daemon Attestation, Cutover Gate, Full Upgrade Rehearsal & Runbooks

Status: completed in [#447](https://github.com/wxxb789/symmetry/pull/447); bridge retired by
[0043](0043-retire-cutover-bridge.md) ([#497](https://github.com/wxxb789/symmetry/pull/497)).
Sizing: cohesive

Shipped in [PR #447](https://github.com/wxxb789/symmetry/pull/447). This is a historical bridge contract, not authority to land or deploy #444. [M8](0043-retire-cutover-bridge.md) retired its pinned rehearsal in [#497](https://github.com/wxxb789/symmetry/pull/497).

## Context & Purpose

Goal `0035a` established Control-side durable selective drain and an authoritative, unpaginated, multi-team affected-fleet inventory while preserving the legacy `last_stop_proof` release format. Control alone still cannot observe machine-local SQLite state on daemon hosts (`worktree_releases`, `local_worktree_locks`, `outbox`, `enrollment.scope`) — and `e4105` proved that running `symmetryd recover` before inspecting SQLite can silently clear `worktree_releases` and `local_worktree_locks` via `AdoptEnrollmentScope` when `scope` is empty or mismatched, while `symmetryd recover` exiting `0` does not prove `local_worktree_locks` is empty.

This second goal (`0035b`) completes the legacy-fleet compatibility bridge by delivering:
1. Read-only, non-destructive, WAL-aware daemon attestation bound to an active Control drain epoch;
2. A fail-closed fleet cutover gate that verifies complete coverage of Control's authoritative inventory, zero Control residuals, zero daemon residuals, and invalidation on any daemon restart or state change between readiness and cutover;
3. An automated, isolated, end-to-end multi-daemon upgrade rehearsal proving the complete path from **actual legacy binaries** (built from the pre-bridge commit) → **compatible bridge** (`0035a` + `0035b`) → **envelope-format candidate** (isolated test build of pinned PR `#444` head `4c1f521f826182fd1c37d63316d984157e4d7db2`, without editing or pushing `#444`); and
4. Verified operator runbooks closing all three `e4105` independent review findings.

Governing documents:
- [Symmetry v2 Core Design](../../design/README.md) ([Enduring Design Principles](../../design/README.md#enduring-design-principles) and [§6 Clean-Break Maintenance Cutover Fence](../../design/README.md#6-clean-break-maintenance-cutover-fence-v1--v2))
- [Collaboration & Context](../../design/collaboration-and-context.md) (§3.2 physical worktree locking, §6.2 Agent Switch)
- [Quality Gates](../../design/quality.md), [Domain Glossary](../../../GLOSSARY.md), [ADR-0001](../../adr/0001-typespec-protocol-seam.md), [ADR-0002](../../adr/0002-resident-daemon-local-ipc.md), [ADR-0003](../../adr/0003-typescript-only-bun-pnpm-tooling.md)

**Prerequisite:** Goal `0035a` accepted and merged on `main`. PR `#444` (`0033c`) remains frozen in Draft at `4c1f521f826182fd1c37d63316d984157e4d7db2` and is used strictly as an isolated read-only test-build target in the upgrade rehearsal.

## Intended Advance

1. **Read-only, non-destructive, WAL-aware daemon attestation:** A `symmetryd` read-only attestation surface that inspects an existing legacy or bridge `state.db` **including committed but uncheckpointed SQLite WAL frames**, without opening a write transaction, without migrating legacy schema, and without invoking `AdoptEnrollmentScope`, verifying `enrollment` (`id = 1`, `instance_id`, `control_url`, `scope == EnrollmentScope(control_url, instance_id)`), resident `serve` stopped, zero unacknowledged or evidence-pending `worktree_releases`, zero `local_worktree_locks` (reporting `launch_state` and `state` on failure), and zero unacknowledged `outbox` entries, bound to the active Control `drain_id` and recording tamper-evident DB state metadata/fingerprints so post-attestation restarts or state mutations are detected.
2. **Fail-closed fleet cutover gate:** A mechanical readiness/cutover verifier combining Control's live active drain + authoritative inventory (from `0035a`) with every host's read-only attestation, rejecting any pending, offline, missing, unknown, wrong-scope, wrong-drain-epoch, stale, or post-attestation-mutated/restarted daemon without mutating or discarding any receipt evidence.
3. **Full isolated multi-daemon upgrade rehearsal (`legacy → bridge → #444 candidate`):** Automated end-to-end test proving multiple real `symmetryd` daemons, real PostgreSQL 18, and real committed-but-uncheckpointed SQLite WAL through: legacy operation → upgrade to bridge (`0035a`+`0035b`) → durable drain (persisting across Control restart) → negative controls → clean drain & attestation → state-change/restart invalidation check → upgrade to isolated `#444` candidate (`4c1f521f826182fd1c37d63316d984157e4d7db2`) on the same PostgreSQL 18 database → post-upgrade fail-closed rejection of pre-existing bare `last_stop_proof` (`409 worktree_claim_conflict`, row unchanged) and `200` exact idempotent replay for current-format `{run_id, fence, stop_proof}` envelopes.
4. **Verified operator runbooks incorporating all three `e4105` review findings:** Updated `docs/runbooks/deployment.md`, `docs/runbooks/kubernetes.md`, and `docs/runbooks/symmetryd-onboarding.md` with pre-`recover` read-only SQLite `scope` checks, inline Solo §4 cutover warning before stop/up commands, `launch_state` + `state` lock diagnostics, verified source links, and explicit hard-stop rules for offline/unknown/unverifiable hosts.

## Material Scope, Constraints & Assumptions

- **Zero modification of PR `#444`:** The rehearsal builds/runs the envelope-format candidate from pinned commit `4c1f521f826182fd1c37d63316d984157e4d7db2` (or an isolated detached checkout/export in `$TEMP`) strictly as a test fixture; PR `#444`'s branch and commit are never edited, rebased, pushed, or merged during `0035b`.
- **Preservation of legacy bridge contract:** On `0035b`'s own branch, Control still preserves the legacy `last_stop_proof` release format and authenticated in-flight settlement; no fallback accepting unauthenticated bare receipts is ever added to the post-format-change candidate.
- **Strict non-destructive read-only SQLite semantics:** Read-only attestation must work on legacy `state.db` files created by actual pre-bridge `symmetryd` binaries **without** altering SQLite schema, deleting rows, touching `enrollment.scope`, or checkpointing away evidence.
- **No unknown-host promises & no production access:** Offline, unknown, unreachable, or unattributed hosts must always fail closed. No production access, real deployment, tags, release publishing, or `0034a` work.
- **Carry-in acceptance map from `e4105` reviews:**
  1. Pre-`recover` read-only SQLite `scope` verification before any `symmetryd recover` invocation (M365 Sol P2).
  2. Inline Solo §4 cutover notice placed **before** `docker compose stop` / image-upgrade commands in `docs/runbooks/deployment.md` (M365 Sol P2).
  3. `launch_state` alongside `state` in SQLite `local_worktree_locks` diagnostics/queries plus accurate source-line citations across `deployment.md`, `kubernetes.md`, and `symmetryd-onboarding.md` (Neon high P2 + P3s).

## Done when

The run is complete when all of the following are demonstrated on the exact final commit on isolated local/CI test infrastructure (real PostgreSQL 18 + real `symmetryd` binaries + real SQLite WAL; zero production access), with exact commands, commit SHA, toolchain versions, and observed pass/fail outputs recorded in the final report:

1. **Read-only, non-destructive, WAL-aware daemon attestation passes all positive and must-fail checks.**
   - Tested against SQLite databases created by an **actual legacy `symmetryd` binary** (built from the pre-bridge baseline commit) as well as bridge binaries.
   - Succeeds (`exit 0`, structured machine-readable attestation bound to `instance_id`, `control_url`, `scope`, `drain_id`, DB state fingerprint, and zero blocker counts) **only** when `enrollment` (`id = 1`) has verified non-empty `scope == EnrollmentScope(control_url, instance_id)`, resident `serve` is stopped, `worktree_releases` has zero unacknowledged or evidence-pending rows, `local_worktree_locks` has zero rows, and `outbox` has zero unacknowledged rows.
   - **Committed-but-uncheckpointed WAL test:** A pending release or writer lock committed inside `state.db-wal` (explicitly verified not yet checkpointed into the main `state.db` file) is observed by the read-only attestor and causes fail-closed rejection (`non-zero` exit).
   - **Must-fail negative controls (every single one exits non-zero, reports the exact blocker reason, and proves zero DB mutation / zero deleted rows / unchanged `enrollment.scope`):**
     - Unacknowledged `worktree_releases` row (`acknowledged_at IS NULL`),
     - Evidence-pending `worktree_releases` row (`ready_for_release = 0`),
     - Lock-only state (`local_worktree_locks` row present with **no** `worktree_releases` row; output reports both `launch_state` and `state`),
     - Unacknowledged `outbox` row (`acked_at IS NULL`, e.g., pending Agent Switch receipt),
     - Empty `enrollment.scope` (`""`) or mismatched `enrollment.scope` (wrong `instance_id` or `control_url`),
     - Missing, unreadable, or corrupt `state.db`,
     - Resident `symmetryd serve` still running against that `state.db`.
2. **Fail-closed fleet cutover gate enforces complete coverage and invalidates stale or post-readiness mutated state.**
   - Gate requires an active Control drain epoch, zero Control residuals, and a valid attestation for **every** instance in Control's authoritative inventory.
   - **Must-fail negative controls (every one fails closed with non-zero exit and preserves all receipt/lock evidence):**
     - Pending release or active lock on any daemon,
     - Offline / missing attestation for any daemon in inventory (even when all other daemons are green),
     - Unknown / unattributed attestation (`instance_id` or `control_url` mismatch),
     - Stale attestation bound to a previous or mismatched `drain_id` / drain epoch,
     - Wrong-scope or empty-scope daemon DB,
     - Control-side residual blocker (`owner_run_id`, `fenced_until_stop_of_run_id`, `active_switch_id`, active `runs`, or `pausing_until_stop_of_run_id`) even when daemon attestations are empty,
     - **Post-readiness invalidation control:** after a daemon achieves a passing attestation, either restarting `symmetryd serve` against its `state.db` OR mutating its local SQLite state (e.g., new lock/release/outbox write) OR mutating Control drain state between readiness check and cutover **invalidates the earlier verdict** and blocks cutover on re-verification.
3. **Isolated end-to-end multi-daemon upgrade rehearsal proves `legacy binaries → bridge → pinned #444 candidate`.**
   - Rehearses **>= 3 real daemons** against **real PostgreSQL 18**:
     - **Stage 1 (Legacy baseline):** Actual legacy Control + legacy `symmetryd` binaries create real enrolled instances, worktrees, writer claims, committed-but-uncheckpointed SQLite WAL stop receipts/locks, and a pre-existing bare `worktree_claims.last_stop_proof` row.
     - **Stage 2 (Bridge upgrade & durable drain):** Upgrade Control to the compatible bridge (`0035a`+`0035b`) on the same PostgreSQL 18 database; enter durable drain `D1`; restart bridge Control and confirm `D1` still blocks new admissions/claims/switches/enrollment while allowing legacy daemons to complete authenticated `worktree-claims/release` and outbox recovery.
     - **Stage 3 (Negative controls & drain completion):** Exercise pending, lock-only, offline/missing, unknown, wrong-scope, stale-epoch, and post-readiness restart/state-change invalidation blockers (confirming zero evidence discarded), then complete pre-`recover` scope check + `symmetryd recover` + read-only attestation across all daemons until the cutover gate passes (`3/3` attested, `0` Control residuals, `0` daemon residuals).
     - **Stage 4 (Envelope-format candidate upgrade):** Boot an isolated test build of pinned PR `#444` head `4c1f521f826182fd1c37d63316d984157e4d7db2` against the **same** PostgreSQL 18 database and exit drain:
       - Replaying an exact release against the pre-existing legacy bare `worktree_claims.last_stop_proof` row still fails closed (`409 worktree_claim_conflict` / `:worktree_claim_not_owned`, row unchanged).
       - A new post-upgrade acquire → stop → release stores the authenticated `{run_id, fence, stop_proof}` envelope (`200`), exact idempotent replay returns `200` without mutating the row, and any mismatched fence/proof field returns `409`.
4. **Runbooks close all three `e4105` review findings and match live behavior verbatim.**
   - `docs/runbooks/deployment.md` §4 places the cutover warning inline **before** Solo stop/backup/upgrade commands; §11 / §11.1 documents the verified two-step bridge cutover order with pre-`recover` read-only SQLite `scope` check, `launch_state` + `state` lock inspection, exact source links, and explicit hard-stop rules for offline/unknown/unverifiable hosts.
   - `docs/runbooks/kubernetes.md` and `docs/runbooks/symmetryd-onboarding.md` align cleanly with `deployment.md` §11.1.
   - Every SQL query and CLI command in the updated runbook sections is verified by automated test against live PostgreSQL 18 / SQLite schemas and the real `symmetryd` CLI.
5. **All repository quality gates and formal gate pass on the exact final commit.**
   - `bun run .harness/check.ts --group hygiene`, `--group contracts`, `--group control`, `--group daemon`, `--group daemon-windows` (CI), `--group frontend`, `--group release`, and `--group containers` each exit `0`.
   - Remote CI (`ci.yml`, all 8 jobs) and remote `formal.yml` pass on the exact PR head SHA; every hand-written source file stays `<= 1,000` LOC; PR `#444` remains untouched at `4c1f521f826182fd1c37d63316d984157e4d7db2`.
6. **Escalation and exact-commit report.**
   - Stop and report at once if required toolchains are unavailable, if legacy binaries cannot be built cleanly from the pre-bridge commit, or if any clause conflicts with a fixed design invariant.
   - End with an exact-commit receipt pairing Clauses 1–5 with exact commands, commit SHAs (legacy baseline, bridge HEAD, pinned `#444` candidate `4c1f521f826182fd1c37d63316d984157e4d7db2`), toolchain versions, per-control pass/fail outputs, and disclosed residual limits (no unknown-host guarantee; no production rollout).
