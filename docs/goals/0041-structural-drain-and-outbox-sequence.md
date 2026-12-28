# Goal 0041 (M6) — Monotonic Outbox Sequence

Status: completed in [#474](https://github.com/wxxb789/symmetry/pull/474)
Cycle Budget: 2-4h (max 24h full cycle)

**Prerequisite:** [M4](0039-immutable-run-stops.md) accepted. No M5 wire bump required.

## Purpose and scope

Replay the daemon's durable effect outbox in commit order, not wall-clock or ID order. A hook may
append a terminal transition after its parent effect is accepted, even at the same timestamp and
with a lower ID. Commit the child before acknowledging the parent as before. The daemon must remain
recoverable across interruption without changing receipt identities or wire bytes.

**Non-goals:** new Control drain policy, wire changes, and changes to acknowledgement or retry
semantics. At the time, owner decision e5049 retained the selective Control drain and deferred a
default-deny drain and operator recovery. [0043](0043-retire-cutover-bridge.md) subsequently retired
the selective drain, and [0045](archive/0045-default-deny-drain-with-operator-recovery.md) was withdrawn.

## Done when

- SQLite assigns a durable, non-reused integer sequence. Opening a pre-sequence database preserves
  pending and acknowledged IDs, kinds, payloads, timestamps and attempts, including after reopening.
  The migration preserves the existing order of retained rows; new appends sort strictly after them.
- General and kind-filtered replay use forward-only sequence keysets. With a one-row batch, a hook's
  same-timestamp, lower-ID append is delivered in the same pass and both receipts are acknowledged.
  The pass never reopens an earlier page, including when a deferred row stays pending.
- Judging artifacts: from `daemon/`, `go test -json ./internal/state ./internal/replay ./cmd/symmetryd`
  covers migration, replay, and the resident GDD callers; from the root,
  `bun run .harness/check.ts --group daemon --json` exits `0` on the exact revision.
- Must-fail: the replay test fails with the timestamp/ID cursor and no rescan because the appended
  receipt stays pending. It also fails if an additional full rescan is introduced, even if it finds
  no new work. Run both controls against isolated copies and retain the named test failures and exits.
- Stop and report if a migration cannot preserve retained effect identity or the pass cannot make
  forward progress with a sequence cursor. At 24 hours active, stop and replan; report external wait
  separately. This goal did not change the Control drain or wire protocol.
