import { describe, expect, it } from "vitest";
import { extractFidelityReceipt } from "./switch-receipt.ts";
import {
  BindWorktreeReceipt,
  BoardResponse,
  FleetResponse,
  InboxResponse,
  MemoryNotesResponse,
  OwnedInstanceSummary,
  RegisteredWorktree,
  SessionsResponse,
  SessionTurnsResponse,
} from "./portal-schemas.ts";
import { segmentText } from "./search-spans.ts";
import { decodeWire } from "./wire-json.ts";
import { JoinReply, RoomEvent } from "./wire-schemas.ts";

describe("portal-schemas & contract decoders", () => {
  it("decodes Inbox (rejecting unsafe href schemes), Board, Sessions, SessionTurns, MemoryNotes, and Fleet", () => {
    const inbox = decodeWire(
      InboxResponse,
      JSON.stringify({
        user_id: "u-1",
        counts: { total: 1, approvals: 1, attention: 0, relays: 0, conflicts: 0, threads: 0 },
        items: [
          {
            id: "approval:1",
            kind: "pending_approval",
            title: "Approve tool",
            detail: "SYM-1",
            href: "/portal/workrooms/w-1",
            workroom_id: "w-1",
            approval_id: "appr-1",
            run_id: "run-1",
            turn_id: "turn-1",
            can_act: true,
            severity: "attention",
            occurred_at: "2026-12-10T10:00:00Z",
          },
        ],
      }),
    );
    expect(inbox.ok).toBe(true);

    // P3-17: Reject non-portal or javascript: href in Inbox items
    const badInbox = decodeWire(
      InboxResponse,
      JSON.stringify({
        user_id: "u-1",
        counts: { total: 1, approvals: 0, attention: 0, relays: 0, conflicts: 0, threads: 1 },
        items: [
          {
            id: "bad:1",
            kind: "thread_reply",
            title: "Bad link",
            detail: "xss",
            href: "javascript:alert(1)",
            workroom_id: null,
            severity: "info",
            occurred_at: "2026-12-10T10:00:00Z",
          },
        ],
      }),
    );
    expect(badInbox.ok).toBe(false);

    const board = decodeWire(
      BoardResponse,
      JSON.stringify({
        projects: [{ id: "p-1", name: "Symmetry", slug: "sym" }],
        has_more: true,
        next_cursor: "50",
        workrooms: [],
        tasks: [
          {
            id: "t-1",
            reference: "SYM-1",
            number: 1,
            project_id: "p-1",
            project_slug: "sym",
            project_name: "Symmetry",
            title: "Task",
            state: "open",
            lock_version: 2,
            execution_mode: "interactive",
            mode_generation: 1,
            driver_user_id: null,
            driver_name: null,
            driver_revision: 1,
            host_instance_id: null,
            workroom_id: "w-1",
            default_agent_profile: "codex",
            room_seq: 0,
            updated_at: null,
            inserted_at: null,
          },
        ],
      }),
    );
    expect(board.ok).toBe(true);
    if (board.ok) expect(board.data.tasks[0]?.execution_mode).toBe("interactive");

    // P1-03: Real Control session_turns detail response shape (with user_id & incarnation_seq)
    const detail = decodeWire(
      SessionTurnsResponse,
      JSON.stringify({
        session: {
          session_id: "0193ad10-0000-7000-8000-000000000001",
          native_session_id: "codex-native-1",
          title: "Real Control Detail",
          harness_kind: "codex",
          harness_version: "0.45.0",
          origin: "symmetry_run",
          origin_kind: "human",
          git_branch: "main",
          head_oid: "abc123",
          outcome: "succeeded",
          project_id: "0193ad10-0000-7000-8000-000000000002",
          project_slug: "sym",
          user_id: "0193ad10-0000-7000-8000-000000000003",
          member_name: "Alice",
          turn_count: 350,
          incarnation_seq: 2,
          started_at: "2026-12-10T09:00:00Z",
          last_activity_at: "2026-12-10T10:00:00Z",
          files_touched: [],
        },
        turns: [
          {
            turn_id: "0193ad10-0000-7000-8000-000000000301",
            session_id: "0193ad10-0000-7000-8000-000000000001",
            incarnation_seq: 2,
            turn_seq: 301,
            role: "assistant",
            model: "gpt-6",
            tool_name: null,
            files_touched: [],
            content_text: "Turn 301 body",
            is_quarantined: false,
            is_imported_seed: false,
            occurred_at: "2026-12-10T09:50:00Z",
          },
        ],
        has_older: true,
        has_newer: true,
        window_start_seq: 241,
        window_end_seq: 360,
      }),
    );
    expect(detail.ok).toBe(true);

    const sessions = decodeWire(
      SessionsResponse,
      JSON.stringify({
        mode: "search",
        query: "inode",
        sessions: [],
        turn_hits: [
          {
            turn_id: "t1",
            session_id: "s1",
            incarnation_seq: 2,
            turn_seq: 2,
            role: "assistant",
            snippet: { text: "inode lock", match_spans: [[0, 5]] },
          },
        ],
        has_more: false,
        next_cursor: null,
        turns_has_more: true,
        turns_next_cursor: "20",
      }),
    );
    expect(sessions.ok).toBe(true);

    const memory = decodeWire(MemoryNotesResponse, JSON.stringify({ notes: [], has_more: false, next_cursor: null }));
    expect(memory.ok).toBe(true);

    // P2-05: Real heartbeat-produced Fleet fixture (nested capabilities, installed: false, empty provenance [])
    const fleet = decodeWire(
      FleetResponse,
      JSON.stringify({
        team_id: "0193ad10-0000-7000-8000-000000000099",
        instances: [
          {
            instance_id: "0193ad10-0000-7000-8000-000000000010",
            owner_user_id: "0193ad10-0000-7000-8000-000000000003",
            member_name: "Alice",
            instance_kind: "member",
            hostname: "alice-dev01",
            os: "linux",
            arch: "amd64",
            status: "active",
            online: false,
            presence_state: "disconnected",
            bundle_revision_id: null,
            bundle_revision: null,
            manifest_sha256: null,
            drift_count: 0,
            drift: { missing: [], modified: [], untracked: [], pending_approval: [], merge_required: [] },
            provenance: [],
            harnesses: [
              {
                kind: "codex",
                installed: true,
                version: "0.45.0",
                capabilities: { start: true, steer_mode: "unsupported", readonly_enforcement: "none" },
                declared_capabilities: { steer_mode: "native_mid_turn", readonly_enforcement: "os_sandbox" },
                verified: { executable_resolved: true, version_responded: true, local_ccc_resolved: true },
              },
              {
                kind: "claude_code",
                installed: false,
                capabilities: { start: false, steer_mode: "unsupported", readonly_enforcement: "none" },
              },
            ],
            reported_at: "2026-12-10T10:00:00Z",
          },
        ],
        revisions: [],
        current_bundle: null,
        pending_approvals: [],
        merge_proposals: [],
      }),
    );
    expect(fleet.ok).toBe(true);
  });

  it("P1-05: decodes real nested Control switch_receipt (false vs pending, string losses, later resume event)", () => {
    const initial = decodeWire(
      RoomEvent,
      JSON.stringify({
        schema_version: "symmetry.v2.room_event",
        workroom_id: "0193ad10-0000-7000-8000-0000000000aa",
        seq: 10,
        id: "0193ad11-0000-7000-8000-000000000010",
        kind: "switch_receipt",
        author_kind: "system",
        occurred_at: "2026-12-10T10:00:00Z",
        payload: {
          switch_id: "0193ad10-0000-7000-8000-000000000100",
          worktree_id: "0193ad10-0000-7000-8000-000000000101",
          from_run_id: "0193ad10-0000-7000-8000-000000000102",
          to_agent_profile: "omp",
          stop_proof: {
            run_id: "0193ad10-0000-7000-8000-000000000102",
            claim_id: "0193ad10-0000-7000-8000-000000000103",
            wait_stopped: true,
            os_mechanism: "linux_process_group",
          },
          fidelity: {
            converted: true,
            installed: true,
            loaded: false,
            resumed: null,
            seeded_target_session_id: null,
            losses: {
              encrypted_thinking_stripped: 2,
              role_flattened: 1,
              aborted_partial_tool: 0,
              truncated_tool_output: 0,
              fallback_constructed_context: 0,
            },
          },
        },
      }),
    );
    expect(initial.ok).toBe(true);
    if (initial.ok) {
      if (initial.data.kind !== "switch_receipt") throw new Error("expected a switch receipt");
      const view = extractFidelityReceipt(initial.data.payload);
      expect(view.toProfile).toBe("omp");
      expect(view.converted).toBe("yes");
      expect(view.installed).toBe("yes");
      expect(view.loaded).toBe("no");
      expect(view.resumed).toBe("pending");
      expect(view.losses).toEqual(["encrypted_thinking_stripped: 2", "role_flattened: 1"]);
    }

    const resumed = decodeWire(
      RoomEvent,
      JSON.stringify({
        schema_version: "symmetry.v2.room_event",
        workroom_id: "0193ad10-0000-7000-8000-0000000000aa",
        seq: 11,
        id: "0193ad11-0000-7000-8000-000000000011",
        kind: "switch_receipt",
        author_kind: "system",
        occurred_at: "2026-12-10T10:01:00Z",
        payload: {
          switch_id: "0193ad10-0000-7000-8000-000000000100",
          worktree_id: "0193ad10-0000-7000-8000-000000000101",
          from_run_id: "0193ad10-0000-7000-8000-000000000102",
          to_agent_profile: "omp",
          stop_proof: {
            run_id: "0193ad10-0000-7000-8000-000000000102",
            claim_id: "0193ad10-0000-7000-8000-000000000103",
            wait_stopped: true,
            os_mechanism: "linux_process_group",
          },
          observed_native_session_id: "omp-sess-99",
          fidelity: {
            converted: true,
            installed: true,
            loaded: true,
            resumed: true,
            seeded_target_session_id: "omp-seed-1",
            losses: {
              encrypted_thinking_stripped: 1,
              role_flattened: 0,
              aborted_partial_tool: 0,
              truncated_tool_output: 0,
              fallback_constructed_context: 0,
            },
          },
        },
      }),
    );
    expect(resumed.ok).toBe(true);
    if (resumed.ok) {
      if (resumed.data.kind !== "switch_receipt") throw new Error("expected a switch receipt");
      const view = extractFidelityReceipt(resumed.data.payload);
      expect(view.loaded).toBe("yes");
      expect(view.resumed).toBe("yes");
      expect(view.observedNativeSessionId).toBe("omp-sess-99");
      expect(view.losses).toEqual(["encrypted_thinking_stripped: 1"]);
    }
  });

  it("P2-02: decodes canonical Control workroom_join snapshot with plan array, live diff.patch_preview, frozen GDD OID, active_runs, and pending_approvals", () => {
    const join = decodeWire(
      JoinReply,
      JSON.stringify({
        schema_version: "symmetry.v2.workroom_join",
        mode: "snapshot",
        workroom_id: "0193ad10-0000-7000-8000-0000000000aa",
        room_seq: 1,
        state_version: 1,
        redaction_version: 0,
        active_turns: [],
        snapshot: {
          driver: { user_id: "0193ad12-0000-7000-8000-0000000000bb", revision: 2, execution_mode: "gdd", mode_generation: 3 },
          worktree_claim: {
            instance_id: "0193ad13-0000-7000-8000-0000000000f1",
            worktree_id: "0193ad13-0000-7000-8000-0000000000f2",
            owner_run_id: "0193ad14-0000-7000-8000-0000000000cc",
            active_switch_id: null,
            fenced_until_stop_of_run_id: null,
            lock_version: 1,
          },
          contract_revision: { revision: 1, body: "Contract" },
          plan: [{ item_key: "k1", title: "Step 1", state: "done", ordinal: 0 }],
          gdd_stage: { stage: "review", state: "running", mode_generation: 3, subject_commit_oid: "deadbeef1234567890deadbeef1234567890dead" },
          diff: { branch: "feat/x", head: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", dirty: true, changed_paths: 1, patch_preview: "--- a/x.go\n+++ b/x.go\n@@ -1 +1 @@\n-a\n+b\n" },
          artifacts: [],
          recent_events: [],
          finalized_turns: [],
          active_runs: [{ run_id: "0193ad14-0000-7000-8000-0000000000dd", access_mode: "readonly", agent_profile: "reviewer", state: "running" }],
          pending_approvals: [
            {
              approval_id: "0193ad15-0000-7000-8000-0000000000ee",
              run_id: "0193ad14-0000-7000-8000-0000000000cc",
              turn_id: "t-1",
              status: "pending",
              payload: { tool_name: "bash" },
            },
          ],
          latest_switch: null,
        },
      }),
    );
    expect(join.ok).toBe(true);
    if (join.ok && join.data.mode === "snapshot") {
      expect(join.data.gdd_stage?.subject_commit_oid).toBe("deadbeef1234567890deadbeef1234567890dead");
      expect(join.data.diff?.patch_preview).toContain("+b");
      expect(join.data.active_runs.length).toBe(1);
      expect(join.data.pending_approvals.length).toBe(1);
    }
  });

  it("P3-18: segmentText uses grapheme offsets matching Elixir SnippetSpans on emoji and combining sequences", () => {
    // 👩‍👩‍👧‍👦 is 1 grapheme cluster (11 UTF-16 code units!), followed by space (idx 1), then "中文" (idx 2..4), space (idx 4), "inode" (idx 5..10)
    const text = "👩‍👩‍👧‍👦 中文 inode e\u0301clair";
    const segments = segmentText(text, [[5, 10]]);
    expect(segments).toEqual([
      { text: "👩‍👩‍👧‍👦 中文 ", match: false },
      { text: "inode", match: true },
      { text: " e\u0301clair", match: false },
    ]);

    // Highlight combining grapheme "e\u0301clair" (idx 11..17) without splitting the combining acute accent
    const combined = segmentText(text, [[11, 17]]);
    expect(combined).toEqual([
      { text: "👩‍👩‍👧‍👦 中文 inode ", match: false },
      { text: "e\u0301clair", match: true },
    ]);
  });

  it("rejects duplicate keys in portal payloads (scanWireJson guard)", () => {
    const res = decodeWire(MemoryNotesResponse, '{"notes":[],"notes":[]}');
    expect(res.ok).toBe(false);
  });

  it("decodes Bind receipt and registered worktree worktrees with optional display fields", () => {
    const receipt = decodeWire(
      BindWorktreeReceipt,
      JSON.stringify({
        task_id: "0193ad10-0000-7000-8000-0000000000bb",
        host_instance_id: "0193ad13-0000-7000-8000-0000000000a1",
        worktree_id: "0193ad13-0000-7000-8000-0000000000b1",
        local_worktree_id: "1".repeat(64),
        driver_revision: 3,
        replayed: true,
      }),
    );
    expect(receipt.ok).toBe(true);
    if (receipt.ok) expect(receipt.data.replayed).toBe(true);

    const worktree = decodeWire(
      RegisteredWorktree,
      JSON.stringify({ worktree_id: "wt-1", local_worktree_id: "2".repeat(64), display_path: "/srv/a" }),
    );
    expect(worktree.ok).toBe(true);

    const instance = decodeWire(
      OwnedInstanceSummary,
      JSON.stringify({ instance_id: "inst-1", hostname: "laptop", os: "linux", arch: "x64", worktrees: [] }),
    );
    expect(instance.ok).toBe(true);
    if (instance.ok) expect(instance.data.worktrees).toEqual([]);

    const legacy = decodeWire(
      OwnedInstanceSummary,
      JSON.stringify({ instance_id: "inst-1", hostname: "laptop", os: "linux", arch: "x64" }),
    );
    expect(legacy.ok).toBe(true);
    if (legacy.ok) expect(legacy.data.worktrees).toEqual([]);
  });
});
