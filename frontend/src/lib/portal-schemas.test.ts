import { describe, expect, it } from "vitest";
import { BoardResponse, FleetResponse, InboxResponse, MemoryNotesResponse, SessionsResponse } from "./portal-schemas.ts";
import { decodeWire } from "./wire-json.ts";

describe("portal-schemas decoders", () => {
  it("decodes Inbox, Board, Sessions, MemoryNotes, and Fleet payloads through scanWireJson", () => {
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
            severity: "attention",
            occurred_at: "2026-12-10T10:00:00Z",
          },
        ],
      }),
    );
    expect(inbox.ok).toBe(true);

    const board = decodeWire(
      BoardResponse,
      JSON.stringify({
        projects: [{ id: "p-1", name: "Symmetry", slug: "sym" }],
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
    if (board.ok) expect(board.data.tasks[0]?.execution_mode).toBe("co_working");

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
            incarnation_seq: 1,
            turn_seq: 2,
            role: "assistant",
            snippet: { text: "inode lock", match_spans: [[0, 5]] },
          },
        ],
        has_more: false,
      }),
    );
    expect(sessions.ok).toBe(true);

    const memory = decodeWire(MemoryNotesResponse, JSON.stringify({ notes: [] }));
    expect(memory.ok).toBe(true);

    const fleet = decodeWire(
      FleetResponse,
      JSON.stringify({ instances: [], revisions: [], current_bundle: null, pending_approvals: [], merge_proposals: [] }),
    );
    expect(fleet.ok).toBe(true);
  });

  it("rejects duplicate keys in portal payloads (scanWireJson guard)", () => {
    const res = decodeWire(MemoryNotesResponse, '{"notes":[],"notes":[]}');
    expect(res.ok).toBe(false);
  });
});
