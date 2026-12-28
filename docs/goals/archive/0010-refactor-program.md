# 0010 - Refactor program

Status: **archived 2026-12-02** in [#341](https://github.com/wxxb789/symmetry/pull/341);
the owner's verdict was recorded in [#338](https://github.com/wxxb789/symmetry/pull/338).
Historical snapshot: the program started 2026-11-21 under the owner's mandate; the
2026-11-28 T1 refresh below shows every recorded slice merged apart from the D3-blocked W5-02 and
W6-05, the held W4-23 and W6-06's undispatched 06b.
**Owner-authorized amendable** under the three-tier policy below: T1 status refreshes are
conductor-only and logged; T2 scope, slice, Done-when and decision changes take effect only after
an independent review recorded in the [Amendment log](#amendment-log); and T3 closes only on an
independently reviewed closure record plus the owner's verdict — no model declares completion.

## Goal

Deliver the owner's 2026-11-21 mandate: a thorough refactor and quality uplift of the whole
repository, run as one program of independently mergeable slices. Anything is allowed — protocol
and schema changes without backward compatibility, framework swaps, new packages — when it
measurably improves robustness, performance or engineering quality, or greatly reduces LOC.
The 2026-11-21 mandate (no backward compatibility) is itself the owner-approved amendment of the
additive-only v1 rule (`docs/design/protocol.md:34-37`, with the frontend compatibility note in
`docs/design/frontend.md`), and it permits a non-additive protocol change for one named slice
only — W6-09 — which amends `docs/design/protocol.md` and `docs/design/frontend.md` in the same
PR. W6-08 deletes caller-free Go decoders only (its contract records `proto: none`); it changes
no v1 wire and carries no design amendment. The
program plan is the synthesis snapshot at base `a3039f0`
([docs/plans/2026-11-21-refactor-program-plan.md](../../plans/2026-11-21-refactor-program-plan.md));
per-slice contracts live outside the repository under the GDD state directory and supersede the
plan's numbers, line references and owned-file sets wherever they differ. This goal completes —
and archives — only when its Done-when closes.

## Non-negotiable invariants

- PostgreSQL owns durable control state; Elixir owns transition policy; Go owns machine-local
  execution; the frontend owns presentation. These ownership rules are never traded for a refactor
  win, however large.
- Fences, idempotency, transaction boundaries, credential locality and provider-owned fields stay.
- Tests, types, validation, permissions and acceptance conditions are never weakened to make a
  refactor pass. A deleted or converted assertion requires a mutation check: flip the guarded
  behaviour and watch the converted test fail red.
- No new `//nolint` or `credo:disable` suppressions to make a lint gate pass; a gate becomes
  blocking either when its area's count reaches zero or as a ratchet against a committed baseline
  that may only decrease; never by suppression.
- Evidence binds its revision; older evidence never validates newer code. A fixed-design change
  needs a documented amendment, not a worker choice (root `AGENTS.md`); the mandate amendment
  covers the one named non-additive slice (W6-09) only — W6-08 changes no v1 wire.

## Program shape

One slice = one PR = one GDD increment: single purpose, explicit owned file set, observable
acceptance, named slow oracles, independently mergeable. Up to 16 parallel workers run at once.
Hot files (`.github/workflows/ci.yml`, `control/mix.exs`, `daemon/go.mod`,
`frontend/package.json`, `daemon/internal/app/app.go`, plus the quasi-hot `goals.ex`, `state.go`,
`runner.go`, `portal_json.ex`, `goals/read_model.ex`) get at most one writer per wave; the
high-risk W4-W6 programs carry one integration owner each. Lint and coverage gates land advisory
and become blocking per area either at count zero or as a ratchet against a committed baseline
that may only decrease (plan §10; the W6-10 Credo ratchet applies the second mode).

- **W1 — low-risk enablers (14 slices, complete)**: lint baselines and advisory gates, vulnerability
  scanning and dependabot, the verified plug CVE bump and multipart-parser drop, dead-code
  deletion, move-only god-file splits, Elixir fixture extraction, served-document gates.
- **W2 — abstraction/dedup I (17 planned slices; W2-12 split into 12a/12b at contract review)**: CI
  test observability and the coverage plane, strict single-pass JSON decode, controller plumbing
  and PortalJSON consolidation, shared validators/support/mutation-id/read-model/state/wire
  helpers, typed errors, harness session scaffolding, authority split, served-value helpers,
  clone-aliasing test.
- **W3 — abstraction/dedup II + medium-risk (16 slices)**: changed-path classifier extraction,
  response/request-shape tables, Elixir fixture batch 2, probe/registry dedup, notification and
  witness-writer fixes, error-cause wrapping, errcheck triage, result dispatch flattening, HTTP
  rescue narrowing, UI primitives, HTTP boundary unify, ExUnit async conversion, giant-test split,
  scripts/ci defect repairs.
- **W4 — structural refactors (16 planned slices; W4-15 split into 15a/15b at the W4 reconcile;
  arch-decision-2 additions bound)**: `startGoalAdmission` phase split, platform session
  objects, execution runner decomposition, workspace walkers, Linux v2 finalize unification,
  provider-access intent context, `goals.ex` facade phase 1, ChatPage decomposition, Api
  reads/writes split, refusal classification, frontend test-harness consolidation, Go test
  doubles, wall-clock burn-down part 1, browser fixtures, harness JSONL decoder leaf and staged
  driver, Python test harness.
- **W5 — high-risk programs (13 planned slices; W5-07 and W5-13 dropped at the W5 reconcile)**:
  witness scaffolding converge-in-place, containment convergence phase 1 (blocked under D3),
  selected-project hook, settle-poll removal, error-reason coverage, test-only seam removal,
  jsdom/browser split, platform dead helpers, capture-fixture consolidation, source-subject
  single implementation, model-routing split.
- **W6 — tail micro-waves (14 planned slices; W6-12 split at the W6 reconcile; W6-03 HOLD for its
  re-draft after W4-12c, W6-06 for an owner re-scope)**: CI structure finalization, browser-spec
  wiring, `isGoTestBinary` fork removal, opencode promote-or-drop (parked under D1), containment
  convergence phase 2 (blocked under D3), cmd extraction, frontend route splitting, dead protocol
  API deletion, `GoalAttentionFeed.unavailable` removal, Elixir lint/coverage flips, Styler
  adoption, wall-clock burn-down part 2, router-invalidation test compatibility. Rows touching
  `ci.yml` serialize in the order shown, at most one `ci.yml` writer per wave.

## Working method

GDD increments with DeepSeek worker stages and independent Opus review:

- DeepSeek V4.1 Flash workers run the implement, simplify, apply and fix stages in isolated
  worktrees; each slice's own plan file (`docs/plans/<date>-<slice>-plan.md`) is part of its owned
  set.
- Every PR gets an independent Opus review bound to its head; findings are reconciled against both
  reviewer reports and fixed in bounded rounds until the review returns no findings.
- Contracts carry six acceptance clauses — observable pass condition, judging artifact, failure
  control, out of scope, evidence plan, mergeable alone — plus a strict owned-file set. From W3
  onward, every contract is reviewed independently by DeepSeek and Opus before dispatch, and a
  reconciler re-measures every contested fact at the live revision and folds the outcome in as a
  binding `## Conductor decision` section, so contracts carry the review amendments from the
  start (lesson 21). W1 was reviewed at plan level and W2's review amendments were folded
  without a separate reconcile report.
- Binding conductor rules per slice: **C1 — byte-identical surfaces** (no wire, persisted, error
  or log text and no CI-gated job/test name changes, except where a contract explicitly authorizes
  one and pins it with a test); **C2 — LOC report-only** (the plan's LOC estimates are never a
  gate; deltas are re-derived and reported); **C3 — control-flow audit (lesson 32)** (every
  decomposition or consolidation records a base-vs-HEAD map of each early return, fall-through,
  error short-circuit and default clause, with a gate covering every package whose tests exercise
  the moved paths, not only the edited package). C1-C3 are conductor rules; D1-D16 below remain
  the owner decisions. Contracts written before this amendment (the C1-C3 rename, 2026-11-21)
  use D1 for C1 where it labels frozen/byte-identical surfaces and D2 for C2 where it labels LOC
  report-only; a D-number that names an owner-decision topic (for example W6-09's "D2 (binding)"
  on `GoalAttentionFeed.unavailable`) keeps its owner-decision meaning.
- Landing: one serialized landing lane at a time; Control slices land only after the full
  `mix test`; after each landing the other ready PRs catch up to `main` with merges whose
  merge-only deltas are verified mechanically. Slow oracles (daemon `-race`, the frontend suite,
  the Playwright render gate, the dispatch-only acceptance workflows) are named per slice, run in
  the foreground, and are never left in background jobs.
- Records: each PR body carries its plan id, owned file set, acceptance result, oracle output,
  risk/protocol/LOC lines and the SHA-256 of the contract revision it dispatched against;
  committed records pass the record-cleanliness and DLP rules; a review stage that dies or
  truncates is rerun, never treated as clean.

The routing above is the current working method, not an acceptance condition: the contracts'
acceptance clauses bind whatever model or harness runs them.

## Owner decisions

Plan §9's decisions were adopted at synthesis and re-taken where marked at the wave gates; each is
implemented by the slices named. The per-slice `## Conductor decision` sections carry the binding
detail.

| # | Decision | Adopted default |
| --- | --- | --- |
| D1 | opencode adapter fate (11.7k LOC, half-wired) | **Unfrozen (Q6=F2, 2026-11-25); Phase 1 is the promotion amendment.** Phase 0 re-anchored `2.4.1` (`docs/evidence/rf-acc-opencode-reeval-2026-11-25.md`). Phase 1 edits `docs/design/harness.md` (OpenCode V2 row and its 2.3.0 citation), the opencode rows of `docs/goals/README.md`, the six CI assertions, `daemon/internal/harness/opencode/adapter.go` (pin/version gate), `registry.go` (native wiring), the acceptance/witness legs, and fixes the V1 1.18.32 acceptance-pin drift; Linux admission stays fail-closed until the dispatched `opencode_native_health` row is green. The keep-and-freeze default and its drop-amendment clause are preserved in the amendment log. |
| D2 | always-null `attention.unavailable` wire member | Remove `GoalAttentionFeed.unavailable` only, end to end (schema, fixtures, projection, DTOs, frontend) in W6-09; `ProjectBlockedFeed.unavailable` stays — it is live on workspace-read failure. The W6-09 PR carries the same-PR `docs/design/protocol.md` and `docs/design/frontend.md` amendment under the mandate. |
| D3 | dual Linux containment generations (legacy supervisor + cgroup-v2 owner) | **Deferred / amendment-gated**: W5-02 and W6-05 are blocked until an owner-approved `harness.md` design amendment covers the OmO/OMP/generic/workspace policy and host prerequisites, and a dispatched `linux-native-v2-acceptance` run is green for each kind's exact binary on a qualifying host. |
| D4 | test-only witness authority in production binaries; `isGoTestBinary` fork | **Consolidate in place** (W5-01): one witness-config struct parsed once behind the single `SYMMETRY_PRODUCTION_LINUX_CONTAINMENT_WITNESS` gate, privileged writes confined to a witness-owned directory; **no build tag** — witness evidence binds the shipped binary's SHA-256. Delete the self-inspection fork in W6-03 (independent of D3). |
| D5 | dead goal-envelope decode/validate family in `internal/protocol` | **Delete**; retarget the fixture suites to the production entry points (W6-08). |
| D6 | Linux v2 ack stages (10 declared, 2 emitted) | **Resolved at the W4 review reconcile (E1): keep all ten stage names** — the shrink premise is disproved (all ten are live ACK-loss vocabulary the witness layer injects and the release acceptance drives). W4-05 delivers the single-source derivation only: one exported ten-name source consumed by `linuxV2NativeWitnessAckLossSupported`, pinned by a drop-one-name mutant. |
| D7 | browser specs never run in CI | **Keep and wire by fixture family** (W6-02): compose specs into the existing compose job; connections/planning into a new Linux fixture job; live-daemon/chat-live as an explicit manual matrix; the W2-01 inventory gate prevents regression. |
| D8 | ST1005 (584 capitalized Go error strings) | **Exclude ST1005 from the golangci gate**; the optional mechanical slice for the ~134 genuine cases (W5-13) was dropped at the W5 reconcile (decision G — the genuine-case premise was disputed and both measurements are recorded). |
| D9 | ExUnit serialization | **Convert DB-only files to `async: true`**, keep app-env/migration files serial; new flakes are findings, not normalized (W3-14). |
| D10 | harness capture fixture versions (114 files) | **One canonical capture per harness + per-version deltas**; retire versions older than the two most recent after the runbook check (W5-10). |
| D11 | pytest vs unittest for `scripts/ci` | **Keep unittest**; revisit only if the parametrization need grows. |
| D12 | Styler as a `mix format` plugin | **Adopt** in a standalone mechanical PR with a reviewed first run (W6-11). |
| D13 | MSW for frontend test doubles | **Adopt** in the test-harness slice (W4-11). |
| D14 | coverage ratchet | Advisory artifacts from W2-17; floors become blocking at W6-10/W6-12 once baselines are stable. |
| D15 | jsdom vs browser invariant split | **Adopt the split** (jsdom = state/contracts, browser = layout/scroll/focus); deletions land one red/green pair at a time (W5-08). |
| D16 | duplication gate | **Changed-file jscpd with explicit `--max-lines/--max-size`**; repo-wide numbers stay trend-only (W6-11). |

Plan §9 additionally records D17 (a bounded `os.Root` trial for the Windows private-path check,
backlog) and D18 (defer happy-dom / react-hook-form, no measured win); neither carries a slice in
this program.

## Status

State re-derived on 2026-11-28 from `gh`, the contracts and the live branches at `origin/main`
`ea54bc91`, gh snapshot `2026-11-28T05:43Z` (the T1 refresh logged below). "Pipeline" =
dispatched work with no PR yet: the set is empty (no slice PR is open; the only open PRs are
seven dependabot bumps, #312-#318). "Gated
on X" lists the merge-first set at this
snapshot; the contracts are the authority and every gate is re-derived at dispatch. The W4
and W5 reconciles under independent two-model review are recorded (reconcile reports, parts a
and b): W4 split W4-15 into 15a/15b and W5 dropped W5-07 and W5-13. The W6 contracts were
batch-drafted in two parts and reviewed (DeepSeek and Opus), and the W6 reconcile's binding
decisions are now folded into the contracts: W6-03 stays HOLD (capability supplied by W4-12c's
Recorder handoff-capability query — verification O5; contract re-drafted after W4-12c merges,
W4-12b precedes it), W6-06 stays HOLD for an owner re-scope plus a 06a/06b split (W6-05-
dependency removal proposed by arch-decision-2; owner confirmation pending — owner question 2),
and W6-12 splits into 12a/12b. Architecture decision
arch-decision-2 (T2) is **BOUND** (2026-11-21, after the two-model verification round — logged
below): it reconciles the arch-decision-1 reviews into rulings R0-R14 plus the open-item
rulings, applied to the contracts as the V1-V10 amendments. It carries the W4-07 and W4-12
reshapes (W4-12 split into W4-12a/W4-12b/W4-12c), adds W4-17a/W4-17b/W4-19/W4-20, W4-21, W4-22
and W4-23 plus A4/A5/A6/W5-14/W5-16, renames W4-18 to W5-18 (held for a `docs/design/core.md`
amendment), and holds W4-01/W4-07/W4-12a/W4-12b/W4-12c/W4-13/W4-15b/W4-22/W4-23 and A6 (owner
sign-off) per their contract markers; W4-17a/W4-19/W4-20 may land once each PR review
re-verifies against the bound contract, and the tables below carry the bound status.

### Wave 1 — low-risk enablers (14 slices) — complete

| Slice | Purpose | PR | State |
| --- | --- | --- | --- |
| W1-01 | CI quality-instrumentation plane: advisory golangci (both GOOS), Credo, ruff, shellcheck/actionlint steps + vulnerability scanning + dependabot | #157 | merged |
| W1-02 | Control dependency hygiene: Credo dep, inert telemetry deps removed, plug 1.20.4 (CVE fix), `:multipart` parser dropped | #138 | merged |
| W1-03 | Control-web strict-Credo clean-up (lib subtree) | #147 | merged |
| W1-04 | Daemon-platform god-file split, move-only (anchor/helper/supervisor) | #143 | merged |
| W1-05 | `app.go` split into concern files, move-only | #144 | merged |
| W1-06 | Daemon dead-code sweep (caller-free surfaces only) | #142 | merged |
| W1-07 | App/state hygiene: dead stores + preflight mount-path unescape fix | #141 | merged |
| W1-08 | Daemon test enablers: per-test goleak, state `t.Parallel()`, short-wait folding | #148 | merged |
| W1-09 | Contract envelopes decoded in a single pass | #140 | merged |
| W1-10 | Frontend strict type-checked ESLint baseline + dead-export trim + coverage config | #146 | merged |
| W1-11 | `scripts/ci` ruff baseline (config + format + autofix) | #151 | merged |
| W1-12 | Elixir fixture extraction batch 1 | #149 | merged |
| W1-13 | Control-web served-document gates for the four ungated reads | #145 | merged |
| W1-14 | Control-core dead-surface deletion (F11) | #139 | merged |

### Wave 2 — abstraction/dedup I (17 slices, W2-12 split) — complete

| Slice | Purpose | PR | State |
| --- | --- | --- | --- |
| W2-01 | CI test observability: durations + browser-suite inventory gate | #188 | merged |
| W2-02 | Strict JSON decoded in one ordered pass (CW-1) | #156 | merged |
| W2-03 | Controller plumbing consolidation (CW-2/3/4/5/6/7/10) | #163 | merged |
| W2-04 | `PortalJSON` consolidation (CW-8a/8b, CW-15) | #161 | merged |
| W2-05 | Goal schema validators (CCS1) | #150 | merged |
| W2-06 | Provider shared support (CCS2) | #154 | merged |
| W2-07 | Mutation-id + versioned-changeset helpers (CCS3) | #184 | merged |
| W2-08 | Read-model projection context (CCS4) | #162 | merged |
| W2-09 | State validator section helpers (DA S2) | #165 | merged |
| W2-10 | Callback factory dedup (DA S3) | #159 | merged |
| W2-11 | Typed error identities (DP S-3) | #160 | merged |
| W2-12 | Wire primitives + strict-decode parity (DR S3) | — | superseded by W2-12a/W2-12b (split at contract review) |
| W2-12a | Wire validator family (split of W2-12) | #153 | merged |
| W2-12b | Operator client relocated to its test-only callers (split of W2-12) | #178 | merged (2026-11-21T17:59:58Z) |
| W2-13 | Harness shared session scaffolding 5a (DR S5a) | #155 | merged |
| W2-14 | `authority.go` split + clone/equal unification (DR S8) | #158 | merged |
| W2-15 | Served-value helper module (FE S2) | #164 | merged |
| W2-16 | Clone-aliasing reflection test (DP S-9) | #152 | merged |
| W2-17 | Coverage plane (D14; moved from W1-01) | #186 | merged (2026-11-21T16:54:40Z) |

### Wave 3 — abstraction/dedup II + medium-risk (16 slices)

| Slice | Purpose | PR | State |
| --- | --- | --- | --- |
| W3-01 | Changed-path classifier extraction + corpus single source (SC S2) | #212 | merged (2026-11-21T21:52:07Z) |
| W3-02 | Response builder + per-operation request-shape table (DP S-4) | #196 | merged |
| W3-03 | Elixir fixture extraction batch 2 — web + integrations (T1 cont.) | #192 | merged |
| W3-04 | Probe/registry dedup, cycle-free (DR S6) | #187 | merged (2026-11-21T16:27:04Z) |
| W3-05 | Notification reconnect seam + fake-agent exit path (DR S11) | #181 | merged (2026-11-21T17:33:01Z) |
| W3-06 | Witness-writer error propagation (DR S12) | #166 | merged |
| W3-07 | Error-cause wrapping + capacity split (DA S4) | #200 | merged (2026-11-21T19:36:41Z); follow-up #215 (2026-11-21T22:18:06Z) |
| W3-08 | Unexport unused state surface + test-only options (DA S8) | #214 | merged (2026-11-21T20:46:47Z) |
| W3-09 | Errcheck triage part 1 — app recovery paths (DA S7a) | #216 | merged (2026-11-21T22:30:15Z) |
| W3-10 | Result dispatch flattening (CCS5) | #202 | merged (2026-11-21T20:04:23Z) |
| W3-11 | Narrow HTTP rescue (CCS9b) | #179 | merged (2026-11-21T17:18:37Z) |
| W3-12 | UI primitives + resource-dialog collapse (FE S4+S9) | #190 | merged |
| W3-13 | HTTP boundary unify (FE S5) | #204 | merged (2026-11-21T21:24:55Z) |
| W3-14 | ExUnit async conversion (TC-E) | #211 | merged (2026-11-21T18:42:59Z) |
| W3-15 | Giant-test split (TC-H) | #217 | merged (2026-11-21T22:50:01Z) |
| W3-16 | `scripts/ci` defect repairs + visible PyYAML oracle (SC S8) | #180 | merged |

### Wave 4 — structural refactors (16 planned; W4-15 split; arch-decision-2 additions bound)

| Slice | Purpose | PR | State |
| --- | --- | --- | --- |
| W4-01 | `startGoalAdmission` phase split (DA S13) | #234 | merged (2026-11-22T05:43:38Z) |
| W4-02 | Session objects for supervisor/anchor loops (DP S-5) | #210 | merged (2026-11-21T21:39:11Z) |
| W4-03 | Execution `Start`/`closeContainmentAttempt` decomposition (DR S7) | #193 | merged |
| W4-04 | Workspace walkers + subject guards (DR S10) | #191 | merged (2026-11-21T18:16:04Z) |
| W4-05 | Linux v2 finalize pipeline unification (DR S9, D6) | #206 | merged (2026-11-21T20:31:53Z) |
| W4-06 | `provider_access` intent-context unification (CCS8) | #189 | merged (2026-11-21T17:47:37Z) |
| W4-07 | `goals.ex` facade split phase 1 (CCS7) | #233 | merged (2026-11-22T05:16:23Z) |
| W4-08 | ChatPage decomposition (FE S7) | #232 | merged (2026-11-22T03:08:25Z) |
| W4-09 | Api reads/writes split (FE S6) | #239 | merged (2026-11-22T06:22:42Z) |
| W4-10 | Refusal/outcome classification module (FE S3) | #241 | merged (2026-11-22T08:56:31Z) |
| W4-11 | Frontend test-harness consolidation + MSW (FE S10, D13) | #220 | merged (2026-11-22T01:00:36Z) |
| W4-12 | Go test-double extraction part 1 (TC-G) | — | superseded by W4-12a/W4-12b/W4-12c (arch-decision-2 BOUND split) |
| W4-12a | App `journalStore` interface satisfied directly by `*state.Store` (split of W4-12) | #244 | merged (2026-11-22T11:27:37Z) |
| W4-12b | `apptest.FaultStore` replaces the 25 nil-in-prod `options` mirrors (split of W4-12) | #257 | merged (2026-11-23T02:13:11Z) |
| W4-12c | One `Recorder` port for the durable callbacks of `execution.Invocation` + `harness.StartRequest` (split of W4-12) | #263 | merged (2026-11-23T07:21:43Z) |
| W4-13 | Wall-clock burn-down part 1 — Go deadlines (TC-F) | #267 | merged (2026-11-23T12:39:21Z) |
| W4-14 | Browser fixture consolidation (TC-I) | #205 | merged (2026-11-21T20:16:14Z) |
| W4-15 | Harness staged driver 5b — split at the W4 reconcile | — | superseded by W4-15a/W4-15b |
| W4-15a | Harness JSONL decoder leaf (`internal/harness/linejson`) | #222 | merged (2026-11-22T01:41:50Z) |
| W4-15c | Claude adapter + promotion probe moved to `harness/claude`; close permanence; root shadow constructors dropped (Gemini cand. 04) | #236 | merged (2026-11-22T05:42:58Z) |
| W4-15b | Harness staged driver 5b (DR S5b) | #243 | merged (2026-11-22T11:56:03Z) |
| W4-16 | Python test harness: git fixture + citest (SC S5 + T8) | #224 | merged (2026-11-22T02:34:45Z) |
| W4-17a | Command-queue module out of `daemon` (A1a) | #201 | merged (2026-11-21T17:06:43Z) |
| W4-17b | Run-lifecycle state machine with guarded transitions (A1b) | #213 | merged (2026-11-21T22:06:09Z) |
| W4-19 | Linux host verifiers extracted to `internal/linuxpreflight` | #197 | merged (2026-11-21T19:11:57Z) |
| W4-20 | linux-gate protocol split: wire codec + /proc identity vs gate lifecycle | #198 | merged (2026-11-21T18:57:25Z) |
| W4-21 | `state.go` domain-journal sub-ledgers over one `Store` core (deepening per R8; Gemini §3.2 B5) | #255 | merged (2026-11-23T00:15:33Z) |
| W4-22 | #185 response-loss consumer: record the recovery seal on the in-process stop (behaviour slice) | #266 | merged (2026-11-23T10:50:17Z) |
| W4-23 | Fenced Linux v2 journal view over `LinuxV2JournalCallbacks` (diagnose-first; O1/O3) | — | HOLD — stub; drafted after W4-12c merges and re-measures (O1/O3); arch-decision-2 BOUND; conductor approval |

### Wave 5 — high-risk programs (13 planned; W5-07 and W5-13 dropped)

| Slice | Purpose | PR | State |
| --- | --- | --- | --- |
| W5-01 | Witness scaffolding converge-in-place: one gate, no build tag (DP S-7, D4) | #219 | merged (2026-11-22T00:03:06Z) |
| W5-02 | Containment convergence phase 1: v2 mandatory on Linux (DP S-11a, D3) | — | blocked (D3) |
| W5-03 | ChatPage/scope-hook follow-ups (FE S7b + S8) | #249 | merged (2026-11-22T15:09:37Z) |
| W5-04 | Goal-settle poll removal + wait budgets (FE S11 + TC-J) | #251 | merged (2026-11-22T16:47:40Z) |
| W5-05 | Error-reason coverage + fallback counter (CW-9) | #225 | merged (2026-11-22T03:20:32Z) |
| W5-06 | Test-only seam removal (CW-12 remainder) | #199 | merged (2026-11-21T19:24:21Z) |
| W5-07 | Descendant-monitor state machine (DP S-10) | — | dropped (W5 reconcile, decision D) |
| W5-08 | jsdom/browser layer split (TC-K, D15) | #254 | merged (2026-11-23T00:29:32Z) |
| W5-09 | Platform dead test-only helpers (DP S-8) | #203 | merged (2026-11-21T19:50:33Z) |
| W5-10 | Harness capture fixture consolidation (TC-M, D10) | #271 | merged (2026-11-23T15:15:30Z) |
| W5-11 | Source-subject single implementation (SC S9) | #238 | merged (2026-11-22T05:29:43Z) |
| W5-12 | model-routing module split (SC S10) | #242 | merged (2026-11-22T11:42:16Z) |
| W5-13 | ST1005 genuine-case mechanical slice (D8) | — | dropped (W5 reconcile, decision G) |
| W5-14 | `goals.ex` concept split phase 2: Settlement/Recovery/Admission/Commands modules (CCS7 cont.) | #248 | merged (2026-11-22T16:34:52Z) |
| W5-16 | `codex/adapter.go` split: cancel-tracker state machine + RPC session + translator (Gemini §3.2 C13) | #265 | merged (2026-11-23T10:14:21Z) |
| W5-18 | `orchestration.ex` concept split (renamed from W4-18 at arch-decision-2) | #258 | merged (2026-11-23T00:56:49Z) — after the `docs/design/core.md` amendment (#246, 2026-11-22T13:31:59Z) |
| A4 | Core work-item start/cancel/retry eligibility served by `PortalJSON` (Opus cand. 4) | #209 | merged (2026-11-21T21:11:57Z) |
| A5 | Read-cache keys + change→reads invalidation in one frontend module (Opus cand. 6) | #245 | merged (2026-11-22T10:17:47Z) |
| A6 | Raw-byte strictness fixtures in the shared manifest + one Go decode entry (Opus cand. 9) | #250 | merged (2026-11-22T17:01:17Z) — owner ruling L2=b (PR body) |

### Tail W6 — micro-waves (14 planned; W6-12 split; W6-03 merged, W6-06 06a merged, W6-13 and W6-14 landed)

| Slice | Purpose | PR | State |
| --- | --- | --- | --- |
| W6-01 | CI structure finalization: inline program extraction + contracts composite action | #237 | merged (2026-11-22T04:53:22Z) |
| W6-02 | Browser spec wiring per D7 | #260 | merged (2026-11-23T05:52:55Z) |
| W6-03 | `isGoTestBinary` fork removal (DP P-05, D4) | #269 | merged (2026-11-23T14:30:39Z) |
| W6-04 | opencode promote-or-drop | #298 | Phase 1 merged (2026-11-26T07:14:05Z) — Windows surface promoted behind the pinned PE; Linux admission remains fail-closed pending a green dispatched `opencode_native_health` row |
| W6-05 | Containment convergence phase 2: delete the legacy generation (DP S-11b, D3) | — | blocked (D3) |
| W6-06 | cmd extraction: launcher handshake + clone-bootstrap (DR S13) | #252 (06a) | 06a merged (2026-11-22T15:53:05Z); 06b not dispatched (no PR) |
| W6-07 | Frontend route code splitting (FE S13) | #261 | merged (2026-11-23T04:07:25Z) |
| W6-08 | Dead protocol API deletion: goal-envelope family (DR F-07, D5) | #231 | merged (2026-11-22T03:32:44Z) |
| W6-09 | Remove always-null `GoalAttentionFeed.unavailable` (CW S12, D2) | #264 | merged (2026-11-23T09:08:03Z) |
| W6-10 | Elixir lint/coverage flips | #274 | merged (2026-11-24T01:26:56Z) |
| W6-11 | Styler adoption + duplication burn-down (D12, D16) | #268 | merged (2026-11-23T13:44:14Z) |
| W6-12 | Wall-clock burn-down part 2 + duration/coverage ratchets (TC-F/TC-B cont.) | #275 | split recorded at the W6 reconcile; both halves delivered in #275 (2026-11-24T04:52:28Z) |
| W6-12a | Wall-clock burn-down part 2 — test files only, no `ci.yml` | #275 | merged (2026-11-24T04:52:28Z) |
| W6-12b | Ratchet flips + jscpd step (last `ci.yml` writer) | #275 | merged (2026-11-24T04:52:28Z) |
| W6-13 | Lockfile-registry gate: zero tarball keys + proven canonical install registry → named "unproven by URL" (exit 0, not verified); zero + non-canonical or unknown registry → exit 2; recorded off-policy entry → exit 1 under unchanged policy; replace three live-lockfile test inputs with fixtures. Install-root declaration policy: see [W6-13 T2 correction](#amendment-log). | #329 | merged (2026-11-30T16:32:01Z) — squash `84c2ca00…` of head `bb559a08…`; the R-side quoted-key row the inline review forced is appended as RG-9 and bound **after** landing by an independent review (`ReviewLockKey`: SHIP-WITH-NITS, no code defect) |
| W6-14 | Router-invalidation coverage test: tolerate the Phoenix 1.8.16/1.8.17 prepare representations, fail closed, and preserve the at-least-one assertion | #321 | delivered; T2 bound; landed at `11c088e0c43e7e3e00d2ccbc159d93aa392755ce`; CI run `46257709898` succeeded for landing head `2b1e1fae88c928ec9641ba6687e445ae9abb4b3b` (`control` and `coverage-control` passed) |

### Blocked, parked and dropped items

- **W5-02 — blocked (D3).** Unblock: (1) an owner-approved design amendment updating
  `docs/design/harness.md` for the OmO/OMP/generic/workspace Linux-owner policy and the host
  prerequisites, and (2) a dispatched `linux-native-v2-acceptance` run green for each kind's exact
  binary on a qualifying host. Six dispatches exist (2026-11-19 to 2026-11-27): one cancelled
  while awaiting approval and five failed, so there are zero green runs. Do not dispatch before
  both conditions exist.
- **W6-05 — blocked (D3).** Unblock: W5-02's amendment and green per-kind acceptance, plus the
  phase-1 soak; the plan's W5-07 dependency is moot — W5-07 was dropped and its monitor code
  stays the deferred live path until a future convergence. W6-06 (cmd extraction) stays HOLD;
  the arch-decision-2 removal of its W6-05 dependency (no code dependency) is proposed and
  awaits owner confirmation (owner question 2).
- **W6-04 — unfrozen (Q6=F2).** Phase 0 landed the 2.4.1 re-anchor
  (`docs/evidence/rf-acc-opencode-reeval-2026-11-25.md`); Phase 1 merged as #298
  (2026-11-26T07:14:05Z), promoting the Windows surface behind the pinned PE. Linux admission
  stays fail-closed until the dispatched `opencode_native_health` row is green; the frozen
  `shared` OpenCode legs' F2-exclusion is re-anchored with the D3 amendment.
- **W5-07 — dropped (W5 reconcile, decision D).** The single terminal-predicate acceptance already
  holds at base (`endsMonitor()`), and the re-scope could not compile inside the owned set; no
  branch, no reservation; the existing monitor code stays the deferred live path.
- **W5-13 — dropped (W5 reconcile, decision G).** Optional under D8; the reviews disputed whether
  the genuine-case set is non-empty and both measurements are recorded in the contract; the churn
  PR is not worth it. No branch, no config change — the ST1005 exclusion stands.

## Done when

- Every non-blocked, non-parked, non-optional slice is merged, or dropped with its reason recorded
  in the Amendment log and its contract's disposition; W5-07 and W5-13 are the recorded drops.
- Every lint and coverage gate is live per its staging, each carrying its owning slice or an
  explicit carry recorded either way:
  - Credo strict — W6-10 ratchets it blocking against a committed baseline;
  - golangci-lint (both GOOS), strict ESLint, ruff and shellcheck/actionlint — no owning slice
    today: each is carried to `docs/TODO.md` with its current count;
  - the changed-file jscpd gate — W6-11; coverage floors — W6-10/W6-12 (after W2-17's advisory
    plane); duration ratchets — W6-12.
- The blocked and parked items (W5-02, W6-04, W6-05/W6-06) are carried into `docs/TODO.md` with
  their unblock conditions, so nothing silently disappears when this goal archives.
- A closure evidence record under `docs/evidence/` maps every slice — merged, dropped, blocked,
  parked or optional-taken — to its PR and merge commit, carries the SHA-256 of each slice's
  binding contract revision, and is independently reviewed; this goal archives only after the
  owner's verdict is recorded. No model declares completion.

## Amendment policy

The owner's 2026-11-21 authorization lets the conductor amend this goal while the program runs:
the design evolves with implementation and this file tracks it instead of freezing contract bytes.
The per-slice contracts (outside the repository) remain the binding acceptance text for each
slice; this goal records the program's shape, decisions and status. Nothing changes silently:
amendments fall into three tiers, and every one is appended to the [Amendment log](#amendment-log)
— append-only, never edited retroactively — with its date, what changed and why.

- **T1 — status and fact refresh.** The conductor corrects status rows and facts in place and logs
  the refresh with the date and the `origin/main` sha the rows were derived from at the `gh` and
  branch snapshot time. No review gate.
- **T2 — scope, slice add/drop/split, Done-when, conductor rules (C1-C3), or any design-decision
  change.** The conductor may amend under the owner's standing authorization (2026-11-21), but
  the amendment takes effect only after an independent review by a different model than the
  writer; the log entry records the authority, the review by reference, the date, and the revision
  the amendment's evidence binds. Pre-review implementation is allowed (workers may be dispatched
  speculatively before the review), but no PR carrying such a change merges until the review is
  reconciled and the decision is marked bound; each such PR's evidence must bind the SHA-256 of
  the reviewed (possibly amended) contract, and a contract amended in review requires the
  implementation to be re-verified against it. Scope and acceptance are never rewritten to fit
  delivered work.
- **T3 — closure and archive.** The closure evidence record is independently reviewed and the
  owner's verdict is recorded before this goal archives; no model declares completion, and the
  conductor cannot close this goal on its own authority.

Working rules: each slice PR body carries the SHA-256 of the contract revision it dispatched
against — the contracts are mutable files outside version control, so the digest pins the binding
acceptance text — and the closure evidence record carries the same digests, so a reviewer can
reproduce which acceptance text a merged slice met. Status rows are edited in place; T2
amendments also edit the body in place and log date/what/why/authority/review. The plan snapshot
stays verbatim apart from its provenance header and one placeholder normalization.

### Amendment log

- **2026-11-21 — goal recorded mid-program.** The refactor program is recorded as goal 0010 after
  W1 (14 slices) fully landed: W2 is largely in review or pipeline, four W3 slices are in review
  and one is in pipeline, and W4-W6 are queued behind their contracts. No earlier amendment
  applies.
- **2026-11-21 — T1 status refresh.** Status rows and facts re-derived from `gh` and the live
  branches at `origin/main` `a503eab7`: #161 (W2-04) and #163 (W2-03) merged; W2-07, W2-17 and
  W3-04 have pushed branches without a PR; W2-01, W4-03, W4-04 and W4-06 have work in their
  worktrees; #183 (`build/frontend-dev-deps`) is the consolidated npm bump; the W4/W5 reconcile
  reports and the W6 review pair are recorded. Gate rows and slice counts were corrected in the
  same pass.
- **2026-11-21 — T2: the independent review reconciliation.** The independent Opus review of
  PR #182 (review 1, `182-opus-review-1.md`, 2026-11-21, bound to `b2850ebd`; findings P1-1,
  P2-1-P2-5 and P3-1-P3-5) is applied: the amendment policy above is tiered and this log becomes
  the append-only audit trail; the mandate is recorded as the owner-approved amendment permitting
  non-additive changes for W6-08/W6-09 only; the conductor rules are renamed C1-C3; the Done-when
  lint bullet names each gate's owner or carry; closure now requires an independent review and the
  owner's verdict. Authority: the owner's standing authorization (2026-11-21); review by
  reference as cited.
- **2026-11-21 — T2: W4-15 split; W5-07 and W5-13 dropped.** Recorded from the W4/W5 contract
  reconciles under independent two-model review: W4 reconcile decision E3 splits W4-15 into
  W4-15a (JSONL decoder leaf) and W4-15b (staged driver); W5 reconcile decision D drops W5-07
  (its single-predicate acceptance already holds at base) and decision G drops W5-13 (optional;
  premise disputed, both measurements recorded). Authority: the conductor's reconcile decisions
  under the owner's standing authorization; reviews by reference: the W4/W5 contract reviews and
  reconcile reports (parts a and b, 2026-11-21).
- **2026-11-21 — T1 status refresh (round 2).** Status rows and facts re-derived from `gh` and
  the live branches at `origin/main` `7954836`, gh snapshot 11:01Z: #160, #162, #164 and #166
  merged; #184-#189 opened (W2-07, the witness-latch fix, W2-17, W3-04, W2-01, W4-06); W3-02,
  W3-03, W3-12, W4-03 and W4-04 have pushed branches without a PR; #183 remains the consolidated
  npm bump. The W6 rows are re-derived from the W6 contracts and both W6 reviews in the same
  pass.
- **2026-11-21 — T2: round-2 review; W6 rows, D6 and the mandate label corrected.** The
  independent Opus review of PR #182 round 2 (`182-opus-review-2.md`, 2026-11-21, bound to
  `bfd81bc9`) is recorded as the independent review of the round-1 amendment text (T2), and its
  findings are applied: W6-09 is the program's only non-additive mandate slice — W6-08 deletes
  caller-free Go decoders and changes no v1 wire — and the design-amendment duty is added to
  W6-09's binding contract as a Conductor decision (owned set gains `docs/design/protocol.md`
  and `docs/design/frontend.md`); every W6 row is re-derived from the contracts and the two W6
  reviews (W6-03 and W6-06 show HOLD, W6-12 is split into 12a/12b); the D6 row is corrected to
  the W4 review reconcile's resolution (keep all ten ack stages — the shrink premise is
  disproved; W4-05 delivers the single-source derivation only); contracts written before
  2026-11-21 that spell C1/C2 as D1/D2 are recorded as the same rules. One binding-contract edit
  remains for the W6 reconcile: the W6-03 and W6-05 contracts still list the dropped W5-07 as a
  dependency and must strike it. Authority: the owner's standing authorization (2026-11-21);
  review by reference as cited.
- **2026-11-21 — T2: the W6 reconcile recorded.** The W6 reconcile (the conductor's fold of the W6
  DeepSeek and Opus contract reviews) is recorded in the contracts' binding
  `## Conductor decision` sections: W6-03 stays HOLD — the durable-handoff capability is supplied
  through the W4-12 reshape (proposed in arch-decision-1; pending review — see the arch entry
  below) and the contract is re-drafted after W4-12; W6-06 stays HOLD pending
  an owner re-scope (drop the W6-05 dependency) plus a 06a/06b split; W6-12 splits into W6-12a
  (test-only burn-down) and W6-12b (`ci.yml` flips + jscpd, last `ci.yml` writer), so the `ci.yml`
  lane ends at W6-12b; W6-07's stale-chunk policy, W6-10's Credo ratchet (the Done-when line is
  corrected to the ratchet) and W6-09's A4 prerequisite (proposed in arch-decision-1; pending
  review — see the arch entry below) are recorded. Pending contract work: the
  W6-03 re-draft (after W4-12) and the W6-05 unblock strike their stale W5-07 dependency, the
  W6-03 chain order is rewritten to W5-09 → W5-01 (both) → W6-03, and the W6-12a/12b contracts
  are written before dispatch. Authority: the conductor's reconcile decisions under the owner's
  standing authorization; reviews by reference: the W6 contract reviews
  (`w6-contract-review-ds-1.md`, `w6-contract-review-opus-1.md`).
- **2026-11-21 — T1 status refresh (round 3).** Status rows and facts re-derived from `gh` and the
  live branches at `origin/main` `7954836`, gh snapshot 11:36Z: #190 (W3-12) and #191 (W4-04)
  opened; the pipeline set is now W3-02, W3-03 and W4-03; #184-#189 remain in review; #183
  remains the consolidated npm bump; the merge facts are unchanged since the round-2 refresh. The
  W6 rows are re-derived from the W6 contracts with the W6 reconcile folded in, in the same pass.
- **2026-11-21 — T2: round-3 review; D-number qualifier and W6 gate rows corrected.** The
  independent Opus review of PR #182 round 3 (`182-opus-review-3.md`, 2026-11-21, bound to
  `457be4d8`) is recorded as the independent review of the round-2 amendment text (T2), and its
  findings are applied: contracts written before the C1-C3 rename use D1 for C1 only where it
  labels frozen/byte-identical surfaces and D2 for C2 only where it labels LOC report-only, so a
  D-number naming an owner-decision topic (W6-09's "D2 (binding)" on
  `GoalAttentionFeed.unavailable`) keeps its owner-decision meaning; W6-03's gate chain shows
  W5-09 → W5-01 (both) → W6-03; W6-01 adds #180 to the merge-first set; W6-07 and W6-09 mark
  #164/#163 merged; W6-06 is labelled blocked (D3, via W6-05) with HOLD for owner re-scope +
  split; W6-12's rows show the reconcile-recorded split with the 12a/12b contracts pending.
  These corrections and the W6-reconcile entry above take effect with the passing review round.
  Authority: the owner's standing authorization (2026-11-21); review by reference as cited.
- **2026-11-21 — T1 status refresh (round 4).** Status rows and facts re-derived from `gh` and
  the live branches at `origin/main` `7954836`, gh snapshot 11:51Z: #192 (W3-03,
  `refactor/rf-w3-03-elixir-fixtures-2`) and #193 (W4-03,
  `refactor/rf-w4-03-runner-decomposition`) opened after the round-3 snapshot, so the pipeline set
  is now W3-02 only; #178-#181 and #184-#191 remain in review; #183 remains the consolidated npm
  bump; the merge facts are unchanged since the round-2 refresh (#166 is still the last merge, at
  08:58:51Z). The arch-decision-1 hold/queue marks in the W4/W6 rows are the T2 entry below, not
  this refresh.
- **2026-11-21 — T2: round-4 review applied; the Credo-ratchet wording corrected.** The
  independent Opus review of PR #182 round 4 (`182-opus-review-4.md`, 2026-11-21, bound to
  `174db266`) is recorded as the independent review of the round-3 amendment text: it verified
  the round-3 corrections and reviewed the W6-only reconcile folds, finding them consistent (the
  arch-sourced parts stay unreviewed — see the next entry). Its P2-1 finding is applied: the
  non-negotiable invariant (`:37-38`) and the Program shape (`:50-51`) now carry the rule the
  Done-when already states — a gate becomes blocking either at count zero or as a ratchet against
  a committed baseline that may only decrease; never by suppression — so the goal no longer
  contradicts its own invariant. That wording is a conductor-rule/acceptance change (T2; the
  round-4 review accepted the substance) and takes effect with the independent review of this
  entry. The P3-1 fixes are applied: the log is one list again, the W6-06 split ids read 06a/06b
  everywhere, and this entry supplies the review of the W6-only reconcile folds that the
  W6-reconcile entry could not cite from the contract-draft reviews. Authority: the owner's
  standing authorization (2026-11-21); review by reference as cited.
- **2026-11-21 — T2: arch-decision-1 recorded; pending independent review.** Conductor
  architecture decision `refactor/arch-decision-1.md` (conductor-authored 2026-11-21 under the
  owner's authorization for the giant-file splits) is recorded as a Tier-2 amendment that is
  **pending independent review**: a dual review (Opus + DeepSeek) is dispatched and the decision
  has not been reconciled or marked bound (the Opus side has begun appending review items); the
  split-pattern review `gemini-split-pattern-review-1.md` covers the split pattern only. Until
  the review is reconciled and cited here, nothing in the decision binds. W4-17a, W4-19 and
  W4-20 were dispatched before the review (pre-review implementation: their worktrees hold
  implementation work under the queued contracts); under the T2 rule above that is allowed, but
  no arch-derived PR merges until the review is reconciled and the decision is marked bound, and
  each such PR's evidence binds the SHA-256 of the reviewed contract — a review-amended contract
  requires the implementation to be re-verified against it. What it proposes: the W4-07 reshape
  (its Conductor decision supersedes W4-07's Change, Owned files and clauses 1-3 — the Payload
  bucket is dropped; the new scope is DbLocks/EventsReceipts/PayloadContracts/RunFence); the
  W4-12 reshape (real seams plus one RunJournalRecorder interface), whose contract is not yet
  drafted; new slices W4-17a, W4-17b, W4-19, W4-20, A5 and W5-14, plus A4 — core work-item
  eligibility (proposed; no binding contract yet) — with every arch-derived PR's merge gated on
  this entry's review; a C1 relaxation for deepening slices (internal interfaces may change where
  a contract labels the slice deepening; wire, persisted, error/log text and CI-pinned test names
  stay frozen); and dispatch holds on W4-01, W4-07, W4-12, W4-13 and W4-15b until their contracts
  are rewritten. Every contract drafted from arch-decision-1 — including W4-18, W4-21, A4 and
  any §G proposal such as W4-15c, W5-15, W5-16, W5-17, whether drafted before or after this
  entry — is under the same pending review. The tables above mark the arch-derived parts
  accordingly: the five held rows, W4-17a/W4-19/W4-20 in flight with landing gated, and the
  W6-03/W6-06/W6-09 arch-dependent parts pending. Authority: the owner's standing authorization
  (2026-11-21); review by reference: pending (dual review dispatched).
- **2026-11-21 — T1 status refresh (round 5).** Status rows and facts re-derived from `gh` and
  the live branches at `origin/main` `7954836`, gh snapshot 11:56Z: the gh facts are unchanged
  since the round-4 snapshot — #192 (W3-03) and #193 (W4-03) remain open, W3-02 is still the only
  no-PR branch, and there are no merges since #166 (08:58:51Z). The W4/W6 arch marks (including
  W4-17a/W4-19/W4-20 as pre-review implementation) are the T2 entry below, not this refresh.
- **2026-11-21 — T2: round-5 review applied; the pre-review rule recorded.** The independent
  Opus review of PR #182 round 5 (`182-opus-review-5.md`, 2026-11-21, bound to `4e5e02bb`) is
  recorded as the independent review of the round-4 amendment text (the Credo-ratchet wording and
  the round-4 fixes); it accepts them, so those entries are now effective. Its P2-1 finding is
  applied: the arch entry above no longer denies pre-review dispatch — it records that W4-17a,
  W4-19 and W4-20 were dispatched before the review (pre-review implementation) — and the T2
  rules now carry the adopted rule: pre-review implementation is allowed, but no arch-derived PR
  merges until the arch-decision review is reconciled and the decision is marked bound; each
  such PR's evidence must bind the SHA-256 of the reviewed (possibly amended) contract, and an
  amended contract requires the implementation to be re-verified against it. Its P3-1 finding is
  applied: a catch-all sentence covers every contract
  drafted from arch-decision-1 — including W4-18, W4-21, A4 and any §G proposal (W4-15c, W5-15,
  W5-16, W5-17), drafted before or after the entry. This rules addition and this entry take
  effect with the independent review of this entry. Authority: the owner's standing authorization
  (2026-11-21); review by reference as cited.
- **2026-11-21 — T2: arch-decision-2 rulings recorded; the arch record corrected.** The
  independent Opus review of PR #182 round 6 (`182-opus-review-6.md`, 2026-11-21, bound to
  `0ad994c5`) is recorded as the independent review of the round-5 amendment text (the
  pre-review rule and the arch catch-all), which it accepts; those entries are now effective.
  Its P3-1 finding is applied: W4-01, W4-12 and W4-15b already carry their architecture-reshape
  Conductor decisions (superseding Change, Owned files, Dependencies and clauses 1-3), written
  2026-11-21 with the W4-07 reshape (W4-01 19:50 local, W4-12 19:51 local; W4-15b's section is
  present), so the "not yet drafted" reading is corrected and the hold condition reads "until
  the reshaped contracts are bound by the arch review". The arch state: both independent
  reviews of arch-decision-1 completed with VERDICT amend — Opus
  (`refactor/arch-decision-review-opus-1.md`) and DeepSeek
  (`refactor/arch-decision-audit-deepseek-1.md`) — plus the Gemini split-pattern review
  (`gemini-split-pattern-review-1.md`, VERDICT changes). The conductor reconciled them in
  `refactor/arch-decision-2-rulings.md`: the daemon lane is W4-17a → W4-17b → W4-01 → W4-12a →
  W4-12b → W4-12c → W4-22 → W4-13 (W4-13 also after W4-15b); W4-18 is renamed W5-18 and held
  for a `docs/design/core.md` amendment; A6 is held for owner sign-off; the #185 response-loss
  consumer becomes the behaviour slice W4-22; and the rulings carry the per-slice amendments
  (R2-R12) the affected contracts absorb. A verification review round follows before the decision
  is marked BOUND; until then no arch-derived PR merges (the pre-review rule above stands, and
  evidence binds the bound contract's SHA-256 — an amended contract requires re-verification).
  The W4 rows now show W4-12 superseded by W4-12a/W4-12b/W4-12c with W4-22 added and the holds
  and in-flight gates re-based on arch-decision-2; the W5 table adds W5-18 (held). Authority:
  the owner's standing authorization (2026-11-21); reviews by reference as cited.
- **2026-11-21 — T2: arch-decision-2 bound.** Verification round 1
  (`refactor/arch-decision-2-verify-opus.md`, `refactor/arch-decision-2-verify-deepseek.md`)
  returned VERDICT amend from both reviewers (Opus and DeepSeek); the conductor accepted every
  required change and applied it as amendments V1-V10: V1 no production refusal in W4-17b —
  transitions perform exactly the base writes, returns and errors for every state the base
  processes, including states with no base branch, and no new error path; the invariants the
  base does not check are pinned by tests only; V2 O7 reversed — effects keep their base
  position (under the lock where the base runs them there) and the post-unlock move is deferred
  to a separate behaviour slice that requires a deterministic interleaving test and independent
  review; V3 R2's frozen set widened to goroutine/channel behaviour and ordering, timing
  constants, and the assertions and fixture state of CI-pinned tests — for every mutant a
  deleted test killed at base, a HEAD test kills it, and at least one such killing test predates
  the slice or is accepted by the independent reviewer; a contract's stricter clause overrides
  R2, and only the conductor assigns the deepening label; V4 W4-07's `validate_contract/3` moves
  into the existing `SymmetryControl.Goals.ContractValidation`, and W4-07's HOLD adds W3-14 and
  W3-15; V5 W4-12b records per migrated test the base-vs-HEAD nil-store decision outcomes, with
  lost branches kept covered by a named pre-existing test; V6 W4-21 gains per fenced-CAS site a
  named test that fails when that site's fence check is removed, with the `go test -list` and
  SKIP-list gates kept; V7 O5 corrected — W6-03's capability supplier is W4-12c's Recorder
  handoff-capability query, and the re-draft follows W4-12c; V8 W6-06's missing `> HOLD:` marker
  added; V9 W4-22's citation head-qualified (`state.go:3786` at `79548368` / #185 head
  `e62afa4`, `:3849` at `origin/main` `52bdffd2`); V10 `refactor/arch-decision-2-contracts.tsv`
  regenerated after all edits. The same binding reconciles the open-item rulings
  (`refactor/arch-decision-2-open-rulings.md`, O1-O28; the round-1 reviews checked conformance,
  e.g. DeepSeek §2), whose T2-class changes are: W4-23 added and held (O1/O3); the W6-06
  W6-05-dependency removal, proposed and pending owner confirmation (O26; owner question 2,
  `refactor/owner-questions.md`); W4-17b's dispatch gate on #185 (O20); and the
  `goals_test.exs` writer order W3-10 → W3-14 → W3-15 → W4-07 → W5-14 (O18). Round 2
  (`refactor/arch-decision-2-verify-opus-r2.md`,
  `refactor/arch-decision-2-verify-deepseek-r2.md`) returned VERDICT bind from both (Opus and
  DeepSeek), and the conductor marked the decision BOUND (2026-11-21;
  `refactor/arch-decision-2.md`, status line BOUND). The decision's subject revision is
  `origin/main` `79548368` (#185 evidence at `e62afa4`); the round-2 reviewers re-checked at
  `origin/main` `4d46511`. The 29 contract SHA-256 digests in
  `refactor/arch-decision-2-contracts.tsv` (TSV digest
  `46d43fc5604da856f21d4a66c438dbb57a39775677ae79a7c0e83016208a57a8`) are the binding acceptance
  text; the arch-derived PRs (W4-17a, W4-19, W4-20) may now land once each PR's review
  re-verifies against the bound contract, and the holds remain per each contract's markers.
  In place, this entry rewrites (PR #207) the Status paragraph, the W4/W6 shape bullets, the
  Wave 4 heading, the W4 rows W4-01/W4-07/W4-12/W4-12a/W4-12b/W4-12c/W4-13/W4-15b/W4-17a/
  W4-17b/W4-19/W4-20/W4-22, the W5 rows W5-03/W5-04 (R12: the A5 gate), the W6 rows W6-01
  (R13: W5-01 removed from the `ci.yml` chain), W6-03/W6-06/W6-09, the W6-05 bullet and the
  W3-10 row, and adds the missing rows W4-15c/W4-21/W4-23/A4/A5/A6/W5-14/W5-16. Authority: the
  owner's standing authorization (2026-11-21); reviews by reference as cited. This entry takes
  effect with the independent review of this PR (T2 rule).
- **2026-11-22 — T1 status refresh.** Status rows and facts re-derived from `gh` and the live
  branches at `origin/main` `c7ee8a4c`, gh snapshot `2026-11-21T16:10Z` (round 6). PRs whose
  status changed since the round-5 snapshot: merged — #137, #165 (W2-09), #167/#169/#170/#172
  (dependabot), #180 (W3-16), #182 (goal 0010 lands on main), #183 (the consolidated npm bump),
  #184 (W2-07), #188 (W2-01), #190 (W3-12), #192 (W3-03), #193 (W4-03), #194 and #196 (W3-02);
  opened — #195 and #197-#206, of which #197 (W4-19), #198 (W4-20), #199 (W5-06), #200 (W3-07),
  #201 (W4-17a), #202 (W3-10), #203 (W5-09), #204 (W3-13), #205 (W4-14) and #206 (W4-05) are in
  review. Rows updated in the same pass: W2-01/W2-07/W2-09/W3-02/W3-03/W3-12/W3-16/W4-03 to
  merged; W3-07/W3-13/W4-05/W4-14/W5-06/W5-09 to their new PRs; W3-01's `ci.yml` gate, W2-17's
  lane note, W4-11's npm-bump fact and the W6-01 gate list (R13); and the merged-dependency
  notes in the gated rows (W3-08, W3-09, W3-14, W3-15, W4-02, W4-16, W5-01, W5-05, W5-11,
  W5-12, W6-08, W6-09, W6-10, W6-12a). The pipeline set is now empty apart from A4 (worktree;
  no PR); still open: #168, #171, #178, #179, #181, #185-#187, #189, #191 and #195.
- **2026-11-22 — T1 status refresh: comment-policy sweep dispatched, delivered and record-bound.**
  The owner's 2026-11-22 comment policy (`refactor/comment-policy.md`) was appended to every
  in-flight slice's prompt; the program-wide sweep slice (`goal-comment-policy-sweep`, held until
  the pre-policy land queue merged) then ran against `origin/main` `f1fe1e59` with the candidate
  set frozen there (the eight later slices `9f82fd8e`–`cca92284` are post-dispatch and own their
  comments; plan §1). It dispositioned the 6,074 candidate comment lines the 68 program commits
  after `a3039f0` added on `main` across 212 files: deleted 2,609 · compressed 3,135 · kept 286,
  plus 44 classifier false positives left byte-identical (totals re-bound to the delivered revision
  at the apply stage and to the review-fix compression, plan §11.6; 195 of the 212 candidate files
  changed by the sweep, 14 byte-identical to `f1fe1e59`, three more differing only through merged
  `main` content). The per-file table is in
  `docs/plans/2026-11-22-comment-policy-sweep-plan.md` (§9/§10/§11); the per-line inventory and the
  workstream record are kept as off-repo run artifacts (row count, sha256 and regeneration commands
  in plan §11.1); the moved module intent is recorded in the owning slice plans (§10.6); and the
  gate evidence — including per-file language-parser strip-proofs (212 candidate files PASS
  against `origin/main` `cca92284` at the shipped head, plan §11.5) — is in
  `docs/evidence/comment-policy-sweep-2026-11-22.md`. The debt the deleted comments recorded is
  filed under `docs/TODO.md` ("Comment-policy sweep: debt the deleted comments recorded").
  Delivered as branch `refactor/comment-policy-sweep` (sweep commits `16a7e7d3`/`0399d5f1` +
  `origin/main` merges + the apply-stage and review-fix record changes): committed on the branch,
  not yet merged, so no status row above moves on this entry's account.
- **2026-11-28 — T1 status refresh.** Conductor-side T1 corrections to the `## Status` tables and
  the facts in that section; no scope, slice, Done-when or decision text changed. Status rows were
  re-derived from `gh` and the live branches at `origin/main` `ea54bc91` (previous snapshot
  `c7ee8a4c`), gh snapshot `2026-11-28T05:43Z`: 67 slice rows changed state; the only open PRs are
  seven dependabot bumps (#312-#318). Two facts could not be derived from `gh`: (1) the status of
  W6-06's owner re-scope (Q7/A0) — no PR or run evidence exists; (2) whether the four merged PRs
  whose ids have no row in this file (#273 `rf-a3-adapter-policy-kind-vocabulary`, #253
  `rf-k4-schema-stripped-map`, #262 `rf-w3-17-migration-tests-async`, #256 `rf-w5-02a`) are
  recorded goal-0010 slices — they carry no table row and no amendment-log entry here.

- **2026-11-28 — T2: fund W6-13, the lockfile-registry gate repair.** At `ea54bc91`
  (unchanged at `1ced43d0`) the gate checks 405 recorded tarball URLs and exits 0; #315 at
  `924fc804` omits those clauses, changes only the jscpd subtree in the remaining lockfile, and
  exits 2 under the existing gate. pnpm can omit reconstructible URLs; this does not prove which
  registry generated #315. For a usable lockfile with zero `tarball` keys, read the committed
  `.npmrc` that the guarded pnpm install consumes at its workspace root. Permit exit 0 only when
  the declaration is present and the install context establishes canonical resolution for the
  default and every applicable scoped or named route. If the declaration is missing, malformed,
  not consumed, overridden, or insufficient to establish any applicable route, exit 2. A host
  probe, command-line assertion supplied only to the gate, or pnpm default is not evidence. The
  named `unproven by URL` line identifies the lockfile, the canonical registry and the declaration
  in the guarded context; it is not a verified URL pass.

  The narrow owned-file exception is the new, credential-free root `.npmrc`, the existing
  provenance invocation blocks where necessary, and `docker/control.Dockerfile` to copy those same
  declaration bytes into `/workspace` before `RUN pnpm install --frozen-lockfile` and bind the
  check to that image install. Verify consumption by pinned pnpm in the actual contexts, including
  both callers of the contracts action and Control at the workspace root. Removing the Dockerfile
  copy, or routing a used scope to a noncanonical registry while leaving the default canonical,
  must prevent the named exit-0 outcome. No other registry configuration, dependency pins,
  lockfiles, install commands or flags, action steps, CI suites, or exit-1 host-policy thresholds
  change. Preserve the existing positive recorded-URL verdict and unusable-lockfile refusal. Do
  not add a gate to the two presently ungated host installs.

  A recorded invalid or off-policy entry still exits 1 with unchanged thresholds and diagnostics.
  **Testimony limit:** When the lockfile records no tarball URLs, the gate cannot bind any individual
  package to a tarball URL. It reports the effective install registry only; it does not establish
  which registry generated the lockfile, verify integrity, or attest to what bytes were fetched.
  **Fixture detail:** Replace each of the three live-lockfile test inputs with a deterministic
  fixture preserving its original guarantee, including default-path coverage, with its own red
  mutant. Keep the PyYAML differential fixture nonempty and add a separate named zero-URL arm.
  An empty or collection-valued `tarball` is a recorded entry, not the zero-key case. The positive
  recorded-URL behavior and its output stay byte-identical.
  **Scope and order:** No Mix/Hex work. This slice addresses the observed stop on #314–#318 without
  lockfile regeneration; green jobs require new evidence. W6-13 follows W6-12b in the serialized
  Tail W6 `ci.yml` writer lane, from current main, with no overlapping writer. Tail W6 goes from
  12 to 13 planned slices. W6-14 is not bound by this entry. No dispatch before W6-13's own
  contract is independently reviewed and bound.

  **Authority:** the owner's standing authorization (2026-11-21). **Independent review:**
  `findings/0010-t2-amendment-review-5.md` (APPROVE for recording W6-13), reviewing
  `findings/0010-unregistered-slices.md` at SHA-256
  `47a1f7806cb2d17382c2af1d35cb74224737910f8e41b557b6cb6e515b53cfa8`
  against `origin/main` `1ced43d0e4a617327a03418124ea0177a9cdc83c`. Under T2, this amendment
  takes effect only upon recording this independent review by reference in this entry.
  It records the scope decision, not a bound implementation contract or a verified CI result.

- **2026-11-28 — Factual attribution only; no slice registration.** Attribute #262 (W3-17),
  #256 (W5-02a), #273 (A3) and #253 (K4) to goal 0010 without registering them as compliant.
  The four PRs merged, but their dispatch-contract digests are absent from their PR bodies and
  historical binding was not established. Defer the table, count and decision edits until the
  owner rules. Any prospective rebind must be independently verified and dated as new evidence,
  with the original omission retained. This entry does not establish D3 acceptance or alter
  any owner decision.

- **2026-11-29 — T2 correction: W6-13 reads both install-root declaration files.**
  Under the amendment policy (`docs/goals/0010-refactor-program.md:373–398` at `9ca6be29`),
  this entry corrects only the interpretation of the funding sentence at `:664–665`:
  “For a usable lockfile with zero `tarball` keys, read the committed `.npmrc` that the guarded
  pnpm install consumes at its workspace root.”
  **Evidence:** `findings/0010-pnpm-registry-precedence-probe.md:11–15,54–65,109–175,198–216,232–249`,
  run `46117018375` executed scratch revision `7569b045916ec338fa1ed452a00049cd6682b46a`,
  based on `9ca6be29`, with verified pnpm 12.17.0 in a clean runner home.
  Either `pnpm-workspace.yaml` (`registry:` / `registries:`) or `.npmrc` (`registry=` /
  `@scope:registry=`) can supply an ordinary route. When both declare the same route, the
  workspace file wins (S3 default, S6 scope). The separate host observation used pnpm 12.23.0
  with a configured user-level `.npmrc`: its project default was masked, while its project
  scoped `.npmrc` was consumed. The run did not separate those two confounders
  (`findings/0010-pnpm-registry-precedence-probe.md:335–353`).
  **Gate consequence:** resolve each ordinary route from the two install-root files, with
  `.npmrc` fallback only on a workspace declaration's absence for that route, never when the
  declaration is unusable or unsupported. On zero recorded URLs, require an explicit canonical
  default and validate every declared scope, not just scopes in the lockfile. Report each
  route's source and refuse different parsed values for the same route across files as
  `declared but overridden`, naming both sources and values. Bind supported workspace route
  keys after optional file-leading BOM removal, with exactly one nonempty mapping document;
  unsupported escaped route syntax refuses on zero URLs, not as a read/parse failure
  (`findings/0010-t2-amendment-review-7.md:29–35,45–51`). Different parsed assignments to
  one ordinary default or scope route within `.npmrc` also refuse on the zero-URL arm, with a
  named duplicate diagnostic, both values and `.npmrc` path; equal parsed values do not conflict.
  Workspace duplicate keys, including equivalent quoted spellings, remain preflight refusals.
  These duplicate and disagreement rules are gate policy, not observations of pnpm errors
  (`findings/0010-t2-amendment-review-6.md:26–48`; delivered gate `:532–553,684–745`). No
  declaration is a gate refusal, not absence of pnpm's built-in default. The unchanged gate-only
  `--registry` seam bypasses both declaration files, even when blank; it is outside measured
  precedence and not evidence for the install (`:664–669`; delivered gate `:613–618`).
  **Delivered vs. replacement:** `2e766eb1` (gate SHA-256
  `bbaf330b67733cd73ff75681356a636dd5680207ff836073c29e3348430fa4de`) is the delivered revision
  being corrected, not the replacement. In the independent A–K gate fixtures it refused three
  required passes: A/E have a canonical `.npmrc` default with a silent/absent workspace file;
  H has the default from `.npmrc` and the scope from the workspace file. A–K produced no
  false-green exits. Outside A–K, at least two false greens were reproduced on the delivered
  bytes: a double-quoted top-level `"registries"` mirror with a canonical default, and a
  file-leading UTF-8 BOM hiding a used workspace mirror scope. Both are required fixes in this
  slice, not residuals. Supplemental L passed while omitting the `.npmrc`-only scope; distinct
  canonical-value disagreements were also reported outside the battery. This is a bounded
  fixture result, not a pnpm install measurement or a count of all possible false greens
  (`findings/0010-w6-13-t2-review-1.md:7–25,65–93`; `findings/0010-w6-13-t2-audit-ds.md:151–176`).
  The replacement must meet the amended contract; the named outcome, testimony, recorded-URL
  policy, invocation and shipped values are unchanged (`:664–688`).
  **Authority:** the conductor under the owner's standing authorization of 2026-11-21
  (`:368–388`), subject to the independent review that binds this amendment. C1 permits only
  contract-authorized and test-pinned diagnostic/test-name changes (`:105–107`). The body now
  references this entry at W6-13 (`:323`, under `:397–398`); prior log text remains verbatim.
  **Reconciled history (not approval):** `findings/0010-w6-13-t2-review-1.md` returned FIX-FIRST
  on v1 SHA-256 `0f70b68c90ce0d239fdf636862c7c8af614990b7f967ad6b8e81c351c1d5849f`;
  `findings/0010-t2-amendment-review-6.md` returned FIX-FIRST on v2 SHA-256
  `89bec32fb4a0cb6f067fb63641bc594e8989166a5c6cda629f244e86f056f0ae`;
  `findings/0010-t2-amendment-review-7.md` and `findings/0010-w6-13-t2-audit-ds.md` returned
  FIX-FIRST on v2.2 SHA-256 `35a2c84e7e1b757a2a8036282bdefe070673b62a95ece59f67afeb4abcb653ee`.
  The v2.2 writer and both v2.2 reviewers measured `ghc/gpt-6.2-sol` with no fallback; those
  reviews did not establish different-model independence. The scope-funding review at
  `:699–705` did not review this correction.
  **Accepted independent correction review and bound contract:** the independent binding
  reviewer returned `SHIP-WITH-NITS` in `findings/0010-w6-13-t2-binding-review-ds.md`
  (SHA-256 `005b4ffb068c27a9e5027e751e0bc39de2b3360ca014fdc13a152efc2fb43a1f`). Its measured
  `model_receipt` was `tencent-litellm/deepseek-v4.1-flash-fast` (variant `high`;
  `resolvedModelIsFallback` unknown), different from the v2.3 writer's measured
  `ghc/gpt-6.2-sol`. The review verified the v2.3 correction (SHA-256
  `5945b937463e59b68afec2c1408b9b02a65ef5372afd3c2e8155418f7bdaf50a`), confirmed all 21
  reconciliation rows F1–F8, R1–R7 and A1–A6, and bound `contracts/rf-lockfile-registry-gate.md`
  (126,645 bytes) as the acceptance contract, with `D_dispatch` SHA-256
  `b097b1fbbd18526b3d76ae00ced48f709d0d1cdccba5cb50b3749e09abe8b0c5`. Its pre-amendment
  digest was `a19215ecea1c04b2cb65cfb955b241c1dee9f705f2a2377e918d896c6da6116c`.
  **Gate 1, before dispatch:** independent different-model review of this correction, its
  reconciliation, and binding the reviewed amended contract digest all precede dispatch.
  The general speculative-dispatch allowance (`:380–388`) does not bypass W6-13's specific
  no-dispatch-before-review-and-binding rule (`:695–698`). If contract bytes change before
  dispatch, repeat Gate 1; record the actual dispatch contract SHA-256 immutably in the PR.
  **Gate 2, before merge:** independently verify the frozen replacement against the bound
  contract. Preserve the original dispatch digest in the PR; a later acceptance amendment
  needs different-model re-review, reconciliation, renewed binding and frozen re-verification,
  with a separately labeled verified digest and matching append-only log/closure references
  (`:380–398`). Record actual shipped-byte guarded outcomes and a separate pinned pnpm
  source-discriminating witness in each relevant layout: both contracts-action callers,
  Control at the workspace root, the Compose image and its separate host install. Equal
  shipped defaults, static COPY and warm success cannot identify which file won; a fetch
  claim needs positive access evidence. Missing COPY invalidates guarded Compose acceptance,
  not necessarily the host gate's exit; keep the noncanonical used-scope refusal (`:672–678`).
  **Gate 2 residual (binding review N3):** the escape fixtures are a sample, not exhaustive.
  A top-level-only scanner repair could still mishandle a combined nested quote/comment key.
- **2026-11-29 — T2: fund W6-14, the router-invalidation coverage test repair.** Phoenix 1.8.17
  changed the private prepare representation and #312 exposed the old test's closure assumption.
  Preserve the compiled pipeline probe and its at-least-one assertion; tolerate the two known
  representations and fail closed, not silently. The conductor's 2026-11-29 decision replaces
  a pinned `FunctionClauseError` with any raise on the unsupported prepare path that fails the
  test on the inspected pins; in particular 1.8.16 lacks `Route.prepare/3` and raises
  `UndefinedFunctionError` for unsupported non-closure input. The original dispatch stays
  unchanged. A duplicate-publish assertion is a separate slice
  (`findings/0010-w6-14-dispatch-text.md:21-30,43-65`; `findings/0010-w6-14-t2-draft-review.md:74-94`).

  **Scope and order:** Own only `control/test/symmetry_control_web/router_invalidation_coverage_test.exs`
  and `docs/plans/2026-11-28-router-coverage-test-plan.md` in #321. No product, pin or workflow
  change; the `ci.yml` writer lane is unchanged. This filing adds the W6-14 row after W6-13
  in Tail W6 and changes both planned counts from 13 to 14. Require #321 exact-head green plus the
  M1 and clause-2 logs on identical test bytes. The recovered dispatch does not mention #312;
  the rebase requirement was in the unbound proposal, and a rebased green run is the dependency
  bump's own gate, not a W6-14 landing condition (`findings/0010-unregistered-slices.md:160-191,295-307`;
  `findings/0010-w6-14-panel-reconciliation.md:32-44`).

  **Authority:** the owner's standing authorization (2026-11-21). **Prior code review:**
  `findings/0010-w6-14-review.md` and `findings/0010-w6-14-audit-ds.md` (both FIX-FIRST for PR #321 at
  `1ced43d0e4a617327a03418124ea0177a9cdc83c..cc77a336759fe550fff5e58cbe3e3b4e86189b4b`), reconciled by
  `findings/0010-w6-14-panel-reconciliation.md:32-57` on the one #312 provenance disagreement.
  The earlier same-model reports do not complete the required code panel or approve the contract bytes.

  **Reconciled landing code panel:** `findings/0010-w6-14-review.md` is the Sol half, read at
  `cc77a336759fe550fff5e58cbe3e3b4e86189b4b` and carried forward on the unchanged test blob.
  `findings/0010-w6-14-records-binding-review-ds.md` is the different-model half; it closes the model-receipt
  gap and verifies the corrected plan and supporting evidence at `4075b67fb341784ebfef29c5485344c028e821b8`.
  The conductor adopted the audit's dispatch reading in `findings/0010-w6-14-panel-reconciliation.md`.
  Sol reviewer `model_receipt: ghc/gpt-6.2-sol; resolvedModelIsFallback=false`; genuinely different DeepSeek auditor `model_receipt: tencent-litellm/deepseek-v4.1-flash-fast; resolvedModelIsFallback=false`
  (measured in each reviewer’s own runtime records).

  **Independent T2 review:** `findings/0010-w6-14-records-binding-review-ds.md`
  (SHIP-TO-APPLY) reviews the contract text and filing edits in frozen v3 of `findings/0010-w6-14-t2-draft.md`
  (SHA-256 `a6e073d06331d59d2dcff6bb0d18f796930dee41e468f06f50e8e22565caa048`) and reconciles the
  two Sol delta reviews, `findings/0010-w6-14-t2-draft-review.md` and
  `findings/0010-w6-14-t2-draft-v2-review.md` (same-model adjudication, not binding approval).
  Writer `model_receipt: ghc/gpt-6.2-sol; resolvedModelIsFallback=false`; reviewer `model_receipt: tencent-litellm/deepseek-v4.1-flash-fast; resolvedModelIsFallback=false` (different models).
  Reviewed contract: `contracts/rf-w6-14-router-invalidation-coverage.md`, SHA-256
  `fec2ef9d91ec6f23b66fe958dc7775fb250a91c62cdd45e46f53ca4c9d54e66e`. Evidence reviewed: PR #321 at `4075b67fb341784ebfef29c5485344c028e821b8`, with test blob `1c2dd4f853aaf3c04e0eb2b0daa0d6e84ee97282`.
  Run `46237228850` was green on that pre-pointer head and tested merge `8e52f65bdff6e75d9a9afda281119423c71dc478`
  into `bd68ebe6137011a231bf6c7ed8aa9319bb515450`, tree `f93703a67bd799095a96840d34806ccbc149029f`.
  M1 run `46114612826` was red at the route assertion in both Control jobs;
  clause-2 run `46114623074` was green in both. The clause-2 lock identity to #312 at
  `f65729e2` and the Hex advisory counts are inherited from the earlier audit and plan,
  not re-derived in the binding review.
  A pre-pointer positive run is not landing-head evidence. Preserve the dispatched acceptance text separately as
  `findings/0010-w6-14-dispatch-text.md` at SHA-256
  `d0d280262593603e3d1a4e1c6c62516d91085df86894a06054a72f7c1b5f923a`.
  **Decision: T2 bound by this filing.** The reconciled code panel and independent T2 review
  above satisfy the review gates. The pointer-bearing successor still needs its own green tested
  merge tree, including `control` and `coverage-control`, before queueing
  (`docs/goals/archive/0010-refactor-program.md:370-398`).

- **2026-11-29 — T1 status refresh (W6-14; no gate).** Corrected the W6-14 row from `gh` and `origin/main` at `11c088e0c43e7e3e00d2ccbc159d93aa392755ce`: #321 landed at `11c088e0c43e7e3e00d2ccbc159d93aa392755ce` at 11:41:23Z. Run `46257709898` succeeded for landing head `2b1e1fae88c928ec9641ba6687e445ae9abb4b3b`: `control` and `coverage-control` passed (`coverage-control`: 1164 passed, 21 skipped); `record-cleanliness` and `citation-existence` were skipped. Earlier runs are not landing-head evidence: `46256734882` succeeded for `41a28ee448d7a8ebad7793511074e643d80de55f`, and `46237228850` succeeded for `4075b67fb341784ebfef29c5485344c028e821b8` on tested merge `8e52f65bdff6e75d9a9afda281119423c71dc478` (`findings/0010-w6-14-records-binding-review-ds.md`).

- **2026-12-01 — T2 proposal: W6-13 binds or refuses registry keys quoted in `.npmrc`.**
  PR #329's inline review identified a zero-URL false green at `e29a2ce8`: a canonical
  workspace default and `"@radix-ui:registry"=https://ms-feed.pkgs.example/` in `.npmrc`
  passed without reporting the scope, while the unquoted declaration refused. RG-8's
  quoted-key rows govern workspace keys, not `.npmrc`; the retained `.npmrc` rows do not
  enumerate key quoting. Add an R-side row to `contracts/rf-lockfile-registry-gate.md`,
  without rewriting RG-8 or any dispatched row. Bind simple outer single and double
  quotes before resolving routes or detecting duplicates. Refuse registry-shaped keys
  outside the supported spelling by name on the zero-URL arm; preserve recorded-URL
  verdicts, file precedence, and the gate-only flag boundary.
  **Authority:** the owner's standing authorization (2026-11-21). **Review status — corrected
  2026-12-01:** the wording above originally asserted a pre-merge binding that did not hold;
  binding happened **after** this change merged, so that sentence is replaced by what was
  measured. The independent different-model review of the frozen implementation and of the
  appended R-side row is recorded in the state-root artifact
  `findings/0010-w6-13-t2-post-landing-binding-receipt.md`: it bound head
  `bb559a0846ee95e15cee188e3e202843dc665bfe`, whose tree is identical to the merged
  `84c2ca0042f2…`, with the measured model line
  `tencent-litellm/deepseek-v4.1-flash-fast (variant high)`, and returned `SHIP-WITH-NITS` —
  no defect in the landed gate or its tests. The contract keeps its original `D_dispatch`
  (`b097b1fbbd18526b…`, 126,645 B) beside `D_verified` (`bcade1bf590e8ecb…`, 129,903 B, the
  reviewed row text) and the post-review row amendment (`0d9b4d9696b7b0de…`, 131,157 B).

- **2026-12-01 — T1 status refresh: the W6-13 row, the window's landings, and two record gaps.**
  **W6-13 (lockfile-registry gate) landed** as PR #329, merge `84c2ca0042f2…` (squash of head
  `bb559a08…`, tree-identical). Its wave row is corrected from "not dispatched (contract not yet
  bound)" to the landed state. The R-side quoted-key row that PR #329's inline review forced is
  appended to `contracts/rf-lockfile-registry-gate.md` as **RG-9** and bound **after** landing by an
  independent different-model review (`ReviewLockKey`: SHIP-WITH-NITS, no code defect in the landed
  gate or its tests); the pre-merge-bound wording this entry previously carried was corrected in a
  companion records change (PR #333, merge `fb5e004f…`). Gate 2's Compose-image leg, the previously
  open owner item, was carried out with a scratch runner against the frozen head and is recorded in
  the state root's `findings/`.
  Also landed in the same window and recorded here for completeness: the **Pi-row diagnostics**
  slice (PR #331, merge `c90e68f1…`) — no credentialed acceptance run preceded its landing; a second
  credentialed run was dispatched afterwards to read the new prints; the changed-file **jscpd
  partial-move recognition** (PR #332, merge `bab5cecc…`), whose independent review records one
  bounded surviving false-green shape that lies inside the approved per-line credit design and asks
  for a pinning test rather than a code change; and the goal's **closure evidence record**
  (`docs/evidence/0010-refactor-program-closure-2026-12-01.md`, PR #334) is in review. The goal does
  not archive until the owner's verdict is recorded.
  Two record gaps are named rather than silently carried: the blocked items **W6-05** and **W6-06b**
  were absent from `docs/TODO.md` and are being added in a companion records change; and the closure
  record cannot recover the snapshot contract revisions for **W4-23, W4-13, A6 and W6-03** (all 29
  live files named by the architecture manifest differ from the cited snapshot), so those rows cite
  the measured current bytes and say so. **W4-23**'s HOLD row has no slice in its measured contract —
  recorded as an open mapping question for the owner, not resolved here.
  Tier: **T1** — status and fact refresh only; no acceptance, scope, slice or Done-when change.

- **2026-12-01 — the owner's verdict on this goal, and the owner's answers to the open questions.**
  The closure evidence record landed as PR #334: merge `3a816f0c…` (squash), whose tree is identical
  to the landed PR head `ccf04cd5…` — a catch-up merge. Precisely: `ccf04cd5…` and `a40d26d3…` differ
  only in this goal file and `docs/TODO.md`, which came in from `main`; the record file itself is
  byte-identical at `ccf04cd5…`, `3a816f0c…` and `a40d26d3…`
  (blob `83faa915…`); and `3a816f0c…` and `ccf04cd5…` share one tree. Two content reviews ran in
  separate sessions of `tencent-litellm/deepseek-v4.1-flash-fast` (variant high) and wrote their
  reports **outside** the state root, at `Q:/scratch-ReviewClosure/report.md` and
  `Q:/scratch-ReviewClosure2/report.md`; the state root keeps only the landing summary of them. The
  first bound `8308fb63…` and returned SHIP-WITH-NITS with one quantified nit (the record said "25
  prefix-reproduced / 4 unrecovered" where the count is **23 / 6**); the nit was applied, and the
  second bound `49ec47cd…`, re-derived the count itself — all 29 manifest rows, every byte prefix of
  each named file, and both disputed values against all 204 contract files — and returned
  **CONFIRMED**, naming only a stale table heading. That heading and two row labels were then
  corrected in `a40d26d3…` **following that reviewer's recommendation** (its report offers which rows
  to change; it does not supply the committed wording), so the last change carries no further content
  review of its own. Landing also produced a provenance marker inside the state root
  (`findings/334-marker.md`, `m365/claude-opus-5.5`), which is the lane's evidence receipt, not a third
  content review.
  **The owner's archival verdict, recorded 2026-12-01: the goal may archive** — recorded after the
  record landed, which is the order the owner chose. It is the owner's decision, attributed as such,
  not a model's completion claim; and the record's own disclosed limits are part of what the owner
  accepted when making it: the record maps all 113 wave rows to their PRs and merge commits, but
  **6 of the 29 architecture-snapshot contract revisions cannot be recovered** (all 29 live files
  differ from the cited snapshot values), so those rows cite the measured current bytes and say so
  rather than presenting them as historical binding evidence. Recorded with the verdict:
  - **Owner question 2**: architecture decision 2's removal of the W6-05 dependency for W6-06 stands,
    and W6-06 stays **HOLD**. The answer was already recorded as L4=a in the state root's
    `refactor/owner-questions.md` and is confirmed again here, which reconciles this goal's earlier
    "proposed and awaits owner confirmation" prose with it. Since then the R14 diagnosis was recorded
    (`refactor/drafts/w6-06-r14-diagnosis.md`), its resulting 06a/06b split is recorded in the 06b
    contract, and 06a merged (#252). **06b remains HOLD for that contract's green live acceptance run
    on a qualifying host** — that is the gate, not a further re-scope.
  - **W4-23's mapping question stays open** and remains in `docs/TODO.md`: the wave row is HOLD while
    its measured contract records `no slice`; the owner has not ruled on the conflict.
  - **Nothing about the blocked items changes**, and their conditions are deliberately **not**
    restated as one: W5-02 keeps the owner-approved `docs/design/harness.md` amendment plus per-kind
    green acceptance, W6-05 keeps W5-02 plus the phase-1 soak, and W6-04 keeps its fail-closed Linux
    admission until its dispatched `opencode_native_health` row is green. The owner chose to pursue
    the host verification on this machine's local WSL2 rather than procure a host; it was measured
    (`findings/0010-wsl2-host-verification.md`) and **passed only the credential-free probe** — the
    installed-owner acceptance requirements remain unmet, so no condition, assertion or caveat is
    relaxed.
  - **The CI flake work is split as the owner decided**: only the `daemon` job's race step is being
    fixed (the unbounded fixture waits in the `opencode` harness); the `compose` step stays recorded
    as a known flake, distinguished by re-running the same commit rather than chased.
  - **The third credentialed acceptance run follows the pi-row diagnostics slice**, which is
    instrumenting the gap the second run exposed (the bridge is prepared, the executor is never
    reached) before another run is spent.
  The archive move itself — this file into `docs/goals/archive/`, with its own relative links and the
  goals index updated — is a separate mechanical change, so that a decision record is not conflated
  with a wide path rewrite.
  Tier: **T2** — it records an owner decision (the verdict, the confirmation of a previously deferred
  authority question, and the disposition of the open items). It changes no acceptance condition, no
  slice, no Done-when wording and no blocked item's unblock condition.

## Known follow-ups

Carried alongside the program, not slices in it:

- **Witness-spine flake.** `TestProductionLinuxContainmentWitnessSpine/daemon_sigkill_after_lease_arm_before_resume`
  stalls at the stop-receipt barrier, tracked in `docs/TODO.md` ("Production Linux containment
  witness: stop-receipt barrier stall awaiting a diagnosable occurrence"); diagnose the next
  occurrence from the restarted daemon's exported log tail and do not raise the 45 s bound.
- **Dependabot npm lockfiles vs `check-lockfile-registry.py`.** The eleven dependabot PRs
  #167-#177 came from W1-01; the npm family (#173-#177, to be superseded by the consolidated bump
  #183 on `build/frontend-dev-deps`) must not land a lockfile whose tarballs point at a mirror
  registry — the open canonical-registry work is tracked in `docs/TODO.md`
  ("Lockfiles must carry canonical registry URLs").
- **Go stdlib advisories — fixed 2026-11-22.** The advisory `govulncheck` step reported 12 Go
  standard-library vulnerabilities while the CI pin lagged the fixes; CI now pins
  `go-version: 1.27.4` at all eight workflow sites and the hosted run reports none. Closure record:
  `docs/archive/CLOSED-TODO.md` ("CI Go toolchain: bump past the stdlib advisories").
- **Pre-existing username paths in two scripts.** `scripts/ci/omo-native-evidence.py` and
  `scripts/ci/opencode-v2-support-witness.py` still carry the operator's username in committed
  default binary paths. Pre-existing DLP debt, named here by repository path only; no slice or
  gate owns it today.
