# Goal 0034c — Collaboration Ledger III: Room Sync & Redaction Non-Leakage

Status: completed in [#477](https://github.com/wxxb789/symmetry/pull/477)

**Prerequisite:** `0034b` accepted. Test production `Workrooms.Redaction` and `Workrooms.Query` and their public read surfaces on PostgreSQL 18. No new Quint spec or formal trace replay under [D1](../../design/architecture-refactor-v2.md#52-formal-verification-scope-goals-00330034).

## Done when

- Executable tests drive lost, duplicated, reordered and stale notifications/responses on the real Control seams. All readers retain a contiguous committed prefix (including Sequence Tombstones) and never regress their watermarks. Gaps or resets recover through authoritative reads, not notification order.
- After advancing `redaction_version`, test the structured outputs of joins, deltas, daemon `pull_events`, turn seeds, held-draft reconciliation inputs, pending command payloads, and snapshot replacements. A redacted event retains its sequence as a tombstone, and none of these responses leaks the redacted content.
- Must-fail: redaction between the initial read and a later catch-up cannot restore a redacted payload; a stale/delayed response cannot overwrite a newer reader state. Assert the readback fields and sequences, not logs. `bun run .harness/check.ts --group control --json` exits `0`; the exact-head Control job succeeds.
