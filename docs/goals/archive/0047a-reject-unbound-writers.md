# Goal 0047a — Reject Unbound Writers Before Bind Ships

Status: completed in [#482](https://github.com/wxxb789/symmetry/pull/482)
Cycle Budget: 4-8h (max 24h full cycle)

**Prerequisite:** [0039](0039-immutable-run-stops.md) accepted; may run alongside `0046` under D0.
**Core Design:** [D7](../../adr/0005-control-daemon-execution-lifecycle.md) and [Initial Bind](../../design/collaboration-and-context.md#6-consented-human-relay--safe-same-worktree-agent-switching).

## Purpose and scope

Before the portal can Bind, refuse `resume_gdd`, GDD writer admission, and interactive writer
admission on unbound Tasks with `binding_required`. This intentionally disables writer execution
on Tasks with no binding rather than wedging a worktree or running in the daemon's CWD. Bound
writers and read-only work retain their behavior. Keep 0039's fail-closed guard for existing
unbound pauses. No version bump, portal Bind, or synthetic binding; `0047b` restores a product
writer path on explicitly bound Tasks.

## Done when

- At the product boundaries, all three unbound paths fail visibly with `binding_required` before
  they create a writer Run, Control claim, daemon lock, or process. A `resume_gdd` refusal does
  not change mode or schedule a writer; an unbound writer stage is not offered as runnable.
- Must-fail (G-E2E, G-CWD, P-N, P-B): remove any refusal and its probe asserts the resulting
  unbound admission or runnable stage. Flip and rename the `gdd_takeover_test.exs` pin of the
  0039 defect to assert prevention on new Tasks. Separately retain the historical fail-closed
  check: terminal settlement is not Stop for an existing unbound pause.
- `bun run .harness/check.ts --group contracts --json`, `--group control --json`, and
  `--group daemon --json` exit `0` on exact head. If `0046` is present, update its as-shipped
  table and conformance; otherwise `0046` records this interim. Stop on missing authority,
  an invalid premise, a required wire bump, or 24h active; report external wait separately.
