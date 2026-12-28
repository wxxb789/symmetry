# Goal 0028 — Go Harness Adapter Registry & Unified Supervised-Run Lifecycle

Status: archived; completed in [#417](https://github.com/wxxb789/symmetry/pull/417).

## Context & Purpose

`daemon/cmd/symmetryd/` currently holds ~11.9k non-test LOC containing core business orchestration, stream parsing, and four divergent `proc.StartTree` / `WaitStopped` launch sequences (`launch.go`, `workroom.go`, `gdd_executors.go`, switch resume) with three conflicting child-environment builders (`launch.go` leaves VCS tokens untouched while projecting bundles and team credentials; `workroom` and `gdd` strip VCS tokens while skipping bundles and team credentials). Simultaneously, the `harness.Adapter` interface specified in `docs/design/daemon-harness-and-automation.md` §1.2 was never implemented, so adding a single new coding CLI requires editing ~10 files and 14 switch statements, and capability matrices diverge between heartbeat discovery and turn execution. Keeping this goal strictly a behavior-preserving refactor for the 8 existing CLIs isolates lifecycle verification from new external CLI protocol risks (GitHub Copilot CLI ships cleanly in dedicated Goal `0031`).

Governing documents:
- [Core Design — Architecture Deepening & Protocol Seam](../design/architecture-refactor-v2.md)
- [Daemon Harnesses & Automation](../design/daemon-harness-and-automation.md)
- [Domain Glossary](../../GLOSSARY.md)

**Prerequisite:** Goal `0027` accepted.

## Intended Advance

1. **Deep `harness.Adapter` Registry (`daemon/internal/harness/<kind>`):** Implement the unified **Harness Adapter** seam with one package per existing CLI (`claude_code`, `codex`, `omp`, `pi`, `omo`, `opencode`, `dsh`, `antigravity`) behind a single registry table, consolidating probing, single-source honest `Capabilities`, supervised `Start(ctx, StartRequest, EventSink) -> Session` (supporting JSONL streams, JSON-RPC / ACP stdio sessions, and HTTP+SSE), `NativeConfig` projection for `harnesssync`, and `CccDirections` for `agentswitch`.
2. **Single Supervised-Run Lifecycle (`daemon/internal/supervise`):** Unify all four launch paths into `internal/supervise.Run(ctx, Plan) (Outcome, error)` owning writer-claim acquisition, one child-environment and frozen-bundle/credential policy, streaming pre-emission scrubbing, live `run:turn_started` / `run:chunk` / `run:diff_update` emission via Goal `0027`'s `internal/phx` senders, OS `WaitStopped` **Stop Proof**, durable stop receipts, evidence capture, and release replay. Shrink `cmd/symmetryd/` to thin CLI parsing and `Plan` construction.

## Material Scope, Constraints & Assumptions

- Preserve Windows Job Object and POSIX process-group `WaitStopped` barriers, bounded `3s` probe isolation, and zero unattended overwrites of mixed user config files.
- Keep `harness.Adapter` testable via local-substitutable fake CLI helper processes — no live paid LLM credentials required for automated gates.
- Keep refactoring orthogonal to new external CLI integration: collector transcript decoding is scoped to Goal `0029` and new GitHub Copilot CLI support is scoped to dedicated Goal `0031` (leaving `copilot` explicitly fail-closed unimplemented in the registry until `0031`).

## Provisional Basis for Acceptance (Refine Before Activation)

Before activating this goal, inspect Goal `0027`'s `internal/control` and `internal/phx` interfaces and confirm:
- exact child-environment policy for interactive `launch` vs `workroom` vs `gdd` (confirming unified VCS-token stripping rules and when `:instance_local` vs `:team_credential` applies).

Expected completion evidence when activated:
- Zero per-CLI switch statements remain outside `internal/harness/` registry and adapter packages;
- All 8 existing adapters pass shared adapter conformance tests (probe isolation, capability honesty, start/stream/cancel, `WaitStopped` proof, read-only enforcement);
- All four run paths execute exclusively through `internal/supervise.Run` with unified env/bundle/scrub/live-stream/stop-proof tests;
- `cmd/symmetryd/` sheds its orchestration/stream-parsing logic (`<= 1,000 LOC` per file, thin `Plan` builders only);
- `bun run .harness/check.ts --group daemon`, `--group daemon-windows` (on Windows CI), and `--group hygiene` pass green.
