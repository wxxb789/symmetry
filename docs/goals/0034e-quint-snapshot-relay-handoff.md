# Goal 0034e — Quint Collaboration Ledger V: Snapshot Relay Host Handoff

Status: ready

## Context & Purpose

Goals `0033a`–`0033b` proved the locked layer of the Control ⇄ daemon protocol, and Goals `0034a`–`0034d` proved the collaboration ledger: turn rules (`I2`, `I3`), contiguous room sync, redaction non-leakage, the CAS driver seat, and single-effect GDD Stage Intents. The last stateful handoff is the **Snapshot Relay**, which moves a Task's worktree from one Instance to another with the developer's consent. Its silent failures are files moving to a machine that never reserved them, a consent reused for a different snapshot or target, a Task rebinding to a host that does not hold the consented commit, and two hosts writing the same Task after the move.

This goal extends the formal gate to the Snapshot Relay host handoff, so its guarantees are exhaustively model-checked on a bounded configuration, shown non-vacuous, and tied to the real Elixir module, and it closes the formal verification series. It is the last of Goals `0034a`–`0034e`, which together replace the superseded [Goal 0034](archive/0034-quint-collaboration-ledger-and-room-sync.md).

Governing documents:
- [Core Design — Enduring Design Principles](../design/README.md#enduring-design-principles)
- [Architecture Deepening & Protocol Seam §5.2](../design/architecture-refactor-v2.md#52-formal-verification-scope-goals-00330034) (formal scope, toolchain, and CI boundary)
- [Collaboration & Context](../design/collaboration-and-context.md) (§3.2 physical worktree locking, §6.1 Snapshot Relay, §7 transition table)
- [Quality gates](../design/quality.md), [Domain Glossary](../../GLOSSARY.md)

**Prerequisite:** Goal `0034d` accepted (the collaboration-ledger replay file and the formal gate from Goals `0033a`–`0034d` are reused, not rebuilt).

## Intended Advance

1. **Snapshot Relay host handoff:** consent bound to the exact scanned `(candidate_oid, file_manifest_sha256, target_instance_id, expires_at)`; a destination reservation (`consented → reserved → transferred`) before any file moves; the Task host rebinds to the destination only after exact `candidate_oid` readback; the former host is fenced from writing until explicitly re-selected.
2. **Model-to-code conformance** by extending the collaboration-ledger replay file to `Workrooms.SnapshotRelay`, entering through its public functions, on PostgreSQL 18.
3. **A complete series gate:** the combined formal gate covers every specification of Goals `0033a`–`0034e` within `formal.yml`'s declared timeout.

## Material Scope, Constraints & Assumptions

- **Model scope.** Control and the daemons of the two Instances are the actors. The browser is not modeled (Principle 3). Git and file transfer are out of scope: candidate commits and manifests are opaque values, and transfer and readback are abstract events. The **Run Fence** and **Writer Lock**, including relay reservations excluding new writers, appear only as the abstract events already proven in Goals `0033a`–`0033b`.
- **Reuse, do not fork, the gate.** Specifications live under `specs/quint/` and run under the same `bun run .harness/check.ts --group formal`, mutation runner, must-fail fixtures, and `formal.yml`. Each `.qnt` stays `<= 1,000` LOC and each TLC configuration stays tractable.
- **The design is the authority.** When TLC finds a counterexample that the real code also exhibits, fix the code in this goal; never weaken an invariant, narrow the bounds, or drop a transition to obtain a pass.
- **Conformance stays thin.** The single collaboration-ledger replay file under `control/test/` stays `<= 400` LOC across Goals `0034a`–`0034e`. No shadow model, second implementation, or Go/browser replay.

## Done when

The run is complete when all of the following are demonstrated on the exact final commit. Here **the gate** means running `pnpm install --frozen-lockfile` and then `bun run .harness/check.ts --group formal` on a clean clone with only the toolchain `formal.yml` installs.

1. **The complete gate passes from a fresh checkout.** The gate reports `GATE: PASS` for every specification of Goals `0033a`–`0034d` and this goal together, and its output shows `quint typecheck` and `quint test` passing with zero errors and exhaustive `quint verify --backend=tlc` per configuration with zero invariant violations and zero deadlocks other than documented terminal states, reporting generated states, distinct states, search depth, and wall-clock time, with no step cap on safety checks, and naming each invariant of item 2 as checked. The printed bound constants for this goal's configuration include two Instances, a consent that can expire before or during the handoff, a scanned candidate, manifest, or target that can differ from the consented one, re-selection of the former host, and lost, duplicated, reordered, and delayed daemon messages. The final report explains why the configuration exercises every modeled race. After the gate, `git status --porcelain` on the clone is empty.
2. **TLC establishes each safety invariant.** On those bounds:
   - **Snapshot Relay:** no files move before the destination is reserved; the host never rebinds before exact `candidate_oid` readback; consent never applies to a different candidate, manifest, target, or an expired window; the former host never writes after rebinding until re-selected.
   - **Earlier goals:** every invariant of Goals `0033a`–`0034d` still holds.
3. **Every modeled branch is reachable.** `quint run` witnesses with checked-in seeds and fixed step bounds, which the gate fails on if unreached, cover at least relay reservation, rebinding, and former-host fencing; every earlier witness is still reached.
4. **No invariant passes vacuously.** Every invariant in item 2 has a `// mutant:<id>` anchor on the rule it guards. The gate applies each mutant in isolation, requires it to typecheck, checks the targeted invariant with TLC (or, where the final report shows TLC is impractical for that mutant, with `quint run` under a checked-in seed and step bound), and requires a concrete counterexample that names the targeted invariant; a mutant that fails to typecheck, survives, or yields no counterexample for its target fails the gate, while violating further invariants alongside the target is allowed. All earlier mutants still fail closed, and every gate must-fail fixture is still rejected for its intended reason. The gate output and the final report tabulate invariant, mutant, checker, and counterexample depth for every invariant of Goals `0033a`–`0034e`.
5. **The model agrees with the real code.** The checked-in ITF traces are byte-identical to what the gate regenerates. The collaboration-ledger replay file, still one ExUnit file under `control/test/` of `<= 400` LOC, replays every checked-in witness trace of Goals `0034a`–`0034d` and this goal on PostgreSQL 18 and asserts, step by step for this goal's traces, the same accepted or rejected outcome, closed error code, and relay state that the trace records. It runs inside `bun run .harness/check.ts --group control` without Quint or a JVM, beside the still-passing run-authority replay. In the same group, a must-fail case replays a copy of one of this goal's traces with one recorded outcome or relay state altered and requires the replay to fail at exactly that step.
6. **CI and repository gates hold.** `formal.yml` still runs only on `workflow_dispatch` and through `release.yml`, and the complete gate of Goals `0033a`–`0034e` fits within its declared `timeout-minutes` (wall-clock recorded). `ci.yml` still has no Java, Quint, or `formal` job. Every `.qnt` file is `<= 1,000` LOC. `bun run .harness/check.ts --group hygiene`, `--group contracts`, `--group control`, `--group daemon`, `--group frontend`, and `--group release` all report `GATE: PASS`.
7. **Escalation and report.** Stop and report at once if JDK 25, the pinned Quint, PostgreSQL 18, Elixir, Bun, or pnpm is unavailable at the start, or if the gate does not pass on the starting commit. Stop and report, rather than hide it, if TLC cannot finish the stated bounds or finds a counterexample whose fix would change a design invariant. Otherwise take and report reversible defaults. End with a report pairing each item above with the exact command, toolchain versions, bounds, state counts, wall-clock times, and observed output, and listing residual gaps for the whole series (bounded checking only; abstract OS stop events, content tags, provider readback, and file transfer).
