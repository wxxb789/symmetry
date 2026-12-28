# Goal 0047b — Explicit Driver-Consented Worktree Bind

Status: completed in [#484](https://github.com/wxxb789/symmetry/pull/484)
Cycle Budget: 8-12h (justified: portal consent, binding CAS and admission-to-Relay proof use the same host authority boundary; max 24h full cycle)

**Prerequisite:** [0047a](0047a-reject-unbound-writers.md) and [0034e](0034e-quint-snapshot-relay-handoff.md) accepted; may run alongside `0046` under D0.
**Core Design:** [D2/D7](../../adr/0005-control-daemon-execution-lifecycle.md) and [Initial Bind](../../design/collaboration-and-context.md#6-consented-human-relay--safe-same-worktree-agent-switching).

**Refinement (2026-12-26):** Confirmed one-day scope; no split into lettered goals. The portal
selection, driver CAS, binding write, and bound writer/Relay witnesses share one authority boundary
and land together.

## Purpose and intended advance

Bring a Task from no host to a driver-chosen registered worktree through the portal. Keep D7's
unbound refusals until Bind commits. Existing unbound pause guards stay fail-closed; a terminal
does not become stop evidence.

## Material scope and non-goals

Use current credential/driver CAS boundaries; Bind is initial-only, Snapshot Relay is the only
rebind. Ship the typed `POST /api/v2/tasks/{task_id}/bind` operation, `BindWorktreeRequest` /
`BindWorktreeReceipt`, `binding_exists` conflict code, and portal worktree picker without a
protocol version bump or removing existing daemon fields. No occupancy ordering, relaunch, renewal
or terminal redesign. The standalone D7 guard already removes the unsafe unbound paths; this slice
proves an authorized product writer path.

## Done when

- `control/test/worktree_binding_test.exs` proves over public HTTP seams that the current driver
  selects an owned enrolled instance and registered worktree, binds a real Task, and admits a
  writer there without SQL binding. Stale driver revision, non-driver, another user's or revoked
  instance, unregistered/mismatching checkout, and a second Bind to another target leave the
  binding unchanged; exact replay does not write again. It walks the existing Snapshot Relay
  stage/consent/get/reserve/complete/reconcile path from that bound Task and proves former-host
  writer Admit and diff are fenced (`host_instance_mismatch`). It runs an admitted writer case for
  each of `0034a`–`0034c`: verified steer receipt/watermark freshness (I3), zero-hop I2 bounds, and
  room sync/redaction non-leakage. No synthetic multi-turn product claim.
- `control/test/execution_protocol_conformance_test.exs` witnesses the `bind-task` row and the
  bound writer Admit → Start → publish path after a real Bind, with no SQL-created binding.
  `contracts/generated/protocol-transitions.json` classifies `bind-task` as Control
  `matching-binding`; `control/test/unbound_writers_test.exs` remains unchanged and green.
- `frontend/src/workroom/bind-worktree.browser.test.tsx` proves the browser picks an enrolled
  instance and registered worktree, sends the Bind request, and reports the bound host; a
  non-driver cannot submit. `e2e/tests/full-stack.spec.ts` J3 uses the portal Bind control (no SQL
  `UPDATE tasks` binding) before real daemon admission; `e2e/stack.ts` no longer contains
  `bindTaskToWorktree`.
- Must-fail (P-N, G-CWD, G-E2E): bypassing driver consent (removing the
  `task.driver_user_id != credential.user_id` refusal in `Bind.apply_bind`) fails the non-driver
  `403 driver_required` and unchanged-binding assertions; binding the first polling instance
  without instance ownership (removing `i.owner_user_id == ^user_bin` in
  `Bind.lock_owned_instance!`) fails the foreign-instance `404 instance_not_found` and
  unchanged-binding assertions. Removing the product Bind route/action fails the positive Bind
  journey and leaves the pre-Bind writer Admit at `422 binding_required`; a SQL fixture binding is
  not a pass because the positive tests enter only through HTTP Bind and the SQL binding path is
  absent from tests and E2E. Re-run the `0047a` unbound guard probes unchanged.
- `bun run .harness/check.ts --group control --json`, `--group contracts --json`,
  `--group frontend --json`, `--group storybook --json`, and `--group daemon --json` are green on
  the final head. The PR records actual browser interaction, the production Bind/admission path,
  and the pre-Bind `binding_required` refusal. `0046` is present: `bind-task` is bound to its
  conformance seam and table row above.
- Stop on a missing owner input, a required breaking wire change, an invalid premise, or 24h active.
  Report external wait separately; no unbound-writer fallback.
