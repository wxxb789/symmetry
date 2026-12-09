// Unified diff parsing for the inspector's code-well diff cards (dual 32 px gutters).
export interface DiffLine {
  readonly kind: "context" | "add" | "remove" | "hunk";
  readonly oldNo: number | null;
  readonly newNo: number | null;
  readonly text: string;
}

export interface DiffFile {
  readonly path: string;
  readonly added: number;
  readonly removed: number;
  readonly lines: readonly DiffLine[];
}

export function parseUnifiedDiff(source: string): DiffFile[] {
  const files: DiffFile[] = [];
  let current: { path: string; added: number; removed: number; lines: DiffLine[] } | null = null;
  let oldNo = 0;
  let newNo = 0;
  for (const raw of source.split("\n")) {
    if (raw.startsWith("+++ ")) {
      current = { path: raw.slice(4).replace(/^b\//, ""), added: 0, removed: 0, lines: [] };
      files.push(current);
      continue;
    }
    if (raw.startsWith("--- ") || current === null) continue;
    const hunk = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/.exec(raw);
    if (hunk !== null) {
      oldNo = Number(hunk[1]);
      newNo = Number(hunk[2]);
      current.lines.push({ kind: "hunk", oldNo: null, newNo: null, text: raw });
    } else if (raw.startsWith("+")) {
      current.added += 1;
      current.lines.push({ kind: "add", oldNo: null, newNo: newNo++, text: raw });
    } else if (raw.startsWith("-")) {
      current.removed += 1;
      current.lines.push({ kind: "remove", oldNo: oldNo++, newNo: null, text: raw });
    } else if (raw.startsWith(" ")) {
      current.lines.push({ kind: "context", oldNo: oldNo++, newNo: newNo++, text: raw });
    }
  }
  return files;
}

/** Bodies of ```diff fences in a markdown message. */
export function diffFences(markdown: string): string[] {
  const out: string[] = [];
  const pattern = /```diff\n([\s\S]*?)\n```/g;
  for (let match = pattern.exec(markdown); match !== null; match = pattern.exec(markdown)) out.push(match[1] ?? "");
  return out;
}
