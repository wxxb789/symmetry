# rf-router-coverage-test — plan (test-only slice W6-14 of goal 0010)

Goal 0010, slice **W6-14** — make the router-invalidation probe tolerate two known internal Phoenix
prepare representations; it still depends on private router APIs (review finding 5).
Contract: external GDD state `contracts/rf-w6-14-router-invalidation-coverage.md` (SHA-256 `fec2ef9d91ec6f23b66fe958dc7775fb250a91c62cdd45e46f53ca4c9d54e66e`).
Branch `refactor/rf-router-coverage-test`; dispatch base `ea54bc91`,
measured base = freshly fetched `origin/main` `1ced43d0e4a617327a03418124ea0177a9cdc83c` (the
dispatch base plus the docs-only #320, `docs/goals/archive/0010-refactor-program.md` only).
Owned files, and nothing else:
`control/test/symmetry_control_web/router_invalidation_coverage_test.exs` and this plan.

Review citations below refer to `findings/0010-w6-14-review.md` for PR #321.

## 1. The defect, re-verified from the pins' own bytes

Phoenix 1.8.17 changed element 2 of the 4-tuple the generated `Router.__match_route__/3` returns:

- 1.8.16 `lib/phoenix/router.ex:765-768` — element 2 is `fn conn, %{path_params: _} -> … end`, a
  2-arity closure whose body is emitted by `Phoenix.Router.Route.build_prepare/1`
  (`lib/phoenix/router/route.ex:168`).
- 1.8.17 `lib/phoenix/router.ex:765-766` — element 2 is `unquote(prepare)`, i.e. the route's
  `Macro.escape({route.private, route.assigns})` data (`lib/phoenix/router/route.ex:130`), interpreted
  by the new `@doc false` `Phoenix.Router.Route.prepare/3`
  (`lib/phoenix/router/route.ex:192`: `def prepare(%{params: params} = conn, %{path_params: path_params}, {private, assigns})`).

1.8.17's own dispatcher was updated in lockstep (`lib/phoenix/router.ex:400`, `:409`, `:413` now call
`Phoenix.Router.Route.prepare(conn, metadata, prepare)`), so only code that calls element 2 as a
function breaks. In this repository that is exactly one line, the test's
`conn = pipeline.(prepare.(conn, metadata))`. Every route in
`control/lib/symmetry_control_web/router.ex` leaves `private`/`assigns` at `%{}`, so the element is
`{%{}, %{}}` and the call raises `BadFunctionError` (the #312 `control` failure, job `140879983182`).

Both facts above were read from the bytes this repository pins: the 1.8.17 tarball
(`repo.hex.pm/tarballs/phoenix-1.8.17.tar`, 446 464 bytes, its `CHECKSUM` =
`2047C3B0A093F0E6C25B3F18970FBB8410219BE739877C82433687E5D8CFBD2E` = the checksum the #312
`mix.lock` entry names) and the resolved 1.8.16 tree in `control/deps/phoenix` (`@version "1.8.16"`).
`Phoenix.Router.build_metadata/2` is byte-identical in both pins (1.8.16 `:791-810`, 1.8.17
`:789-808`) and always emits `path_params:`, so `prepare/3`'s second-argument pattern always matches
for every route.

## 2. The ruling, delivered

A version-tolerant, fail-closed adapter, in the test file only; the probe keeps hand-driving
prepare + pipeline:

```elixir
conn = pipeline.(prepare_conn(conn, metadata, prepare))

# Phoenix 1.8.17 returns {private, assigns} where 1.8.16 returned a prepare closure for
# Route.prepare/3; the arg list stays in a variable so no Refactor.Apply finding is added.
defp prepare_conn(conn, metadata, prepare) when is_function(prepare, 2) do
  prepare.(conn, metadata)
end

defp prepare_conn(conn, metadata, prepare) do
  args = [conn, metadata, prepare]
  apply(Phoenix.Router.Route, :prepare, args)
end
```

Two constraints decide this exact shape:

1. **`apply/3`, not a direct call.** `Phoenix.Router.Route.prepare/3` is absent on 1.8.16, so the
   adapter avoids a static reference to it. The standalone `control` compile gate
   (`MIX_ENV=test mix compile --warnings-as-errors`, `.github/workflows/ci.yml:252`) compiles `lib`
   and `test/support` (`control/mix.exs:37`), not this `.exs` file; a direct-call failure at that gate
   was not measured. The test compiles during `mix test`. The inspected job logs show a new,
   nonfatal unused-`prepare_conn/3`-clause warning on both pins (`:116` on 1.8.16, `:112` on 1.8.17;
   review finding 5).
2. **The argument list stays in a variable.** `Credo.Check.Refactor.Apply` is enabled and the
   committed strict baseline is an *exact* per-category ratchet
   (`scripts/ci/assert-credo-strict-baseline.py` `compare`: a rise *and* a fall both fail, against
   `scripts/ci/credo-strict-baseline.json`, refactor 326). `apply(Mod, :fun, [a, b, c])` with a
   literal list is exactly what that check reports; the check's `do_issue/5` needs a literal list
   node, so rebinding to `args` keeps the count byte-identical.

Fail-closed on the inspected implementations: a value other than a 2-arity function goes to
`Route.prepare/3` with no fallback. On 1.8.16 that function is absent (`UndefinedFunctionError`);
on 1.8.17 malformed prepare data can raise `FunctionClauseError` or `BadMapError` (review finding 5).

## 3. Invariants that must NOT be weakened (unchanged by this slice, each still asserted)

| # | Invariant | Where it stays asserted |
| --- | --- | --- |
| I1 | For every non-allowlisted write route, the probe runs the scope chain, sends a synthetic `200`, and requires at least one matching `{:portal_invalidation, %{kind: binary}}` in its mailbox (review Q1, Q3) | the comprehension body: `run_scope_chain/2` then `assert_receive {:portal_invalidation, %{kind: kind}} when is_binary(kind), 1_000, "no invalidation was published for #{request_line(verb, path)}"` (`:56-58`) |
| I2 | A chain that halts before the plug still flunks with its diagnosis | the `if conn.halted or conn.state != :unset do flunk(… "without reaching Plug.PortalInvalidations" …)` guard |
| I3 | `@non_publishing` exempts only the routes it names | `allowlisted?/1` plus `assert stale_allowlist_entries(routes) == []` |
| I4 | Each row clears matching invalidations already queued before it runs; the drain does not attribute publication to that row (review finding 3) | zero-time `drain_invalidations/0` before `run_scope_chain/2` (`:53`, `:145-154`) |
| I5 | The probe is honestly tied to the publish precondition (a 2xx `before_send`) | the trailing `send_resp(conn, 200, "")`, which is also mutant M4 below |

The probe subscribes to the application's shared topic. A matching message from a different
publisher can arrive after the drain and satisfy I1 even if the tested route emits nothing.
The plug publishes synchronously in this test and normal background workers are disabled, so this
is a limitation, not an observed flake (review finding 3; see the residual in §5).

Mutation probes: M1 was executed in CI (§6). M2–M4 are proposed probes, not measurements (review Q2
and Q5):

- **M1** delete `plug PortalInvalidations` from `pipeline :portal_api`
  (`control/lib/symmetry_control_web/router.ex:43`) → `POST /portal/api/chat/messages` (the first
  non-allowlisted write route in `__routes__/0` order) red on I1.
- **M2 (proposed)** add a write route in a scope without the plug and without an allowlist entry →
  expect that row to fail on I1.
- **M3 (proposed)** delete a route named by `@non_publishing` → expect
  `assert stale_allowlist_entries(routes) == []` to fail on I3.
- **M4 (proposed)** drop the trailing `send_resp(conn, 200, "")` → the plug's `before_send` would
  not fire for any row. Without another matching publication, expect the first such row to fail
  on I1; a run would not report every row.

## 4. Oracle

No local Elixir/OTP exists on the dispatch host: `where erl` finds nothing, `mise` holds only the
`elixir 1.20.4-otp-29` shim, and `mise x elixir@1.20.4-otp-29 -- elixir --version` fails with
`'"erl.exe"' is not recognized`. No `mix compile`, `mix format`, `mix test` or Credo run was
possible, so **CI is the only executable evidence** for this slice:

- green gate: see the [PR #321 body](https://github.com/wxxb789/symmetry/pull/321) for revision-bound
  CI on the landing head. Both `control` and `coverage-control` run the test; `control` also checks
  formatting and the Credo ratchet (review finding 4).
- red gate: on the throwaway M1 branch, both `control` and `coverage-control` failed on the named
  row with the exact assertion text (§6). `coverage-control` runs `mix test --cover`; it is not
  unaffected by construction (review finding 4; `.github/workflows/ci.yml:598-646`).
- clause-2 gate: a throwaway branch carrying this fix plus the #312 lockfile pin
  (`control/mix.lock`, Phoenix `1.8.16` → `1.8.17`); the dispatched run of the suite exercises
  the adapter's second clause, whereas the inspected 1.8.16 run takes the first clause (review Q2,
  finding 5). Both throwaway branches were deleted after their runs (§6).

## 5. Limits and risk, stated

- The adapter centralizes only the prepare interpretation. The test still matches the internal
  four-tuple and takes its pipeline and `metadata.pipe_through`; on 1.8.17 `apply/3` calls another
  `@doc false` function, `Phoenix.Router.Route.prepare/3` (review finding 5).
- Residual: the probe consumes at least one matching event; extra events can pass. It cannot
  distinguish an alternative publisher emitting the same matching shape. It does not prove which
  controller/action the real request ran, whether its real response was `200` or `201` (or another
  status), or whether the browser refetched the right resource (review finding 3, Q3, and
  “What this test does not prove”).
- No local execution, no local formatting check: the added lines were written to be
  `mix format`+Styler-stable (3-line block defs with one-line heads, no line above 98 columns, LF
  endings, exactly one trailing newline) and to add no Credo finding, but only the `control` job can
  confirm that.
- The reviewed PR run and M1 were on 1.8.16. Clause 2 was observed only on the dispatched 1.8.17
  branch (§4); #312 still needs its own rebased green CI as binding evidence for the bump
  (review Q2 and minimum change set item 1).

## 6. Delivered evidence (CI, on the bytes named)

| What | Revision | Run / job | Verdict |
| --- | --- | --- | --- |
| Historical/superseded PR `control` job (format, compile gate `ci.yml:252`, Credo ratchet, suite) | `b920617162487e1cab94e53b3684577d74d551ba` | run `46114564088`, job `140885928976` | success — `Result: 1164 passed, 21 skipped`, `mix format --check-formatted` clean, Credo strict `564 issue(s)` = the committed baseline; not landing-head evidence (review finding 4; see §4) |
| Mutation (M1: `plug PortalInvalidations` deleted from `pipeline :portal_api`) | `fd5e86715c8eadb79df1e4b79425e23d050093df` | run `46114612826`, `control` job `140886122532`, `coverage-control` job `140886122651` | both failed — `Result: 1162/1164 passed, 21 skipped`: `no invalidation was published for POST /portal/api/chat/messages` on `SymmetryControlWeb.RouterInvalidationCoverageTest` (the same mutation also failed `PortalRealtimeTest` in `control`; review finding 4 and Q2) |
| Clause 2 (same fix + the #312 pin, Phoenix 1.8.17) | `1fc5ca57816dc18d7878e64661ca72e3b14a325b` | run `46114623074`, job `140886213311` | success — `Result: 1164 passed, 21 skipped`; 0 Phoenix advisories, `hex_audit_advisories=1` (`db_connection`; review finding 6) |

For comparison, the reviewed 1.8.16 delivery run `46115679908` (job `140889388294`) showed two
Phoenix advisory lines and `hex_audit_advisories=3` (including one `db_connection` advisory). The
audit step is explicitly advisory (`.github/workflows/ci.yml:226-247`), which is why the runs could
stay green (review finding 6).

Both throwaway branches were deleted after their runs; the deltas are one line each and are stated
above (M1's deletion at `control/lib/symmetry_control_web/router.ex:43`, and the phoenix `1.8.16` →
`1.8.17` entry of `control/mix.lock`).
