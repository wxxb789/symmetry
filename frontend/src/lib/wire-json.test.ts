import fc from "fast-check";
import { describe, expect, it } from "vitest";
import { message } from "../test-support/wire.ts";
import { MemoryNotesResponse, SequencedFrame } from "./contract.ts";
import { HOSTILE_PROTOTYPE_FRAME, HOSTILE_WIRE_FRAME } from "./hostile-fixture.ts";
import { decodeWire, scanWireJson, WIRE_MAX_BYTES } from "./wire-json.ts";

const failure = (code: string, path?: string) => ({ ok: false, error: path === undefined ? { code } : { code, path } });
const nested = (depth: number): string => `${"[".repeat(depth)}0${"]".repeat(depth)}`;
/** Every UTF-16 unit of `text` as a `\uXXXX` escape. */
const escaped = (text: string): string =>
  `"${text.split("").map((unit) => `\\u${unit.charCodeAt(0).toString(16).padStart(4, "0")}`).join("")}"`;

describe("accepted documents", () => {
  const safeJson = fc.jsonValue({ maxDepth: 4, stringUnit: "grapheme" }).filter((value) => {
    const text = JSON.stringify(value);
    return !/(?<![.\d+-])-?\d{16,}(?![.\de])/i.test(text);
  });

  it("decode to what JSON.parse returns, compact or indented", () => {
    fc.assert(
      fc.property(safeJson, fc.constantFrom(0, 2), (value, indent) => {
        const text = JSON.stringify(value, null, indent);
        expect(scanWireJson(text)).toEqual({ ok: true, data: JSON.parse(text) as unknown });
      }),
      { numRuns: 200 },
    );
  });

  it("decode every escape form, surrogate pairs included", () => {
    fc.assert(
      fc.property(fc.string({ unit: "binary", maxLength: 32 }), (text) => {
        expect(scanWireJson(escaped(text))).toEqual({ ok: true, data: text });
      }),
      { numRuns: 200 },
    );
    expect(scanWireJson(String.raw`"\"\\\/\b\f\n\r\t😀"`)).toEqual({ ok: true, data: '"\\/\b\f\n\r\t😀' });
  });
});

describe("rejected documents", () => {
  it.each<[string, string | Uint8Array, string]>([
    ["empty input", "", "syntax"],
    ["a bare word", "nope", "syntax"],
    ["a trailing comma", "[1,]", "syntax"],
    ["an unquoted key", "{a:1}", "syntax"],
    ["a missing colon", '{"a" 1}', "syntax"],
    ["a leading zero", "01", "syntax"],
    ["a bare minus", "-", "syntax"],
    ["an empty fraction", "1.", "syntax"],
    ["an empty exponent", "1e", "syntax"],
    ["an unterminated string", '"a', "syntax"],
    ["a raw control character", '"\u0001"', "syntax"],
    ["an unknown escape", String.raw`"\x"`, "syntax"],
    ["a short unicode escape", String.raw`"\u12"`, "syntax"],
    ["trailing data", "{} {}", "syntax"],
    ["a raw lone surrogate", '"\ud800"', "unpaired_surrogate"],
    ["an escaped lone high surrogate", String.raw`"\ud800x"`, "unpaired_surrogate"],
    ["an escaped lone low surrogate", String.raw`"\udc00"`, "unpaired_surrogate"],
    ["a high surrogate paired with a non-surrogate", String.raw`"\ud800\u0041"`, "unpaired_surrogate"],
    ["a number overflowing to infinity", "1e400", "non_finite_number"],
    ["nesting beyond 128 levels", nested(129), "too_deep"],
    ["invalid UTF-8", new Uint8Array([0x22, 0xc3, 0x28, 0x22]), "invalid_utf8"],
  ])("rejects %s", (_name, input, code) => {
    expect(scanWireJson(input)).toMatchObject(failure(code));
  });

  it("accepts nesting at the limit", () => {
    expect(scanWireJson(nested(128)).ok).toBe(true);
  });
});

describe("integer range", () => {
  const limit = BigInt(Number.MAX_SAFE_INTEGER);
  const around = fc.oneof(fc.bigInt({ min: limit - 3n, max: limit + 3n }), fc.bigInt({ min: -limit - 3n, max: -limit + 3n }), fc.bigInt());

  it("accepts a bare integer exactly when it is IEEE-safe and names the offending path otherwise", () => {
    fc.assert(
      fc.property(around, (n) => {
        const result = scanWireJson(`{"a":[0,${String(n)}]}`);
        if (n >= -limit && n <= limit) expect(result).toEqual({ ok: true, data: { a: [0, Number(n)] } });
        else expect(result).toMatchObject(failure("unsafe_integer", "$.a[1]"));
      }),
      { numRuns: 100 },
    );
  });
});

describe("duplicate keys", () => {
  it("are rejected at any depth, however the second spelling is escaped", () => {
    fc.assert(
      fc.property(fc.string({ unit: "grapheme", minLength: 1, maxLength: 8 }), fc.integer({ min: 0, max: 6 }), fc.boolean(), (key, depth, spellOut) => {
        const again = spellOut ? escaped(key) : JSON.stringify(key);
        const object = `{${JSON.stringify(key)}:1,${again}:2}`;
        const text = `${'{"in":['.repeat(depth)}${object}${"]}".repeat(depth)}`;
        expect(scanWireJson(text)).toMatchObject(failure("duplicate_key", `$${".in[0]".repeat(depth)}.${key}`));
      }),
      { numRuns: 50 },
    );
  });

  it("cannot smuggle a second seq into a frame or a second list into a portal body", () => {
    const frame = JSON.stringify(message(12)).replace('"seq":12', '"seq":12,"seq":13');
    expect(decodeWire(SequencedFrame, frame)).toMatchObject(failure("duplicate_key"));
    expect(decodeWire(MemoryNotesResponse, '{"notes":[],"notes":[],"has_more":false,"next_cursor":null}')).toMatchObject(failure("duplicate_key"));
  });
});

describe("byte cap", () => {
  // Two bytes per "é": half the cap in UTF-16 units already fills it in UTF-8.
  const full = `"${"é".repeat(WIRE_MAX_BYTES / 2 - 1)}"`;
  const over = `${full} `;

  it("accepts a document of exactly the cap and rejects one byte more, as string or bytes", () => {
    const encoder = new TextEncoder();
    for (const input of [full, encoder.encode(full)]) expect(scanWireJson(input).ok).toBe(true);
    for (const input of [over, encoder.encode(over)]) expect(scanWireJson(input)).toMatchObject(failure("too_large"));
  });

  it("is checked before the content is scanned", () => {
    expect(scanWireJson(new Uint8Array(WIRE_MAX_BYTES + 1).fill(0xff))).toMatchObject(failure("too_large"));
  });
});

describe("prototype-named members", () => {
  it("stay inert data that the closed frame schema does not let through", () => {
    expect(decodeWire(SequencedFrame, HOSTILE_PROTOTYPE_FRAME)).toMatchObject(failure("schema"));

    const decoded = decodeWire(SequencedFrame, HOSTILE_WIRE_FRAME);
    if (!decoded.ok || decoded.data.kind !== "message") throw new Error("the hostile dispositions frame must decode");
    const dispositions = decoded.data.payload.dispositions ?? {};
    for (const value of [decoded.data.payload, dispositions]) expect(Object.getPrototypeOf(value)).toBe(Object.prototype);
    expect(Object.keys(dispositions)).toEqual(["codex"]);
    expect("polluted" in {}).toBe(false);
  });
});
