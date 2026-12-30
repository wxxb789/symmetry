# Daemon Harnesses, Safe Bundle Sync & Execution Continuum

Status: **normative v2 target specification**; companion to [README.md](README.md), [architecture-and-auth.md](architecture-and-auth.md), and [collaboration-and-context.md](collaboration-and-context.md).

---

## 1. Simplified Harness Supervision (Retaining Safety Barriers Without SHA-256 Pinning)

### 1.1 Delete Binary Hash Promotion Gates; Keep Bounded Probing & Stop Proofs
v1's `daemon/internal/harness/executable_digest.go` (`HashExecutableFile`) and `testedExecutableHash` constants are deleted so routine CLI updates no longer block capability promotion. Simultaneously, `symmetryd` **retains** the load-bearing runtime invariants from `daemon/internal/harness/types.go`, `bounded_probe.go`, and `daemon/internal/platform/`:
1. **Bounded Probe Isolation**: `Probe(ctx)` runs under a hard `3s` deadline with sanitized minimal environment, explicit working directory, and process-group cleanup on timeout.
2. **Argument & Env Integrity**: Child `exec.Cmd` argv is constructed directly without shell interpolation, binding the exact `bundle_revision_id` and single selected `credential_source` (`team_credential` OR `instance_local`) at run start.
3. **Distinct Turn vs. Process-Tree Stop Barriers**: `WaitTurn` settles an RPC/stream turn; it never releases occupancy. `WaitStopped` proves OS process-tree termination (Windows Job Object / Linux process-group and descendant sweep). Native session continuity does not carry Run authority; see [writer admission and release](collaboration-and-context.md#32-physical-worktree-identity--mutual-exclusion-instance_id-worktree_id).

### 1.2 Go `harness.Adapter` Contract & Honest Capability Semantics

```go
type Adapter interface {
    Describe() Spec // identity, binary, declared Capabilities
    Probe(ctx context.Context, config ProbeConfig) (ProbeReport, error)
    ValidateReadOnly(argv []string) error
    Invocation(req InvocationRequest) (Invocation, error)
    ParseStreamEvent(raw map[string]any) (StreamEvent, bool)
    BindNativeConfig(req NativeConfigRequest) (NativeConfigBinding, error)
}

type Capabilities struct {
    Start               bool        `json:"start"`
    StreamEvents        bool        `json:"stream_events"`
    Cancel              bool        `json:"cancel"`
    SteerMode           SteerMode   `json:"steer_mode"`            // "native_mid_turn" | "next_turn" | "unsupported"
    Resume              bool        `json:"resume"`
    ReadonlyEnforcement ReadonlyLvl `json:"readonly_enforcement"`  // "os_sandbox" | "tool_flag_only" | "none"
    LocalCccTarget      bool        `json:"local_ccc_target"`      // Evidenced in local `ccc` CLI + verified on host
    ApprovalBridge      bool        `json:"approval_bridge"`
    UsageReporting      UsageMode   `json:"usage_reporting"`       // "exact" | "tokens_only" | "unknown"
}
```

**Amendment (architecture deepening)**: adapters describe a CLI and never start a process, so there is no `Start`/`Session` surface. A turn command becomes a **Launch Plan** only through `registry.Plan` (trusted executable, read-only admission, seed-bound argv, steer mode, stream decoding). Only the **Supervised Run** executes a Run's plan: `internal/execution` wraps the writer or turn process that `internal/supervise` starts and stops. A native RPC or ACP transport would likewise be built on `internal/supervise`, not inside an adapter ([ADR-0005](../adr/0005-control-daemon-execution-lifecycle.md)).

**Discovery vs. Proven Enforcement Rule**: `--version` / `--help` / RPC handshake is a **discovery check**, never proof of sandbox isolation or session-seed fidelity:
- `readonly_enforcement` distinguishes OS/sandbox-enforced read-only (`codex --sandbox read-only`) from CLI tool-flag restrictions (`omp --tools read`, `claude --disallowedTools ...`, where configured MCP servers, child processes, or hooks are **not** OS-isolated) and `"none"`. `tool_flag_only` is **never** relied upon as a security boundary against untrusted external PRs (`§3 Mode 3`), and acceptance reviews always inspect frozen commits/exported packets rather than live writer indices.
- `steer_mode` reports `"native_mid_turn"` **only** when the adapter can verify turn-bound application of a specific `command_id` against the active `turn_id` before turn completion (`collaboration-and-context.md` §4). Harnesses whose RPC steer lacks verified turn-bound application receipts report `"next_turn"` or `"unsupported"`.
- `local_ccc_target` is advertised `true` **only** when the local `ccc` binary is installed, reports a compatible schema version, and lists the evidenced direction (`collaboration-and-context.md` §6.2).

### 1.3 Supported Coding Agent CLI Matrix (v2 Target)

Transports follow [Principle 4](README.md#enduring-design-principles): each harness's native lightweight RPC first, ACP only where it is the harness's primary surface, tracking the latest stable ACP specification.

| Harness Kind | Native Transport | `steer_mode` | Native Resume | Switch Seeding Path | `readonly_enforcement` | Managed Sync Target |
| --- | --- | --- | --- | --- | --- | --- |
| **`claude_code`** (`claude`) | `--print --input-format stream-json --output-format stream-json --verbose` | `next_turn` | `--resume <uuid>` | `ccc continue ... --to claude` else Constructed Context | `tool_flag_only` (+ detached snapshot for gates) | `--mcp-config` / `--append-system-prompt-file` per-run snapshot + `~/.agents/skills/team--*` |
| **`codex`** (`codex`) | `codex app-server` (stdio JSON-RPC 2.0) | `native_mid_turn` (`turn/steer` w/ turn receipt) | `thread/resume` | `ccc continue ... --to codex` else Constructed Context | `os_sandbox` (`--sandbox read-only`) | Per-run `-c` / `CODEX_HOME` overlay or user-accepted diff + `~/.agents/skills/team--*` |
| **`copilot`** (`copilot`) | `copilot --acp` (ACP over stdio) / `copilot -p --output-format=json` (JSONL) | `next_turn` (or `native_mid_turn` only when ACP turn receipt proven) | ACP session load / `--resume` | Constructed Context (or `ccc` if evidenced) | `tool_flag_only` (`--allow-tool` restriction) | `~/.copilot/mcp-config.json` (user-consented merge or per-run config) + `~/.agents/skills/team--*`; transcripts at `~/.copilot/session-state/<session-id>/events.jsonl` |
| **`omp`** (`omp`) | `omp --mode rpc` (JSONL RPC v2) | `native_mid_turn` (`steer` w/ turn receipt) | `--session <file>` | `ccc continue ... --to omp` else Constructed Context | `tool_flag_only` (`--tools read`) | `~/.omp/agent/skills/team--*` + Symmetry-owned rule file |
| **`pi`** (`pi`) | `pi --mode rpc` (JSONL RPC) | **`unsupported` / `next_turn` queue** (`pi/probe.go:208-216`: native steer application is unverified) | `--session <file>` | `ccc continue ... --to pi` else Constructed Context | `tool_flag_only` (`--tools read,grep,find,ls`) | `~/.pi/agent/skills/team--*` + Symmetry-owned rule file |
| **`omo`** (`omo`) | `omo --mode rpc` (JSONL RPC; v1's forced `--no-skills --no-extensions` in `omo/profile.go` removed) | `next_turn` | `--session <file>` | Constructed Context (`omo` not a `ccc` target) | `tool_flag_only` (`--tools read`) | `~/.config/omo/skills/team--*` |
| **`opencode`** (`opencode`) | Loopback `opencode serve` (HTTP V2 + SSE, per-daemon auth token) | `next_turn` | Native session ID | `ccc continue ... --to opencode` else Constructed Context | `tool_flag_only` (`permission` deny) | `OPENCODE_CONFIG` / Symmetry-owned rule include + `~/.config/opencode/skills/team--*` |
| **`dsh`** (`dsh`) | Headless JSONL / RPC stream | `unsupported` (unless turn-receipt proven) | Probed | `ccc continue ... --to dsh` else Constructed Context | `tool_flag_only` | `~/.dsh/skills/team--*` |
| **`antigravity`** (`agy`) | Headless CLI / MCP bridge | `next_turn` | Session handle | Constructed Context (`antigravity` not a `ccc` target) | `tool_flag_only` | `~/.gemini/antigravity/skills/team--*` |

*(Note on v1 flag stripping: `omo/profile.go` forced `--no-extensions --no-skills --no-context-files --no-prompt-templates --tools read,write`, whereas `omp/argv.go` allowlisted those flags and constrained tool names, and `claude/adapter.go` rejected non-empty profile args. v2 removes those restrictions on member interactive instances while keeping strict clean-bundle isolation on external automation instances.)*

---

## 2. Single-Authority Safe Team Harness Sync (`daemon/internal/harnesssync/`)

### 2.1 Single Desired-State Authority & Explicit Executable Trust Gate
1. **One Canonical Source of Truth (`harness_bundle_revisions`)**:
   - Control never allows a Git webhook and a Web UI proposal to diverge as competing authorities. Every approved change produces one immutable, content-addressed **`HarnessBundleRevision`** (`id`, `git_commit_oid`, `manifest_sha256`, `approved_by_user_id`, `approved_at`).
   - Web UI **"Propose to Team"** submissions create a `BundleProposal` diff that either merges as a commit into the configured backing Git repo or (when repo-less mode is selected) appends to the single linear `harness_bundle_revisions` chain only upon **explicit human approval**.
   - **Executable Distribution Warning & Gate**: Because publishing a Skill helper script or `stdio` MCP server command executes code under every developer's OS account, **neither Team Dreaming nor an automated webhook without an approved revision can auto-publish or modify Skills/MCPs**. UI approval displays an explicit `[Executable Config Change]` diff highlighting any `command`, `args`, `env`, or executable script files.
2. **Pull-On-Start + Frozen Per-Run Snapshot Paths**: Phoenix Channel notifications (`team:bundle_updated`) are hints only. `symmetryd` fetches the current `HarnessBundleRevision` into an immutable content-addressed directory (`.../bundles/<manifest_sha256>/`) on startup, WebSocket reconnect, and periodic heartbeat. **At run launch, `symmetryd` binds `runs.bundle_revision_id` and points the child CLI at that immutable `<manifest_sha256>` snapshot directory** (via CLI flags/env overrides or a run-private symlink directory) so background bundle sync **never** mutates skills, rules, or MCP definitions underneath a live CLI mid-turn.

### 2.2 Confined Staging, Owned-File Projection & Zero Unattended Mixed-File Overwrites (`P1-11`)
1. **Confined Staging & Symlink Escape Refusal**:
   - Bundles unpack into `$XDG_DATA_HOME/symmetry/bundles/<manifest_sha256>/` (`%LOCALAPPDATA%\Symmetry\bundles\...` on Windows) after verifying every archive entry has a normalized relative path, **zero `..` components**, **zero symlinks pointing outside the bundle root**, and matching SHA-256 digests.
   - Managed skills project into `~/.agents/skills/team--<slug>` only if the target path either does not exist or carries a matching `.symmetry-provenance.json` receipt. Collisions with an existing user-owned directory/symlink **refuse overwrite** and surface `Conflict (unmanaged path collision)`.
2. **Symmetry-Owned Files First; User-Applied Merge for Shared Mixed Files (No Race-Prone Hash-Then-Rename)**:
   - Because stat/hash-check followed by temp-file rename (`hash -> write -> rename`) is **not** atomic against an editor or CLI saving a mixed user config file in the gap, `symmetryd` **never performs unattended background rewrites of mixed user+team config files**:
     1. **Primary Path (Owned Directories / Includes / Per-Run Flags)**: Project team assets exclusively into **Symmetry-owned directories, dedicated include files, and per-run CLI flags/env vars** (`~/.agents/skills/team--<slug>/`, `~/.config/symmetry/harness/<cli>/`, `--mcp-config <bundle>/mcp.json`, `--append-system-prompt-file <bundle>/TEAM_RULES.md`, `OPENCODE_CONFIG`, Codex `-c` overrides, and `symmetry mcp-proxy` stdio entries with **zero static bearer tokens**).
     2. **Mixed Shared Files Without Atomic Co-Locking**: When a target CLI setting can only live inside a user-edited file (`~/.codex/config.toml`, `~/.claude/settings.json`), `symmetryd` **never** overwrites it unattended in the background; instead it computes a deterministic **Proposed Config Patch / Diff** surfaced in the Portal / `symmetry sync apply` CLI for **explicit user-initiated apply** when the user confirms their editor/CLI is idle.
   - **Never Back Up Unmanaged Keys (Resolves `P0-5`)**: SQLite stores **only** previous **managed non-secret** key values and credential ID references—never copying the user's surrounding unmanaged MCP headers, tokens, or personal settings into `state.db`. `symmetryd sync --rollback` restores or removes only Symmetry-owned keys/files.

---

## 3. Execution Continuum, Immutable Subject Binding & External PR Isolation

### Mode 1: Interactive Co-Working (Cheap Display State)
- Human and agent iterate in the Workroom. `daemon/internal/vcs` computes cheap live display state (`git rev-parse HEAD`, `git status --porcelain=v2 --branch -z`, `git diff --unified=3 HEAD` with **`GIT_OPTIONAL_LOCKS=0`**) for the Right Inspector without hashing repository trees on chat turns.

### Mode 2: GDD Autonomous Pipeline (Immutable OID Subject Binding + Safe Takeover)
1. **Adopting Dirty Interactive Worktrees**: Starting GDD from an interactive Task first creates an explicit checkpoint commit (or detached worktree branch `symmetry/gdd/<task-num>`) over the driver-selected tracked/untracked deliverables so GDD never assumes an initially clean worktree or silently drops uncommitted interactive work.
2. **Immutable Subject Binding, Frozen Policy & Verified PR `head_sha` (`P0-4`, `P1-2`)**:
   - **Honest Publication Boundary (Dedicated Profile vs. Shared Personal OS Accounts)**: Managed exclusive deterministic publication holds **only** when the publication credential lives outside ordinary GDD CLI turns' reachable credential stores (e.g., a separate runner/credential profile where the child OS user has no native `~/.config/gh`, Git credential helper, or `SSH_AUTH_SOCK` push access). When running GDD on a shared personal OS account where coding turns inherit the developer's native `gh`, Git credential helper, or SSH agent, withholding env tokens alone cannot prevent CLI pushes—Symmetry **does NOT claim exclusive deterministic publication**, surfaces `[Shared host VCS credentials reachable by CLI]` in the Task header, and **requires explicit human confirmation before publishing**.
   - At the boundary entering `cross_review`, `verify_gates`, and `open_pr`, `symmetryd` freezes `(subject_commit_oid, contract_rev, check_policy_sha256, bundle_revision_id)` (rejecting uncommitted drift).
   - `cross_review` and `verify_gates` materialize `subject_commit_oid` into a **clean disposable read-only checkout** (`$TEMP/symmetry-verify-<run_id>`, cleaned on exit), running independent cross-family review and the frozen check policy (`check_policy_sha256`) under the frozen `bundle_revision_id`. Every stage receipt binds the full tuple **`(task_id, mode_generation, contract_rev, check_policy_sha256, bundle_revision_id, subject_commit_oid)`**.
   - **Deterministic `open_pr` + Live Source-Ref `objectId` / `headRefOid` Readback**: The deterministic Go publication step pushes `git push origin <subject_commit_oid>:refs/heads/<branch>`, creates/updates or locates the PR (reconciling `action_key` across all PR states `open`/`closed`/`merged`/`abandoned`), and **verifies the live remote source ref OID**: GitHub PR `headRefOid` + source branch ref; Azure DevOps PR `(sourceRefName, targetRefName)` paired with **resolving `sourceRefName`'s live `objectId` in `PR.forkSource.repository.id` when `forkSource` is present** (or rejecting fork PRs for managed GDD publication; using `PR.repository.id` only for same-repo PRs) via the Azure DevOps Git Refs API (`az devops invoke --org ... --api-version 7.1 --area git --resource refs ...`—**never** relying on `lastMergeSourceCommit.commitId`). Success is recorded **only if the live source ref exists and `live_source_ref_oid == subject_commit_oid`**; missing or mismatched refs invalidate (`failed: remote_head_mismatch`). If `HEAD`, `contract_rev`, `check_policy_sha256`, `bundle_revision_id`, or `mode_generation` changes—including after human takeover—prior receipts invalidate and affected stages must re-run (`max_repair_cycles = 2` before `waiting_for_human`).
3. **Atomic `Pause / Take Over` & External-Effect Reconciliation (`P1-6`)**:
   - Clicking **Take Over** atomically increments `tasks.mode_generation += 1`, flips `execution_mode = 'interactive'`, stops stale-generation Oban admissions, and requests End via `abort` commands. The target `pausing` projection is the inverse of the [derived stop barrier](collaboration-and-context.md#7-formal-state-table--required-property-suite), not a stored Run target.
   - Control surfaces in-flight `gdd_stage_intents` with conservative readback (`succeeded | failed | unknown_needs_readback`, verifying live source-ref `objectId` / `headRefOid == subject_commit_oid` before marking any PR intent `succeeded`), and requires fresh `cross_review` + `verify_gates` + live-head-verified `open_pr` on the current `(subject_commit_oid, contract_rev, check_policy_sha256, bundle_revision_id)` upon **Resume GDD**.

### Mode 3: External Webhook & Cron Automation (Strict Trust-Domain Isolation, `P0-2`)
Sender HMAC/Basic verification proves **GitHub or Azure DevOps delivered the webhook**, *not* that an external PR author, fork branch, `.mcp.json`, `.claude/settings.json`, or PR description is trusted. Symmetry v2 separates external triggers without human RBAC:

1. **Externally Isolated Execution Profile Only (`P0-2` — No Shared OS User/IPC/Git Objects/Creds)**:
   - Merely clearing child env vars or setting `$HOME` under the same OS user as `symmetryd` is **not** isolation (a same-UID child with tools could read `symmetryd`'s SQLite/keychain, connect to `symmetry mcp-proxy` user IPC, or inspect unrelated branches/objects in a `--shared` Git object store). External-trigger PR reviews therefore execute **only** under one of two externally isolated profiles (zero custom Linux C sandbox required):
     - **Default Simplest Profile — Tool-Free / Isolated Container Review Over Exported Packet**: The trusted host/Control exports a **bounded, read-only diff + context archive packet** (only `base_oid..head_oid` unified diff, explicitly selected changed-file blobs at `head_oid`, `exportable_to_pr_review = true` docs, and quoted `<untrusted-pr-data>` metadata—**zero `.git` object database, zero unrelated branches/commits, zero repo `.mcp.json`/hooks/skills**). The review step runs either as a **pure tool-free structured-output LLM call** (`Req` / API call with zero local shell/filesystem/MCP tools) **or** inside a **separate unprivileged container / OS principal** that has **no filesystem or UID access to `symmetryd`'s state/config**, **no local `symmetry mcp-proxy` or daemon IPC socket**, **no personal `$HOME` or `:instance_local` OAuth**, **no shared Git object store**, and **no VCS posting credential**.
   - **Separate Deterministic Commit-Bound & Atomically Admitted Takeover-Fenced Poster (`P1-6`, `P1-11`)**: After re-fetching remote PR `(base_oid, head_oid, is_draft, state == 'open', trigger_policy_rev)`, the deterministic poster executes **one atomic PostgreSQL admission transaction** that locks `tasks(id)` and transitions `gdd_stage_intents.state` from `'pending'` to **`'dispatch_admitted'`** ONLY if `(execution_mode == 'trigger' AND mode_generation == intent.mode_generation)`:
     - **Takeover before admission (`state == 'pending'`)**: Takeover atomically marks the unadmitted intent `state = 'superseded'` (holding the draft review in the Task Workroom); any later admission attempt sees the incremented `mode_generation` and aborts cleanly with zero HTTP send.
     - **Takeover after admission (`state == 'dispatch_admitted'`, including a poster paused between DB commit and HTTP send, or mid-flight/lost ACK)**: Takeover **never** marks an admitted intent `'superseded'`/`'cancelled'`; it records **`potentially_issued` / `unknown_needs_readback`** until reconciled against provider readback (`already_issued` on receipt/marker match, or `aborted_before_send` only if the poster itself durably reports it exited prior to socket write).
     - Admitted posts bind to the exact reviewed commit/iteration (`gh api .../pulls/{number}/reviews -f commit_id=<reviewed_head_oid>` on GitHub; `az devops invoke --org ... --api-version 7.1 --area git --resource pullRequestThreads ...` bound to the reviewed iteration on Azure DevOps; see `architecture-and-auth.md` §5.2), suppressing or labeling `[Historical review for superseded commit <short_oid>]` if the remote head advanced.
2. **Safe Fallback When No Qualified Isolated Runner Is Available**:
   - If neither the tool-free API reviewer nor an externally isolated `instance_kind = 'automation'` container runner is online/configured, Control **creates a human-review Task in `inbox` (`waiting_for_human_runner`)** and **never falls back to running external PR reviews under a member's interactive OS account or daemon UID**.
