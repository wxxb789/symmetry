# Goal 0012 — Daemon Harness Probing, Physical Worktree Lock, Team Harness Sync & Pre-Emission Scrubber

Status: **archived 2026-12-10** — implemented, gated, and merged with the Goal 0012 pull request;
independent review returned `VERDICT: APPROVED` (GPT-6.2-Sol, 0 P0 / 0 P1 / 0 P2 / 0 P3).

## Context & Purpose

With the lean v2 foundation and zero-secret Entra auth in place (Goal 0011), Symmetry needs its Go daemon (`symmetryd`) to supervise installed coding CLIs cleanly—**without** v1's brittle exact-binary SHA-256 pinning or forced `--no-skills` stripping—while enforcing the two hard host-level safety boundaries defined in the [Symmetry v2 Core Design](../../design/README.md):
1. Physical `(instance_id, worktree_id)` single-writer exclusion and durable `WaitStopped` lifecycle barriers ([`collaboration-and-context.md`](../../design/collaboration-and-context.md) §3.2, [`daemon-harness-and-automation.md`](../../design/daemon-harness-and-automation.md) §1).
2. Non-destructive Team Harness Bundle sync (TeamAI pattern) and pre-emission secret scrubbing before any data leaves the daemon ([`daemon-harness-and-automation.md`](../../design/daemon-harness-and-automation.md) §2, [`architecture-and-auth.md`](../../design/architecture-and-auth.md) §4).

**Prerequisite:** Goal 0011 (`0011-v2-cutover-simplification-and-entra-auth.md`) accepted.

## Scope & Material Constraints

1. **Dynamic Harness Probing & Honest Capability Matrix** ([`daemon-harness-and-automation.md`](../../design/daemon-harness-and-automation.md) §1):
   - Keep bounded probe deadlines (`5 s`, `64 KiB`), clean environment construction, argument integrity, and `WaitTurn` / `WaitStopped` OS process-tree lifecycle barriers (Windows Job Objects; Linux process groups + optional unprivileged `systemd-run --user` scope).
   - Project honest runtime capabilities for installed CLIs (`claude`, `codex`, `omp`, `pi`, `omo`, `opencode`, `dsh`, `antigravity`) without SHA-256 executable pinning—explicitly reporting `native_mid_turn` as `unsupported`/`unverified` where unproven (including Pi unless natively verified) and separating discovery from execution guarantees.
2. **Host-Filesystem Physical Worktree Identity & Writer Exclusion** ([`collaboration-and-context.md`](../../design/collaboration-and-context.md) §3.2):
   - Resolve each worktree's canonical `--git-dir` and `--show-toplevel` to its **host filesystem identity** (`(st_dev, st_ino)` on POSIX; Windows `GetFileInformationByHandle` volume+file ID); reject attachment if host filesystem identity cannot be established (defeating symlink, subdirectory, and Linux bind-mount aliasing).
   - Enforce exclusive `:writer` ownership on `(instance_id, worktree_id)` in PostgreSQL and local SQLite; retain ownership across all turn completions until same-owner `WaitStopped` proof or verified continuation by that exact owner.
   - Run metadata Git reads (`status`, `diff`) with `GIT_OPTIONAL_LOCKS=0` so read-only inspection never contends with active writers.
3. **Unified Team Harness Bundle Distribution** ([`daemon-harness-and-automation.md`](../../design/daemon-harness-and-automation.md) §2):
   - Implement single-source immutable Harness Bundle revisions (Git-backed or UI-proposed into the same revision history) distributing Skills, Rules, MCP definitions, Agent Profiles, and Model Presets.
   - Sync into **Symmetry-owned directories, dedicated include files, or per-run frozen bundle paths** so background sync never mutates a running CLI mid-turn and never overwrites mixed personal config files unattended (emit a deterministic user-applied merge diff for mixed files).
   - Never back up unmanaged user config/secret files into SQLite; enforce symlink/path-traversal guards and require explicit human approval before activating executable Skill scripts or stdio MCP definitions.
   - Expose per-instance drift & provenance diagnostics ("why did this instance receive skill/MCP X?").
4. **Dual Credential Modes & Fail-Closed Pre-Emission Scrubber** ([`architecture-and-auth.md`](../../design/architecture-and-auth.md) §4):
   - Support both `:team_credential` (Control Cloak-decrypted over verified live instance + fence, held in Go memory only, conflicting local provider env keys stripped) and `:instance_local` (member's local CLI OAuth/auth), enforcing strict single-source child `Env`.
   - Implement `daemon/internal/scrubber/` running **before** every WS delta, SQLite outbox write, archive upload, and MCP reply: complete parsed JSON/tool field scrubbing (omitting `> 16 KB` or unparseable fields), `4 KB` streaming prose candidate buffer that **withholds (`[REDACTED:UNRESOLVED_STREAM_SPAN]`)** on overflow or daemon restart/flush, layered active-secret + key-name + token regex detection.

### Out of Scope
- Do not build multi-agent room chat, `call-ccc` switching, full session archive ingestion, or Dreaming in this goal (Goals 0013–0014).

## Done when

1. **Dynamic Probing & Capability Projection**: `symmetryd` discovers installed local CLIs via bounded probes without any executable SHA-256 hash check, registers their honest Capability Matrix with Control, and passes `go test -race ./internal/harness/...` + `mix test`.
2. **Physical Worktree Lock Verified Against Aliasing & Warm Processes**: Automated tests prove two different Workrooms targeting the same checkout via subdirectory, symlink, or aliased path/mount resolve to one `(instance_id, worktree_id)`, allow at most one `:writer`, keep the claim locked across turn completion without `WaitStopped`, and release only upon same-owner `WaitStopped` proof.
3. **Harness Sync Safety & Drift Diagnostics**: Tests prove immutable bundle sync installs Skills/Rules/MCPs into Symmetry-owned/per-run paths, freezes bundle revision for active runs, blocks path-traversal/symlink escapes, requires explicit approval for executable Skill scripts / stdio MCPs, never copies unmanaged user secret files into SQLite, emits non-destructive merge diffs for mixed configs, and surfaces accurate provenance/drift via API.
4. **Pre-Emission Scrubber Canary Gate**: Automated tests verify synthetic canary secrets split across streaming chunks, candidate spans overflowing `4 KB`, daemon mid-stream restart flushes, and nested structured JSON tool fields are redacted/withheld before reaching WS frames or SQLite outbox, with zero leaked canary bytes.
5. **Dual Credential Mode Isolation**: Tests verify `:team_credential` strips conflicting local provider env vars and never writes decrypted values to disk/logs, while `:instance_local` preserves local CLI OAuth untouched.

**Stop-and-report conditions:** Stop at start if required local test runtimes (Go, Elixir, PostgreSQL 18) are unavailable. For any CLI binary not installed on the test host, prove its probe/sync/scrubber contract with recorded fixture shims and explicitly list which native CLIs were exercised live vs. via shims in the final report.
