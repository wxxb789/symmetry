export interface TextSegment {
  readonly text: string;
  readonly match: boolean;
}

const graphemeSegmenter = typeof Intl !== "undefined" && "Segmenter" in Intl ? new Intl.Segmenter("en", { granularity: "grapheme" }) : null;

function toGraphemes(text: string): string[] {
  if (graphemeSegmenter !== null) {
    const out: string[] = [];
    for (const part of graphemeSegmenter.segment(text)) out.push(part.segment);
    return out;
  }
  return Array.from(text);
}

/**
 * Splits `text` into plain and matched segments using extended grapheme clusters
 * (matching Elixir `String.graphemes/1` / `SnippetSpans` offset units).
 * Spans are clamped, sorted, and merged so emoji or combining sequences never
 * shift or split highlight boundaries.
 */
export function segmentText(text: string, spans: readonly (readonly [number, number])[]): TextSegment[] {
  const graphemes = toGraphemes(text);
  const len = graphemes.length;
  const ranges = spans
    .map(([start, end]): [number, number] => [Math.max(0, Math.min(start, len)), Math.max(0, Math.min(end, len))])
    .filter(([start, end]) => end > start)
    .toSorted((a, b) => a[0] - b[0]);
  const merged: [number, number][] = [];
  for (const range of ranges) {
    const last = merged.at(-1);
    if (last !== undefined && range[0] <= last[1]) last[1] = Math.max(last[1], range[1]);
    else merged.push([range[0], range[1]]);
  }
  const segments: TextSegment[] = [];
  let cursor = 0;
  for (const [start, end] of merged) {
    if (start > cursor) segments.push({ text: graphemes.slice(cursor, start).join(""), match: false });
    segments.push({ text: graphemes.slice(start, end).join(""), match: true });
    cursor = end;
  }
  if (cursor < len) segments.push({ text: graphemes.slice(cursor).join(""), match: false });
  return segments;
}
