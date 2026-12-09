# Codebase Simplification & Package Adoption Audit

Status: **normative v2 debt-removal & dependency plan**; companion to [README.md](README.md).
Grounded in reproducible static inspection of the working tree; all projected v2 line counts are **engineering forecasts**, never cited as measured savings or standalone security proof until cutover gates pass.

---

## 1. Verified Baseline Footprint & Counting Method

**Exact Census Method**: Local working-tree text files under the five roots (`daemon/`, `control/`, `scripts/`, `contracts/`, `frontend/`), excluding `deps/`, `_build/`, `node_modules/`, `dist/`, `control/priv/static/`, and `daemon/**/testdata/`, skipping NUL-bearing binary files, counting LF-delimited physical lines (including an unterminated final line). Test/fixture partition: `daemon/**/*_test.go`, `control/test/**`, `contracts/fixtures/**` + `*.test.mjs` + `*.type-test.ts`, `frontend` `*.test.{ts,tsx}` + `test-{setup,harness}.*`, and `scripts` `*test*` / `*witness*`. *(Note: Physical footprint includes generated schema bundles/types, migrations, and JSON fixtures alongside hand-authored source.)*

| Root | Total Files | Non-Test Files | Test/Fixture Files | Non-Test Lines | Test/Fixture Lines | Total Physical Lines | Primary v1 Footprint Drivers |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| `daemon/` | 601 | 312 | 289 | 177,815 | 183,895 | **361,710** | Dual-UID Linux containment stack (`175` files / `115,290` lines); generated `schema_bundle.json` (`45,380` lines); custom JSON file journals (`internal/state/`); binary SHA-256 promotion gates. |
| `control/` | 314 | 184 | 130 | 46,389 | 73,598 | **119,987** | `goals.ex` + `goals/**` (`44` files / `17,698` lines); `integrations.ex` + `integrations/**` (`20` files / `7,099` lines, incl. `2,858`-line `ProviderAccess`); `43` numbered Ecto migrations (`6,622` lines + `4,881`-line `goal_0006_migration_test.exs`). |
| `scripts/` | 124 | 76 | 48 | 29,477 | 29,424 | **58,901** | Dual-UID Linux witness scripts (`linux-v2-native-witnesses.sh`, `literal-pid-reuse-helper.c` `1,332` lines, `install-linux-owner.sh` `1,137` lines) + v1 receipt helpers. |
| `contracts/` | 323 | 56 | 267 | 13,699 | 15,014 | **28,713** | `contracts/v1/` (`22` source schemas / `5,313` lines), Effect codegen + `contracts/ts/*` (`9` files / `4,524` lines), `generated/ts/*`, `249` valid/invalid schema fixtures + `13` raw wire fixtures (`264` files / `13,903` lines under `fixtures/`). |
| `frontend/` | 87 | 58 | 29 | 12,127 | 12,439 | **24,566** | React `19.3.1` + `effect@3.22.4` (`services/api.ts` `989` lines, `services/realtime.ts` `416` lines) + ESLint `--max-warnings 229`. |
| **5-Root Total** | **1,449** | **686** | **763** | **279,507** | **314,370** | **593,877** | *(4 non-script roots = **1,325 files / 534,976 total lines / 250,030 non-test lines**.)* |

### Diagnosis of True Architectural Bloat vs. Retained Obligations

1. **Dual-UID Linux Sandbox (`175` daemon files / `115,290` lines + `32` Linux script files / `18,203` lines)**:
   v1 built a root-installed dual-UID (`A`/`B`) C launcher/gate (`native/linux-gate/`, `cmd/symmetry-linux-launcher/`), `pidfd` peer verification (`tcp_peer_linux.go`), cgroup/ptrace supervisors (`containment_supervisor_linux.go`, `supervisor_linux_*.go`), and quarantine clone copiers (`clonebootstrap/`, `linuxreadback/`). Retiring the dual-UID machinery deletes ~133k lines across `daemon/` and `scripts/`, while **preserving** `WaitTurn` vs. `WaitStopped` process-tree termination (`process_unix.go` / `process_windows.go`) for physical `(instance_id, worktree_id)` writer safety.
2. **Executable SHA-256 Promotion Gates (`executable_digest.go`, `83` lines + per-adapter hash checks)**:
   `executable_digest.go` hashes resolved CLI binaries and blocks capability **promotion** when an auto-updated CLI differs from `testedExecutableHash`. v2 deletes the binary hash comparison while **keeping** `bounded_probe.go` (`101` lines) probe timeouts, clean env setup, and `harness/types.go`'s compact `Probe`/`Start` + launch/stop barrier contracts.
3. **CLI Flag Restrictions (`omo/profile.go` vs. `omp/argv.go` vs. `claude/adapter.go`)**:
   Specifically, `omo/profile.go` (`rpcArgs`) forces `--no-extensions --no-skills --no-context-files --no-prompt-templates --tools read,write`; `omp/argv.go:19-86` allowlists those flags and restricts `--tools` to `read,edit,write,bash`; and `claude/adapter.go` rejects non-empty profile args. v2 enables team-synced skills/rules/MCPs on member instances while isolating external PR triggers on dedicated automation instances (`daemon-harness-and-automation.md` §3).
4. **Custom VCS Mutation Broker vs. Retained Idempotency (`integrations/**`: `20` files / `7,099` lines)**:
   Within `integrations/` (`19` files / `6,682` lines) + `integrations.ex` (`417` lines), `provider_access.ex` + `provider_access/**` is `6` files / `2,858` lines (paired with `change_action.ex`, `provider_action_controller.ex`, and Go `pi_provider_bridge.go` `506` lines), while `providers/{github,azure_devops,support}.ex`, `resource_sync.ex`, `syncer.ex`, `auth.ex`, and `http.ex` (`73` lines wrapping `:httpc`) account for the rest. v2 deletes the server-side REST mutation broker and `:httpc` wrapper in favor of instance-local `git`/`gh`/`az`, while **preserving** `intent_reconciliation.ex`'s `succeeded | failed | unknown` external-effect readback discipline on `gdd_stage_intents`.
5. **Subject Hashing Placement (`workspace/subject.go`, `971` lines)**:
   `subject.go` materializes exact-commit `tree_digest` subjects for v1 Goals. In v2, interactive chat turns never hash repository trees (using cheap `GIT_OPTIONAL_LOCKS=0` porcelain status for display), whereas GDD review/gate/PR boundaries **retain** exact Git commit OID freezing and clean-checkout verification (`P0-4`) without custom blob-rehash ceremony.
6. **Local State Store (`internal/state/`: `49` files / `27,684` lines total)**:
   Partitioning `internal/state/` cleanly without overlap: `11` Linux containment/clone state files (`linux_*` + `cgroup_release_linux.go`) = `6,922` lines; `2` provider-bridge files (`provider_action*.go`) = `2,192` lines; remaining `36` core run/session/outbox files (`18` non-test / `8,159` lines + `18` test / `10,411` lines) = `18,570` lines. Replacing custom temp-file JSON journals with a single-writer `modernc.org/sqlite` WAL store removes file-rename/lock plumbing while **retaining** atomic launch markers, fenced outbox replay, stop-receipt persistence, and `switch_id` dedup invariants.
7. **Generated Schema Bundle vs. Raw Wire Semantics (`contracts/` + `daemon/internal/contracts/`)**:
   `contracts/v1/` is compact (`22` files / `5,313` lines), whereas `contracts/scripts/generate.mjs` expands shared `definitions` into `daemon/internal/contracts/schema_bundle.json` (`45,380` lines—generated bulk, not handwritten code!). Meanwhile, the `9` Effect/TS files (`generate-effect.mjs` `497`, `generate-effect.test.mjs` `256`, `check-effect.mjs` `178`, `generated/effect/index.ts` `2,191`, and `contracts/ts/*` `1,402` = **`4,524` lines**; `4,268` excluding `.test.mjs`, `3,956` excluding `.type-test.ts` too) contain two load-bearing modules—`wire-json.ts` (`375` lines: duplicate-key, invalid-Unicode, and unsafe-integer detection) and `semantics.ts` (`409` lines)—plus `13` raw wire fixtures and `249` schema fixtures (many covering chat, capabilities, and task results). v2 deletes Effect codegen and the 45k-line expanded bundle, **carries forward** the raw-wire and semantic negative test cases into `contracts/v2/`, and keeps **JSON Schema Draft 7** (`http://json-schema.org/draft-07/schema#`), which pinned `ex_json_schema 0.11.5`, Go `santhosh-tekuri/jsonschema`, and TS validators all validate natively with zero new Elixir schema dependency.

---

## 2. Disjoint Subsystem Action Matrix (Zero Overlapping File Sets)

Every row below names a **mutually exclusive** file set verified against the 1,449-file census (`0` double-counted files).

### 2.1 `control/` (Elixir / Phoenix)

| Disjoint File Set | Files | Non-Test Lines | v2 Action & Retained Contract |
| --- | ---: | ---: | --- |
| `lib/symmetry_control/integrations/http.ex` | 1 | 73 | **REPLACE** with **`req` (`~> 0.5`)** (outbound redirects disabled on credentialed calls; `Req.Test` stubs). |
| `integrations/provider_access.ex`, `integrations/provider_access/**`, `integrations/change_action.ex`, `controllers/provider_action_controller.ex` | 8 | 2,996 | **DELETE** server VCS mutation broker + standalone advisory-lock `Postgrex` conn; **retain** `succeeded \| failed \| unknown` readback semantics in `gdd_stage_intents`. |
| `integrations.ex`, `integrations/{auth,resource_sync,syncer}.ex`, `integrations/providers/{github,azure_devops,support}.ex` (+ remaining `integrations/` files) | 12 | 4,056 | **COLLAPSE (`→ ~700` lines)**: raw-body GitHub HMAC + ADO HTTPS Basic webhook receivers, transactional delivery dedup, minimal `Req` metadata client. |
| `plugs/{auth,portal_auth}.ex`, `portal_session.ex`, `controllers/portal_session_controller.ex`, `portal_html/login.html.eex` | 5 | 276 | **REPLACE** with server-bound `login_transactions` PKCE cookie auth, delegated `Instance.Enroll` verifier, `recall_mcp_token`, and strict CSRF/Origin checks. |
| `lib/symmetry_control/request_hash.ex` | 1 | 57 | **SIMPLIFY (`→ ~25` lines)**: canonical RFC 8785 JCS SHA-256 everywhere (retire `:erlang.term_to_binary` legacy branches). |
| `lib/symmetry_control/goals.ex` + `lib/symmetry_control/goals/**` | 44 | 17,698 | **COLLAPSE (`→ ~4,800` lines)**: `Workrooms`, `Tasks`, `ExecutionRequests` (concurrent `:readonly` + `:writer` runs), physical `WorktreeClaims`, and OID-bound GDD stages. |
| `portal/invalidations.ex`, `channels/portal_channel.ex` | 2 | 105 | **REPLACE** with `WorkroomChannel` (`cut_seq` snapshot + contiguous `room_events` replay + `client_msg_id` receipts) + advisory `Phoenix.Presence`. |
| `priv/repo/migrations/*.exs` (excluding `.formatter.exs`) | 43 | 6,622 | **SQUASH (`→ ~8` baseline files, `~1,000` lines)** on a fresh PG 18 cutover DB (`uuidv7()`, `IMMUTABLE` FTS `tsvector`, `dream_batch_claims`, `cloak_ecto`). |

### 2.2 `daemon/` (Go + C) & `scripts/`

| Disjoint File Set | Files (NT / Test) | Lines (NT / Test / Total) | v2 Action & Retained Contract |
| --- | ---: | ---: | --- |
| Linux dual-UID & containment set (`native/linux-gate/**`, `clonebootstrap/**`, `launchercore/**`, `linuxpreflight/**`, `linuxreadback/**`, `cmd/symmetry-linux-*`, `e2e/production_linux_*`, `platform/{*linux_owner*,anchor_*,tcp_peer_linux*,containment_*,supervisor_linux_*,linux_cgroup_v2_*,linux_ptrace_*,linux_supervisor_*,clone_aliasing_linux*,helper_v2_anchor*,identity_linux*}`, `workspace/linux_clone_*`, `authority/*linux_clone*`, `app/{linux_*,recovery_linux_test.go,recovery_containment_linux*,terminate_linux*,journal_store_linux*}`, `execution/{linux_*,process_launcher_linux*,identity_linux_test.go}`, `state/{linux_*,cgroup_release_linux.go}`) | 175 (`113` / `62`) | `52,764` / `62,526` / **`115,290`** | **DELETE** dual-UID C/Go sandbox (including `app/recovery_linux_test.go` `251` lines; plus `32` Linux witness/installer files / `18,203` lines in `scripts/`, while keeping evidence-check scripts like `model-routing-source-subject.py` adapted to v2 GDD OIDs). **Retain** `process_unix.go` / `process_windows.go` `WaitStopped` containment. |
| `harness/executable_digest.go`, `codex_probe*.go`, `claude_probe_test.go`, `harness/*/{probe,probe_*,probe_promotion_*,probe_live_*}.go` | 18 (`8` / `10`) | `1,651` / `1,976` / **`3,627`** | **DELETE** `HashExecutableFile`; **keep** `bounded_probe.go` (`101` lines) deadlines/env isolation + honest semver/transport capability probing. |
| `harness/omp/argv.go`, `harness/omo/profile.go`, `harness/claude/adapter.go` | 3 (`3` / `0`) | `1,111` / `0` / **`1,111`** | **UPDATE** to allow synced skills/MCPs on member instances while enforcing clean-home/no-repo-hooks on `automation` instances. |
| `internal/state/**` (excluding Linux & `provider_action*` rows) | 36 (`18` / `18`) | `8,159` / `10,411` / **`18,570`** | **COLLAPSE (`→ ~2,200` NT lines)** on single-writer `modernc.org/sqlite` WAL (`state.db`), preserving atomic launch markers, fenced outbox, stop receipts, and cursors. |
| `internal/workspace/subject.go` + `subject_test.go` | 2 (`1` / `1`) | `971` / `1,870` / **`2,841`** | **SIMPLIFY (`→ ~350` NT lines)**: `GIT_OPTIONAL_LOCKS=0` porcelain display state + GDD commit OID freeze & clean disposable checkout verifier. |
| `app/pi_provider_bridge*.go`, `control/client_provider_action*.go`, `state/provider_action*.go` | 8 (`3` / `5`) | `1,707` / `2,338` / **`4,045`** | **DELETE** custom broker bridge; replace with `internal/vcs` (`git`, `gh`, `az devops invoke`) + `action_key` readback. |
| `daemon/internal/contracts/**` (incl. `45,380`-line `schema_bundle.json`) | 5 (`3` / `2`) | `48,470` / `575` / **`49,045`** | **REPLACE (`→ ~3,500` NT lines)**: build step copies compact Draft 7 `contracts/v2/*.schema.json` into `daemon/internal/contracts/schemas/` for legal `//go:embed` + `santhosh-tekuri/jsonschema` + raw wire scanner. |

### 2.3 `contracts/` & `frontend/` (TypeScript)

| Disjoint File Set | Files (NT / Test) | Lines (NT / Test / Total) | v2 Action & Retained Contract |
| --- | ---: | ---: | --- |
| `contracts/scripts/{generate-effect,generate-effect.test,check-effect}.mjs`, `contracts/generated/effect/index.ts`, `contracts/ts/*` (`wire.type-test.ts` + `generate-effect.test.mjs` = `2` test files / `568` lines) | 9 (`7` / `2`) | `3,956` / `568` / **`4,524`** | **DELETE** Effect AST generator & `effect` runtime; **port** `wire-json.ts` raw UTF-8/duplicate-key/safe-int64 scanner + `semantics.ts` rules into lightweight TS/Go/Elixir v2 boundary validators. |
| `contracts/v1/**`, `contracts/generated/ts/**`, `contracts/fixtures/**`, remaining scripts | 314 (`49` / `265`) | `9,743` / `14,446` / **`24,189`** | **REPLACE** obsolete Goal ceremony schemas with single-dialect **JSON Schema Draft 7** (`contracts/v2/`, `"$schema": "http://json-schema.org/draft-07/schema#"`), validated identically across Elixir `ex_json_schema 0.11.5`, Go `santhosh-tekuri/jsonschema`, and TS `valibot`/codegen over shared positive/negative fixtures after raw-wire scanning. |
| `frontend/**` | 87 (`58` / `29`) | `12,127` / `12,439` / **`24,566`** | **CLEAN REWRITE** on Solid `2.0.5` + `valibot`, **retaining** reconnect/visibility recovery (`realtime.ts`) upgraded to `cut_seq` + contiguous watermark + hidden-tab coalescing (`--max-warnings 0`). |

---

## 3. Mature Package Custody & Durability Policies (`P2-6`)

Adopting mature permissive (`MIT` / `Apache-2.0` / `BSD`) libraries eliminates custom plumbing, **not** our responsibility for custody, crash recovery, or claim policy. Each package is judged by concrete operational obligations removed vs. owned:

| Package | Where Used | Plumbing Removed | Custody / Durability Policy Owned by Symmetry |
| --- | --- | --- | --- |
| **`req` (`~> 0.5`)** | `control/` outbound HTTP | Custom `:httpc` charlists (`http.ex`) | Explicitly set `redirect: false` on all credential-bearing calls (preserving `http.ex:33-40` posture), bounded connect/receive timeouts, and `Req.Test` stubs in `:test`. |
| **`joken` + `joken_jwks`** | `control/` Entra JWTs | Custom JWKS HTTP cache | Use `JokenJwks.DefaultStrategyTemplate`'s **built-in** supervised poller (never a second parallel `Req` poller). Symmetry still owns strict `RS256`, fixed-tenant `iss` / signing-key issuer check, `aud`/`scp` class separation, and group-overage fail-closed policy. |
| **`cloak_ecto` (`~> 1.3`)** | `control/` `team_credentials` | Ad-hoc secret handling | Configure ordered key ring (`primary` + retired decrypt-only keys), `mix cloak.migrate.ecto` re-encryption runbook, and backup key-retention rules so historical DB backups remain restorable across rotations. |
| **`Phoenix.Presence`** | `control/` room presence | Custom presence tables | Strictly **advisory** UI indicator (who is viewing/typing); never used as driver lock, run fence, or auth check. |
| **`oban` (`~> 2.24`)** | `control/` jobs & cron | Bespoke timer `GenServer`s | Sole background scheduler; never use Oban insert-uniqueness as a distributed mutex across LLM calls (Dreaming uses PG `dream_batch_claims`). |
| **`modernc.org/sqlite`** | `daemon/` `state.db` | 36-file temp-rename JSON store | **Single writer connection** (`SetMaxOpenConns(1)` for writes + WAL read pool), `busy_timeout = 5000`, periodic `PRAGMA wal_checkpoint(TRUNCATE)`, explicit disk-full (`SQLITE_FULL`) pause/alerting, and crash/ACK-loss replay tests. |
| **`fsnotify`** | `daemon/` collector | Blind short-interval polling | Treated strictly as a **non-recursive wake hint**; a bounded 30s directory/stat walk remains the authoritative source across moves, new subdirectories, and network mounts. |
| **`solid-js@2.0.5` + `@ui-sdk/solid` + `shiki` + `marked` + `valibot`** | `frontend/` | React 19 + Effect 3.22 + 2.2k-LOC codegen | Pin exact `@ui-sdk/*@0.1.0-beta.24` pair behind `src/primitives/`; run raw-wire JSON scan before `valibot`; render Shiki tokens + sanitized Markdown AST (never raw `innerHTML`); bound Worker/store caches in bytes. |

---

## 4. Forecast Footprint Comparison (v1 Measured vs. v2 Target Forecast)

*(Note: Forecast numbers below separate total physical lines—which include the `45,380`-line generated `schema_bundle.json` and `13,903` lines of v1 JSON fixtures—from non-test lines; actual line counts are informational, never an acceptance gate that incentivizes deleting needed negative tests.)*

| Root | v1 Non-Test Lines (Measured) | v1 Total Lines (Measured) | v2 Non-Test Forecast | v2 Total Forecast | Forecast Total Delta |
| --- | ---: | ---: | ---: | ---: | ---: |
| `control/` | 46,389 | 119,987 | ~22,000 | ~48,000 | `-71,987 (-60%)` |
| `daemon/` | 177,815 | 361,710 | ~34,000 | ~68,000 | `-293,710 (-81%)` |
| `contracts/` | 13,699 | 28,713 | ~5,500 | ~11,500 | `-17,213 (-60%)` |
| `frontend/` | 12,127 | 24,566 | ~11,500 | ~22,000 | `-2,566 (-10%, ~3× product scope)` |
| `scripts/` | 29,477 | 58,901 | ~3,500 | ~7,500 | `-51,401 (-87%)` |
| **5-Root Total** | **279,507** | **593,877** | **~76,500** | **~157,000** | **`-436,877 (-74% forecast)`** |
