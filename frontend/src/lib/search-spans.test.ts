import fc from "fast-check";
import { describe, expect, it } from "vitest";
import { segmentText } from "./search-spans.ts";

describe("segmentText", () => {
  it("reassembles the text and marks exactly the clamped union of spans in maximal segments", () => {
    const offset = fc.integer({ min: -5, max: 45 });
    fc.assert(
      fc.property(fc.string({ maxLength: 40 }), fc.array(fc.tuple(offset, offset), { maxLength: 6 }), (text, spans) => {
        const segments = segmentText(text, spans);
        expect(segments.map((segment) => segment.text).join("")).toBe(text);
        const marked = segments.flatMap((segment) => Array.from({ length: segment.text.length }, () => segment.match));
        expect(marked).toEqual(Array.from({ length: text.length }, (_, i) => spans.some(([start, end]) => start <= i && i < end)));
        expect(segments.every((segment, i) => segment.text !== "" && !(segment.match && segments[i - 1]?.match === true))).toBe(true);
      }),
      { numRuns: 200 },
    );
  });

  it("counts offsets in grapheme clusters, as Elixir does", () => {
    // Family emoji, combining accent and CRLF are each one cluster.
    const family = "👩‍👩‍👧‍👦";
    const text = `${family}\r\ne\u0301clair`;
    expect(segmentText(text, [[0, 1], [2, 3]])).toEqual([
      { text: family, match: true },
      { text: "\r\n", match: false },
      { text: "e\u0301", match: true },
      { text: "clair", match: false },
    ]);
  });
});
