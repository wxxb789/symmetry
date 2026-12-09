import fc from "fast-check";
import { describe, expect, it } from "vitest";
import { jsonByteSize, LruSet, utf8ByteLength } from "./lru.ts";

describe("LruSet", () => {
  it("matches a recency-list model for any capacity and access sequence", () => {
    fc.assert(
      fc.property(fc.integer({ min: 1, max: 8 }), fc.array(fc.tuple(fc.boolean(), fc.nat(12)), { maxLength: 200 }), (capacity, ops) => {
        const set = new LruSet<number>(capacity);
        let model: number[] = [];
        for (const [add, key] of ops) {
          if (add) {
            set.add(key);
            model = [...model.filter((k) => k !== key), key].slice(-capacity);
          }
          expect(set.has(key)).toBe(model.includes(key));
          expect(set.size).toBe(model.length);
        }
      }),
      { numRuns: 1000 },
    );
  });
});

describe("jsonByteSize", () => {
  it("equals the UTF-8 length of the JSON serialization for any JSON value", () => {
    const encoder = new TextEncoder();
    fc.assert(
      fc.property(fc.oneof(fc.jsonValue({ maxDepth: 4 }), fc.jsonValue({ maxDepth: 3, stringUnit: "grapheme" })), (value) => {
        expect(jsonByteSize(value)).toBe(encoder.encode(JSON.stringify(value)).length);
      }),
      { numRuns: 1000 },
    );
  });
});

describe("utf8ByteLength", () => {
  it("equals the TextEncoder length for any UTF-16 string, lone surrogates included", () => {
    const encoder = new TextEncoder();
    const unit = fc.nat(0xffff).map((code) => String.fromCharCode(code));
    fc.assert(
      fc.property(fc.string({ unit, maxLength: 64 }), (text) => {
        expect(utf8ByteLength(text)).toBe(encoder.encode(text).length);
      }),
      { numRuns: 1000 },
    );
  });
});
