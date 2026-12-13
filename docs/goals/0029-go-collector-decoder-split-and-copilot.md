# Goal 0029 — Go Collector RecordDecoder Split & Codex/Copilot Integration

Status: provisional — refine before activation

## Context & Purpose

In `daemon/internal/collector/`, the `Provider` interface appears narrow (3 methods) but leaks ~20 engine checkpoint fields (`SourceOffsetEnd`, `SourcePrefixSHA256`, `SourceTailSHA256`, `SourceRecordDigest`, `OriginOffsetEnd`, `RecordContinuation`, `DeferredCheckpoint`, `SnapshotRowKey`, `OversizedRecordOffsetEnd`, etc.) into every provider via `TurnDraft` and `ParseDelta`. Providers hand-stamp engine watermarks and continuation snapshots—the exact root cause of repeated adversarial partial-ACK regressions (`providers/round2..7_adversarial_test.go`). Additionally, `poll_budget` is passed covertly via `context.Value`, `collector.Scrubber` silently swallows scrub errors into empty values, and transcript parsers live separately from `internal/harness/<kind>`.

Governing documents:
- [Core Design — Architecture Deepening & Protocol Seam](../design/architecture-refactor-v2.md)
- [Sessions, Memory & Dreaming](../design/sessions-memory-dreaming.md)
- [Domain Glossary](../../GLOSSARY.md)

**Prerequisite:** Goal `0028` accepted.

## Intended Advance

1. **Pure Record-Scoped `RecordDecoder` Seam:** Narrow standard transcript collection to pure record decoding (`Decode(record, state) -> (drafts, nextState, err)`), pulling all byte-offset tracking, head/tail SHA-256 digests, split-record checkpoints, oversized-line retirement, and partial-ACK watermark advancement exclusively inside the collector engine.
2. **Engine-Owned `Defer/Flush` & `SnapshotSource` Internal Mechanisms:** Replace provider hand-stamping with an engine-owned deferred-emission queue covering both **Codex** (interleaved canonical + deferred fallback reconstruction) and **GitHub Copilot CLI** (`~/.copilot/session-state/<session-id>/events.jsonl`, including delayed/zero-turn session edge cases), plus a clean `SnapshotSource` internal seam for `opencode_sqlite`.
3. **Explicit Budget, Fallible Scrubbing & Adapter Co-location:** Replace `context.Value`-based `poll_budget` with an explicit scan parameter, make `collector.Scrubber` return explicit errors (failing closed instead of emitting empty content), and co-locate each CLI's transcript decoder inside its owning `internal/harness/<kind>` adapter (including full Copilot CLI session collection).

## Material Scope, Constraints & Assumptions

- Preserve all existing collector safety invariants: discovery file-ID + header SHA-256 verification (TOCTOU protection), 64 MiB per-poll budget, oversized single-line retirement without deadlock, and exact partial-ACK resumption without duplicate or dropped turns.
- Prototype and prove the engine-owned `Defer/Flush` mechanism on **Codex** first; if any Codex reconstruction detail requires an explicit narrow hook, surface it as a documented engine capability rather than leaking raw byte offsets back into all decoders.
- Delete redundant historical review-round test duplication where equivalent behavior is proven directly at the deepened collector engine and decoder interfaces, while retaining every distinct regression invariant (especially interleaved canonical/fallback partial-ACK and oversized-line retirement).

## Provisional Basis for Acceptance (Refine Before Activation)

Before activating this goal, review Goal `0028`'s `harness.Adapter` package layout and confirm:
- exact `events.jsonl` record schema for latest stable GitHub Copilot CLI (user/assistant/tool/error/session metadata events);
- whether `RecordDecoder` cleanly covers all 6+ transcript-emitting CLIs (`claude_code`, `codex`, `copilot`, `pi`, `omp`, `omo`, `dsh`, `opencode`) with zero leaked engine offset fields.

Expected completion evidence when activated:
- Zero engine watermark/offset/digest fields appear in standard `RecordDecoder` implementations;
- Codex deferred-fallback partial-ACK invariants and Copilot `events.jsonl` collection (including zero-turn/delayed flush) pass deterministic unit and `-race` tests;
- Scrub failure returns a propagated error and halts/withholds emission instead of producing blank content;
- `bun run .harness/check.ts --group daemon` and `--group hygiene` pass green.
