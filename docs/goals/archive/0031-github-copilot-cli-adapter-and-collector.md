# Goal 0031 — First-Class GitHub Copilot CLI (`copilot`) Adapter & Transcript Collector

Status: archived; completed in [#421](https://github.com/wxxb789/symmetry/pull/421).

## Context & Purpose

With the TypeSpec protocol seam (`0024`), unified `harness.Adapter` registry + `internal/supervise` (`0028`), collector `RecordDecoder` + engine-owned `Defer/Flush` (`0029`), and resident `symmetryd serve` (`0030`) all locked in, adding a new first-class coding-agent CLI should require **one self-contained adapter package and one registry registration** with zero edits to orchestration, transport, supervision, or collector engine code.

This goal ships first-class **GitHub Copilot CLI (`copilot`)** support end-to-end — execution, probing, managed MCP/skill projection, and transcript archive collection — serving simultaneously as a high-value product integration and the definitive proof that the deepened daemon seams eliminate multi-file shotgun surgery.

Governing documents:
- [Core Design — Architecture Deepening & Protocol Seam](../design/architecture-refactor-v2.md)
- [Daemon Harnesses & Automation](../design/daemon-harness-and-automation.md)
- [Sessions, Memory & Dreaming](../design/sessions-memory-dreaming.md)
- [Domain Glossary](../../GLOSSARY.md)

**Prerequisite:** Goal `0030` accepted.

## Intended Advance

1. **Self-Contained `copilot` Adapter (`daemon/internal/harness/copilot`):** Implement `harness.Adapter` for GitHub Copilot CLI covering:
   - bounded (`3s`) probe and honest `Capabilities` matrix (checking minimum supported CLI flags/features and degrading gracefully rather than crashing on older/unknown CLI versions);
   - supervised execution over `copilot --acp --stdio` (ACP) and/or headless `copilot -p --output-format=json` (JSONL), with accurate `steer_mode` reporting (`next_turn`, or `native_mid_turn` only with proven ACP turn receipt), read-only `--allow-tool` restriction, and OS `WaitStopped` **Stop Proof**;
   - managed config projection for `~/.copilot/mcp-config.json` (user-consented merge or per-run config; zero unattended overwrites of mixed user files) and `~/.agents/skills/team--*`.
2. **Copilot Transcript Collector (`RecordDecoder` + `Defer/Flush`):** Implement Copilot's `~/.copilot/session-state/<session-id>/events.jsonl` decoder inside `daemon/internal/harness/copilot` using the collector engine's `RecordDecoder` + `Defer/Flush` seam (handling delayed/zero-turn session materialization cleanly with zero leaked engine checkpoint fields).
3. **End-to-End Activation & Golden Fixtures:** Flip `copilot` from fail-closed unimplemented (placed in Goal `0024`) to active in the daemon adapter registry and control-plane admission/portal UI, backed by version-pinned golden stdio/ACP/JSONL fixtures under `daemon/internal/harness/copilot/testdata/`.

## Material Scope, Constraints & Assumptions

- **Seam proof constraint:** Adding `copilot` must not modify `internal/supervise`, `internal/phx`, `internal/collector` engine logic, or `cmd/symmetryd/` orchestration beyond single-line registry wiring (if a missing seam hook is discovered, escalate or document the exact minimal extension rather than adding `if kind == "copilot"` special cases).
- **Zero live paid credentials in gates:** All automated unit, conformance, and collector tests run deterministically against local fake CLI helper processes and recorded golden fixtures under `testdata/`.
- **Latest-stable verification at activation:** Before activating this goal, verify exact latest-stable `copilot` CLI flags, ACP stdio handshake frames, and `~/.copilot/session-state/<session-id>/events.jsonl` event schemas against the installed/published CLI.

## Provisional Basis for Acceptance (Refine Before Activation)

Before activating this goal, confirm:
- exact latest-stable `copilot` CLI version floor, ACP vs `-p --output-format=json` streaming behavior, and `steer_mode` proof;
- exact `~/.copilot/session-state/<session-id>/events.jsonl` event types and turn-boundary rules.

Expected completion evidence when activated:
- `daemon/internal/harness/copilot` passes the shared `harness.Adapter` conformance suite (probe isolation, version/capability degradation, start/stream/cancel, `WaitStopped` proof, read-only enforcement, managed config safety);
- Copilot transcript decoder passes deterministic partial-ACK, delayed/zero-turn `Defer/Flush`, oversized-line retirement, and `-race` tests against recorded golden `testdata/` fixtures;
- Zero `copilot`-specific branches exist outside `daemon/internal/harness/copilot` and the adapter registry;
- `bun run .harness/check.ts --group daemon`, `--group daemon-windows` (Windows CI), `--group control`, `--group contracts`, `--group frontend`, and `--group hygiene` pass green.
