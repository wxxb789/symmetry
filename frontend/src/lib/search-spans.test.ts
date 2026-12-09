import fc from "fast-check";
import { describe, expect, it } from "vitest";
import { segmentText } from "./search-spans.ts";

describe("segmentText", () => {
  it("reassembles the exact text and marks exactly the union of in-range spans", () => {
    fc.assert(
      fc.property(fc.string({ maxLength: 60 }), fc.array(fc.tuple(fc.integer({ min: -5, max: 70 }), fc.integer({ min: -5, max: 70 }))), (text, spans) => {
        const segments = segmentText(text, spans);
        expect(segments.map((s) => s.text).join("")).toBe(text);
        const marked = Array.from({ length: text.length }, () => false);
        for (const [a, b] of spans) for (let i = Math.max(0, a); i < Math.min(b, text.length); i += 1) marked[i] = true;
        let offset = 0;
        for (const segment of segments) {
          for (let i = 0; i < segment.text.length; i += 1) expect(marked[offset + i]).toBe(segment.match);
          offset += segment.text.length;
        }
        segments.forEach((s, i) => {
          if (i > 0) expect(s.match && segments[i - 1]?.match).toBeFalsy();
        });
      }),
      { numRuns: 1000 },
    );
  });
});
