// Archive search excerpts arrive as plain text plus [start, end] match offsets
// (UTF-16 code units). They render as text and <mark> nodes — never as server HTML
// such as ts_headline output (frontend-solid2-ui-dx.md §1.1).

export interface TextSegment {
  readonly text: string;
  readonly match: boolean;
}

/** Splits `text` into plain and matched segments; spans are clamped, sorted and merged. */
export function segmentText(text: string, spans: readonly (readonly [number, number])[]): TextSegment[] {
  const ranges = spans
    .map(([start, end]): [number, number] => [Math.max(0, Math.min(start, text.length)), Math.max(0, Math.min(end, text.length))])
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
    if (start > cursor) segments.push({ text: text.slice(cursor, start), match: false });
    segments.push({ text: text.slice(start, end), match: true });
    cursor = end;
  }
  if (cursor < text.length) segments.push({ text: text.slice(cursor), match: false });
  return segments;
}
