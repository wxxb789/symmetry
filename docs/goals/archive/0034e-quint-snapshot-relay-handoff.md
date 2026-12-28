# Goal 0034e — Collaboration Ledger V: Snapshot Relay Handoff

Status: completed in [#479](https://github.com/wxxb789/symmetry/pull/479)

**Prerequisite:** `0034d` accepted. Use the production `Workrooms.SnapshotRelay` interfaces and daemon transfer seams. No new Quint spec, formal trace replay, or additional `formal.yml` workload under [D1](../../design/architecture-refactor-v2.md#52-formal-verification-scope-goals-00330034).

The writer cases use SQL-bound Task fixtures (`GraphFixtures.task`), not a product Bind flow.
Do not extend this work during the [D0 freeze](../README.md#execution-lifecycle-queue). Real Bind →
writer admission → Relay coverage belongs to [0047b](0047b-explicit-worktree-binding.md).

## Done when

- Executable tests cover staging, exact consent binding (`candidate_oid`, `file_manifest_sha256`, `target_instance_id`, `expires_at`), reservation before transfer, and host rebind only after candidate readback on the destination. Include a resume/reconciliation ordering and read back the authoritative Task host and reservation state.
- Must-fail: changed candidate, manifest, destination, expired consent, and mismatching readback never rebind the host. Test former-host writer reports after a successful rebind and assert denial plus unchanged Task/claim state. Verify structured protocol fields and durable state, not messages.
- `bun run .harness/check.ts --json --group control` and `--group daemon` exit `0`; the corresponding exact-head CI jobs succeed. Link the series' executable evidence; no new model is required for a series receipt.
