# Goal 0043 (M8) — Retire One-Time Bridge Machinery

Status: provisional — refine before activation

**Prerequisite:** the one-time legacy cutover is complete and independently evidenced. Confirm whether a maintained upgrade rehearsal is still required. If retained, require real Bind and run end from [0047a](0047a-explicit-worktree-binding.md) and [0048c](0048c-forfeit-lost-instance.md). No deployment is authorized by this file.

## Done when

- Attestation uses the trusted local SQLite boundary (D8): accept only empty/absent WAL plus successful `PRAGMA quick_check` on the copy, not a handwritten WAL grammar. `git ls-files -- daemon/internal/cutover/wal.go` prints no path.
- `git ls-files -- 'e2e/cutover-rehearsal*'` prints no path if the retired bridge has no successor rehearsal. If retained, the rehearsal uses one Compose file plus at most 300 lines of TypeScript and exercises the actual candidate, not the abandoned #444 revision. Bind, admit, stop, and settle through product paths: no SQL-written terminals or other SQL-seeded lifecycle rows. Read-only SQL may check durable results, not manufacture a drained fleet.
- Must-fail: a real non-empty WAL rejects attestation by nonzero exit, or the structured error outcome of the attestation API, without mutation; the same DB passes after a clean `symmetryd serve` stop. `bun run .harness/check.ts --group daemon --json` exits `0`; run the retained rehearsal on the exact revision if applicable.
