import type { Token, Tokens } from "marked";
import { createMemo, type Accessor } from "solid-js";
import { lexUncached } from "../lib/markdown-lex.ts";

export interface StreamingBlocks {
  /** Blocks that can no longer change; appended to, never re-lexed (token identity is preserved). */
  readonly stable: readonly Token[];
  /** The mutable tail: a short lexed run, or one open fence rendered as plain text without lexing. */
  readonly tail: readonly Token[];
}

const OPENER = /^( {0,3})(`{3,}|~{3,})(.*)$/;
const CLOSER = /^ {0,3}(`{3,}|~{3,})[ \t]*$/;
/** A trailing partial line that may still become the closing delimiter. */
const PARTIAL_CLOSER = /^ {0,3}(`+|~+)[ \t]*$/;

interface OpenFence {
  readonly marker: string;
  readonly length: number;
  /** Opened at column 0: a top-level block, so its open and close lines are block boundaries. */
  readonly topLevel: boolean;
  readonly start: number;
  readonly bodyStart: number;
  readonly lang: string;
}

/**
 * Incremental block splitter for an append-only stream. Complete lines are scanned once: a blank line
 * outside a fence, a top-level fence opener and a valid closer (same marker, at least as long) each end
 * the stable prefix, so a closed fence is promoted exactly once at its closing line.
 */
export class StreamingMarkdown {
  private stable: Token[] = [];
  private stableEnd = 0;
  private scanPos = 0;
  private fence: OpenFence | null = null;
  private source = "";

  update(current: string): StreamingBlocks {
    if (!current.startsWith(this.source)) {
      this.stable = [];
      this.stableEnd = 0;
      this.scanPos = 0;
      this.fence = null;
    }
    this.source = current;
    let boundary = this.stableEnd;
    for (;;) {
      const newline = current.indexOf("\n", this.scanPos);
      if (newline < 0) break;
      const lineStart = this.scanPos;
      const line = current.slice(lineStart, newline);
      this.scanPos = newline + 1;
      const fence = this.fence;
      if (fence !== null) {
        const closer = CLOSER.exec(line)?.[1];
        if (closer?.[0] === fence.marker && closer.length >= fence.length) {
          this.fence = null;
          if (fence.topLevel) boundary = newline + 1;
        }
        continue;
      }
      const [, indent = "", run = "", info = ""] = OPENER.exec(line) ?? [];
      // A backtick fence's info string cannot contain a backtick (CommonMark 4.5).
      if (run !== "" && !(run[0] === "`" && info.includes("`"))) {
        const topLevel = indent === "";
        this.fence = { marker: run[0] ?? "`", length: run.length, topLevel, start: lineStart, bodyStart: newline + 1, lang: info.trim().split(/\s+/)[0] ?? "" };
        if (topLevel) boundary = Math.max(boundary, lineStart);
      } else if (line.trim() === "") boundary = newline + 1;
    }
    if (boundary > this.stableEnd) {
      this.stable = [...this.stable, ...lexUncached(current.slice(this.stableEnd, boundary))];
      this.stableEnd = boundary;
    }
    const fence = this.fence;
    if (fence?.topLevel === true && fence.start === this.stableEnd) return { stable: this.stable, tail: [openFenceToken(current, fence)] };
    return { stable: this.stable, tail: this.stableEnd === current.length ? [] : lexUncached(current.slice(this.stableEnd)) };
  }
}

/** The open fence as a code token without lexing; a trailing partial closer is held back. */
function openFenceToken(current: string, fence: OpenFence): Tokens.Code {
  const lastNewline = current.lastIndexOf("\n");
  const partial = current.slice(lastNewline + 1);
  const end = PARTIAL_CLOSER.test(partial) ? lastNewline + 1 : current.length;
  const body = current.slice(fence.bodyStart, Math.max(fence.bodyStart, end));
  return { type: "code", raw: current.slice(fence.start, Math.max(fence.bodyStart, end)), lang: fence.lang, text: body.replace(/\n$/, "") };
}

export function createStreamingBlocks(text: Accessor<string>, name: string): Accessor<StreamingBlocks> {
  const blocks = new StreamingMarkdown();
  return createMemo(() => blocks.update(text()), { name });
}
