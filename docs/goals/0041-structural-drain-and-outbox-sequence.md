# Goal 0041 (M6) — Structural Drain and Monotonic Outbox Sequence

Status: provisional — refine before activation

**Prerequisite:** [M4](0039-immutable-run-stops.md) accepted. Before activation, bind the allowlist to the current generated mutating routes; this Control/daemon change need not wait for the M5 wire bump.

## Done when

- Drain defaults to closed at the shared mutation/transaction seam. `git grep -n 'require_cutover_open' -- control/lib` exits `1`. A test enumerates every mutating route from `contracts/generated` and asserts the wire JSON `cutover_drain_active` code except explicit in-flight release, stop-proof and settlement paths.
- SQLite outbox persists a non-reused monotonic integer `seq`, pages by it, and preserves pending item identity through migration. `git grep -n 'coarse Windows clocks' -- daemon` exits `1`; the replay test delivers an item enqueued by a hook during the same pass, independent of timestamp and ID ordering.
- Must-fail: an unlisted mutation under active drain changes no durable state; re-running the outbox test with the timestamp/ID cursor and no rescan fails on a same-timestamp, lower-ID append. The `control` and `daemon` groups exit `0` on the exact revision.
