import fc from "fast-check";
import { describe, expect, it } from "vitest";
import { decodeWire, scanWireJson } from "./wire-json.ts";
import { JoinReply, RoomEvent } from "./wire-schemas.ts";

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
});

describe("decodeWire", () => {
  const event = {
    workroom_id: "w1",
    seq: 12,
    id: "e12",
    kind: "message",
    author_kind: "human",
    payload: { body: "hello" },
    occurred_at: "2026-12-09T14:06:02Z",
  };

  it("decodes valid room events and join replies after the raw scan", () => {
    expect(decodeWire(RoomEvent, JSON.stringify(event)).ok).toBe(true);
    const delta = { mode: "delta", cut_seq: 12, redaction_version: 0, active_turns: [], events: [event] };
    expect(decodeWire(JoinReply, JSON.stringify(delta)).ok).toBe(true);
  });

  it("refuses schema violations and a duplicated seq even when JSON.parse would accept them", () => {
    expect(decodeWire(RoomEvent, JSON.stringify({ ...event, seq: 0 }))).toMatchObject({ ok: false, error: { code: "schema" } });
    expect(decodeWire(RoomEvent, JSON.stringify({ ...event, kind: "script" })).ok).toBe(false);
    const smuggled = JSON.stringify(event).replace('"seq":12', '"seq":12,"seq":13');
    expect(decodeWire(RoomEvent, smuggled)).toMatchObject({ ok: false, error: { code: "duplicate_key" } });
  });
});
