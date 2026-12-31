import fc from "fast-check";
import { describe, expect, it } from "vitest";
import { jsonByteSize, LruSet, utf8ByteLength } from "./lru.ts";

const encodedLength = (text: string): number => new TextEncoder().encode(text).length;

describe("LruSet", () => {
  it("matches a recency-list model for any capacity and add sequence", () => {
    fc.assert(
      fc.property(fc.integer({ min: 1, max: 8 }), fc.array(fc.nat(12), { maxLength: 100 }), (capacity, keys) => {
        const set = new LruSet<number>(capacity);
        let model: number[] = [];
        for (const key of keys) {
          set.add(key);
          model = [...model.filter((k) => k !== key), key].slice(-capacity);
          expect(set.size).toBe(model.length);
          expect(Array.from({ length: 13 }, (_, k) => set.has(k))).toEqual(Array.from({ length: 13 }, (_, k) => model.includes(k)));
        }
      }),
      { numRuns: 50 },
    );
  });
});

describe("byte sizing", () => {
  // Any UTF-16 code unit, so lone surrogates occur.
  const anyUnit = fc.nat(0xffff).map((code) => String.fromCharCode(code));
  const anyString = fc.oneof(fc.string({ unit: anyUnit, maxLength: 32 }), fc.string({ unit: "binary", maxLength: 32 }));

  it("utf8ByteLength equals the encoded length of any string", () => {
    fc.assert(
      fc.property(anyString, (text) => {
        expect(utf8ByteLength(text)).toBe(encodedLength(text));
      }),
      { numRuns: 200 },
    );
  });

  it("jsonByteSize equals the encoded length of the JSON serialization", () => {
    const value = fc.oneof(fc.jsonValue({ maxDepth: 3 }), fc.dictionary(anyString, fc.array(anyString, { maxLength: 4 }), { maxKeys: 4 }));
    fc.assert(
      fc.property(value, (input) => {
        expect(jsonByteSize(input)).toBe(encodedLength(JSON.stringify(input)));
      }),
      { numRuns: 200 },
    );
  });
});
