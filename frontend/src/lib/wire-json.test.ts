import fc from "fast-check";
import { describe, expect, it } from "vitest";
import { decodeWire, scanWireJson, WIRE_MAX_BYTES } from "./wire-json.ts";
import { AuthSession, codePointLength, EventsPage, JoinReply, RoomEvent, SequencedFrame } from "./wire-schemas.ts";

const RUNS = { numRuns: 1000 };

function hasUnsafeBareInteger(value: unknown): boolean {
  if (typeof value === "number") {
    return Number.isInteger(value) && !Number.isSafeInteger(value) && !JSON.stringify(value).includes("e");
  }
  if (Array.isArray(value)) return value.some(hasUnsafeBareInteger);
  if (value !== null && typeof value === "object") return Object.values(value).some(hasUnsafeBareInteger);
  return false;
}

describe("scanWireJson", () => {
  it("agrees with JSON.parse on every JSON document it accepts and rejects only unsafe integers", () => {
    fc.assert(
      fc.property(fc.jsonValue({ maxDepth: 6 }), (value) => {
        const text = JSON.stringify(value);
        const scanned = scanWireJson(text);
        if (hasUnsafeBareInteger(value)) {
          expect(scanned.ok).toBe(false);
          if (!scanned.ok) expect(scanned.error.code).toBe("unsafe_integer");
          return;
        }
        expect(scanned).toEqual({ ok: true, data: JSON.parse(text) as unknown });
      }),
      RUNS,
    );
  });

  it("accepts a bare integer exactly when it lies inside the IEEE-754 safe range", () => {
    fc.assert(
      fc.property(fc.bigInt({ min: -(2n ** 70n), max: 2n ** 70n }), (n) => {
        const scanned = scanWireJson(`{"seq":${n.toString()}}`);
        const safe = n <= BigInt(Number.MAX_SAFE_INTEGER) && n >= -BigInt(Number.MAX_SAFE_INTEGER);
        expect(scanned.ok).toBe(safe);
        if (!scanned.ok) expect(scanned.error).toMatchObject({ code: "unsafe_integer", path: "$.seq" });
      }),
      RUNS,
    );
  });

  it("rejects a repeated member key at any depth", () => {
    fc.assert(
      fc.property(fc.string(), fc.jsonValue({ maxDepth: 2 }), fc.jsonValue({ maxDepth: 2 }), fc.nat(3), (key, a, b, depth) => {
        fc.pre(!hasUnsafeBareInteger(a) && !hasUnsafeBareInteger(b));
        let doc = `{${JSON.stringify(key)}:${JSON.stringify(a)},${JSON.stringify(key)}:${JSON.stringify(b)}}`;
        for (let i = 0; i < depth; i += 1) doc = `{"wrap":[${doc}]}`;
        const scanned = scanWireJson(doc);
        expect(scanned.ok).toBe(false);
        if (!scanned.ok) expect(scanned.error.code).toBe("duplicate_key");
      }),
      RUNS,
    );
  });

  it("rejects bytes that are not valid UTF-8 before parsing", () => {
    const fatal = new TextDecoder("utf-8", { fatal: true });
    fc.assert(
      fc.property(fc.uint8Array({ maxLength: 64 }), (bytes) => {
        let valid = true;
        try {
          fatal.decode(bytes);
        } catch {
          valid = false;
        }
        const scanned = scanWireJson(bytes);
        if (!valid) expect(scanned).toMatchObject({ ok: false, error: { code: "invalid_utf8" } });
      }),
      RUNS,
    );
  });

  it("rejects lone surrogates, keeps __proto__ inert and refuses trailing data", () => {
    expect(scanWireJson('"\\ud800"')).toMatchObject({ ok: false, error: { code: "unpaired_surrogate" } });
    expect(scanWireJson('"\\udc00\\ud800"')).toMatchObject({ ok: false, error: { code: "unpaired_surrogate" } });
    expect(scanWireJson('"\\ud83d\\ude00"')).toEqual({ ok: true, data: "😀" });
    const proto = scanWireJson('{"__proto__":{"polluted":true}}');
    expect(proto.ok).toBe(true);
    expect(({} as Record<string, unknown>)["polluted"]).toBeUndefined();
    expect(scanWireJson("{} {}")).toMatchObject({ ok: false, error: { code: "syntax" } });
    expect(scanWireJson("1e400")).toMatchObject({ ok: false, error: { code: "non_finite_number" } });
  });

  it("rejects an oversized document before scanning it", () => {
    const huge = `"${"x".repeat(WIRE_MAX_BYTES)}"`;
    expect(scanWireJson(huge)).toMatchObject({ ok: false, error: { code: "too_large" } });
    expect(scanWireJson(new Uint8Array(WIRE_MAX_BYTES + 1))).toMatchObject({ ok: false, error: { code: "too_large" } });
  });

  it("caps a decoded WS text frame by its UTF-8 bytes, the same unit as an HTTP body", () => {
    // Half the cap in UTF-16 units, but each "é" is two UTF-8 bytes on the wire.
    const wide = `"${"é".repeat(WIRE_MAX_BYTES / 2)}"`;
    expect(wide.length).toBeLessThan(WIRE_MAX_BYTES);
    expect(scanWireJson(wide)).toMatchObject({ ok: false, error: { code: "too_large" } });
    const fits = `"${"é".repeat(WIRE_MAX_BYTES / 2 - 1)}"`;
    expect(scanWireJson(fits).ok).toBe(true);
  });
});

describe("decodeWire", () => {
  const event = {
    schema_version: "symmetry.v2.room_event",
    workroom_id: "0193ad10-1234-7abc-8def-0123456789ab",
    seq: 12,
    id: "0193ad11-1234-7abc-8def-0123456789ab",
    kind: "message",
    author_kind: "user",
    payload: { body: "hello" },
    occurred_at: "2026-12-09T14:06:02Z",
  };

  const frame = (kind: string, payload: unknown): string => JSON.stringify({ ...event, kind, payload });

  it("decodes valid room events and join replies after the raw scan", () => {
    expect(decodeWire(RoomEvent, JSON.stringify(event)).ok).toBe(true);
    const delta = {
      schema_version: "symmetry.v2.workroom_join",
      mode: "delta",
      workroom_id: event.workroom_id,
      room_seq: 12,
      state_version: 1,
      redaction_version: 0,
      active_turns: [],
      events: [event],
      projection: {
        state_version: 1,
        driver: null,
        worktree_claim: null,
        active_runs: [],
        gdd_stage: null,
        plan: [],
        diff: null,
        pending_approvals: [],
        latest_switch: null,
      },
    };
    expect(decodeWire(JoinReply, JSON.stringify(delta)).ok).toBe(true);
    const tombstone = {
      seq: 9,
      id: "0193ad11-1234-7abc-8def-0123456789ab",
      kind: "quarantined_tombstone",
      redacted_event_id: "0193ad11-1234-7abc-8def-0123456789ac",
      occurred_at: "2026-12-09T14:06:02Z",
    };
    expect(decodeWire(SequencedFrame, JSON.stringify(tombstone)).ok).toBe(true);
  });

  it("refuses schema violations and a duplicated seq even when JSON.parse would accept them", () => {
    expect(decodeWire(RoomEvent, JSON.stringify({ ...event, seq: 0 }))).toMatchObject({ ok: false, error: { code: "schema" } });
    expect(decodeWire(RoomEvent, JSON.stringify({ ...event, kind: "script" })).ok).toBe(false);
    const smuggled = JSON.stringify(event).replace('"seq":12', '"seq":12,"seq":13');
    expect(decodeWire(RoomEvent, smuggled)).toMatchObject({ ok: false, error: { code: "duplicate_key" } });
  });

  it("rejects a state-changing event whose payload does not match its kind", () => {
    const targetId = "0193ad11-1234-7abc-8def-0123456789ab";
    const redaction = { target_event_id: targetId, target_seq: 3, redaction_version: 1 };
    const driver = {
      previous_driver_user_id: null,
      driver_user_id: "0193ad12-1234-7abc-8def-0123456789ab",
      driver_revision: 4,
      execution_mode: "interactive",
      mode_generation: 2,
      reason: "takeover",
    };
    expect(decodeWire(SequencedFrame, frame("redaction_applied", redaction)).ok).toBe(true);
    expect(decodeWire(SequencedFrame, frame("driver_changed", driver)).ok).toBe(true);
    const malformed: [string, unknown][] = [
      ["redaction_applied", {}],
      ["redaction_applied", { ...redaction, target_event_id: 3 }],
      ["redaction_applied", { ...redaction, redaction_version: "2" }],
      ["redaction_applied", { ...redaction, redaction_version: 0 }],
      ["driver_changed", { ...driver, reason: "" }],
      ["driver_changed", { ...driver, previous_driver_user_id: "u1" }],
      ["driver_changed", { ...driver, driver_revision: -1 }],
      ["driver_changed", { ...driver, execution_mode: "root" }],
      ["message", { body: 7 }],
      ["message", { body: "ok", unknown_member: true }],
      ["held_draft", {}],
      ["plan_updated", { steps: "all" }],
      ["switch_receipt", { turns_total: "many" }],
      ["system_notice", { body: 123 }],
      ["system_notice", { notice: 7, skipped_targets: [] }],
      ["system_notice", { notice: "agent_hop_budget_exhausted", skipped_targets: "codex" }],
      ["system_notice", { notice: "agent_hop_budget_exhausted", body: 123 }],
      ["contract_updated", { revision: "7" }],
      ["contract_updated", { contract_rev: 7 }],
      ["relay_state", { state: 5 }],
      ["approval_state", { status: { granted: true } }],
      ["approval_state", { body: ["not", "text"] }],
    ];
    for (const [kind, payload] of malformed) {
      expect(decodeWire(SequencedFrame, frame(kind, payload)), `${kind} ${JSON.stringify(payload)}`).toMatchObject({ ok: false, error: { code: "schema" } });
    }
    const typed: [string, unknown][] = [
      ["system_notice", { body: "Agent hop budget exhausted — waiting for human" }],
      ["system_notice", {}],
      // Goal 0013 `Messages.spend_hops!` appends this shape, without a body.
      ["system_notice", { notice: "agent_hop_budget_exhausted", skipped_targets: ["codex", "claude_code"] }],
      ["contract_updated", { revision: 3, body: "contract", summary: "tightened" }],
      ["relay_state", { relay_kind: "agent_switch", state: "completed", switch_id: targetId }],
      ["approval_state", { approval_request_id: targetId, status: "pending", run_id: targetId, turn_id: "t1" }],
      ["plan_updated", { items: [], updated_item_key: "k1", state: "done" }],
    ];
    for (const [kind, payload] of typed) expect(decodeWire(SequencedFrame, frame(kind, payload)).ok, kind).toBe(true);
  });
});

const decodeEvent = (event: unknown): boolean => decodeWire(SequencedFrame, JSON.stringify(event)).ok;

const session = (displayName: string): string =>
  JSON.stringify({
    schema_version: "symmetry.v2.auth_session",
    user: { id: "0193ad10-1234-7abc-8def-0123456789ab", email: "engineer@example.com", display_name: displayName },
    expires_at: "2026-12-16T14:06:02Z",
    csrf_token: "abcdefghijklmnopqrstuvwxyz012345",
  });

/** The merged Goal 0011 fixtures (`contracts/v2/fixtures/schema/room-event`, `.../auth-session`), verbatim in shape. */
describe("Goal 0011 contract fixtures", () => {
  const roomEvent = {
    schema_version: "symmetry.v2.room_event",
    workroom_id: "0193ad10-1234-7abc-8def-0123456789ab",
    seq: 180,
    id: "0193ad11-1234-7abc-8def-0123456789ab",
    kind: "message",
    client_msg_id: "0193ad0f-1234-7abc-8def-0123456789ab",
    author_kind: "agent",
    author_agent_profile: "codex",
    source_run_id: "0193ad09-1234-7abc-8def-0123456789ab",
    source_turn_id: "turn_42",
    archive_turn_id: "0193ad0e-1234-7abc-8def-0123456789ab",
    archive_session_id: "0193ad05-1234-7abc-8def-0123456789ab",
    archive_incarnation_seq: 1,
    archive_turn_seq: 14,
    payload: { body: "Added group-overage fail-closed check." },
    occurred_at: "2026-12-09T14:06:02Z",
  };
  const bare = { ...roomEvent, payload: { body: "x" } } as Record<string, unknown>;
  for (const key of ["client_msg_id", "author_agent_profile", "source_run_id", "source_turn_id", "archive_turn_id", "archive_session_id", "archive_incarnation_seq", "archive_turn_seq"]) {
    bare[key] = undefined;
  }

  it("accepts the canonical room event, including a user author", () => {
    expect(decodeEvent(roomEvent)).toBe(true);
    expect(decodeEvent({ ...bare, author_kind: "user", author_user_id: "0193ad12-1234-7abc-8def-0123456789ab" })).toBe(true);
    expect(decodeEvent({ ...bare, author_kind: "human" })).toBe(false);
  });

  it("rejects every canonical negative room event the client can observe", () => {
    const invalid: Record<string, unknown> = {
      "archive-seq-overflow": { ...roomEvent, archive_turn_seq: 2_147_483_648 },
      "partial-archive-coordinates": { ...roomEvent, archive_session_id: undefined, archive_incarnation_seq: undefined, archive_turn_seq: undefined },
      "seq-zero": { ...bare, seq: 0 },
      "too-many-payload-members": { ...bare, payload: Object.fromEntries(Array.from({ length: 65 }, (_, i) => [`key_${String(i + 1)}`, "value"])) },
      "version-mismatch": { ...bare, schema_version: "symmetry.v1.room_event", payload: {} },
      "missing-version": { ...bare, schema_version: undefined },
    };
    for (const [name, event] of Object.entries(invalid)) expect(decodeEvent(event), name).toBe(false);
  });

  it("accepts only the typed message payload fields and dispositions map", () => {
    expect(decodeEvent({ ...bare, payload: { body: "x", dispositions: { codex: "wake", reviewer: "steer" } } })).toBe(true);
    expect(decodeEvent({ ...bare, payload: { body: "x", extra: "y" } })).toBe(false);
    expect(decodeEvent({ ...bare, payload: { body: "x", dispositions: { codex: "ignore" } } })).toBe(false);
  });

  it("rejects an auth session with a member the contract does not define", () => {
    const valid = JSON.parse(session("Engineer")) as Record<string, unknown>;
    expect(decodeWire(AuthSession, JSON.stringify(valid)).ok).toBe(true);
    expect(decodeWire(AuthSession, JSON.stringify({ ...valid, group_revalidation_required: true })).ok).toBe(true);
    expect(decodeWire(AuthSession, JSON.stringify({ ...valid, group_revalidation_required: false })).ok).toBe(true);
    expect(decodeWire(AuthSession, JSON.stringify({ ...valid, unexpected: true })).ok).toBe(false);
    expect(decodeWire(AuthSession, JSON.stringify({ ...valid, user: { ...(valid["user"] as object), role: "admin" } })).ok).toBe(false);
  });

  it("bounds auth-session display names in code points, as Draft 7 and Control do", () => {
    const astral = "😀".repeat(101);
    expect([codePointLength(astral), astral.length]).toEqual([101, 202]);
    expect(decodeWire(AuthSession, session(astral)).ok).toBe(true);
    expect(decodeWire(AuthSession, session("😀".repeat(200))).ok).toBe(true);
    expect(decodeWire(AuthSession, session("é".repeat(200))).ok).toBe(true);
    expect(decodeWire(AuthSession, session("e\u0301".repeat(100))).ok).toBe(true);
    expect(decodeWire(AuthSession, session("😀".repeat(201)))).toMatchObject({ ok: false, error: { code: "schema", path: "$.user.display_name" } });
    expect(decodeWire(AuthSession, session("e\u0301".repeat(200))).ok).toBe(false);
    expect(decodeWire(AuthSession, session("")).ok).toBe(false);
  });

  it("decodes the redaction version an events page was read at", () => {
    const legacyKey = ["cut", "seq"].join("_");
    const page = { workroom_id: roomEvent.workroom_id, redaction_version: 2, [legacyKey]: 5, events: [roomEvent] };
    expect(decodeWire(EventsPage, JSON.stringify(page))).toMatchObject({ ok: true, data: { redaction_version: 2 } });
    expect(decodeWire(EventsPage, JSON.stringify({ events: [roomEvent] })).ok).toBe(false);
  });
});
