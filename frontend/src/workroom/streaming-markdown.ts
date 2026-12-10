import type { Token, Tokens } from "marked";
import { createMemo, type Accessor } from "solid-js";
import { closesFence, fenceOpener, lexUncached } from "../lib/markdown-lex.ts";

export interface StreamingBlocks {
  /** Blocks that can no longer change; appended to, never re-lexed (token identity is preserved). */
  readonly stable: readonly Token[];
  /** The mutable tail: a short lexed run, or one open fence rendered as plain text without lexing. */
  readonly tail: readonly Token[];
}

/** A trailing partial line that may still become the closing delimiter. */
const PARTIAL_CLOSER = /^ {0,3}(`+|~+)[ \t]*\r?$/;
/** A list item or block quote line: an indented fence after it (without a blank line) is nested in it. */
const CONTAINER_LINE = /^ {0,3}(?:(?:[-+*]|\d{1,9}[.)])(?:[ \t]|\r?$)|>)/;

interface OpenFence {
  readonly marker: string;
  readonly length: number;
  /** Not nested in a list item or quote: a top-level block, so its open and close lines are block boundaries. */
  readonly topLevel: boolean;
  readonly start: number;
  readonly bodyStart: number;
  readonly lang: string;
}

/**
 * Incremental block splitter for an append-only stream. Complete lines are scanned once: a blank line
 * outside a fence, a top-level fence opener and a valid closer (same marker, at least as long) each end
 * the stable prefix, so a closed fence is promoted exactly once at its closing line. Fence lines are
 * matched by the renderer's own rule (`fenceOpener`/`closesFence`: 0..3 spaces, CRLF endings).
 */
export class StreamingMarkdown {
  private stable: Token[] = [];
  private stableEnd = 0;
  private scanPos = 0;
  private fence: OpenFence | null = null;
  /** The current block (since the last boundary) is a list item or quote. */
  private inContainer = false;
  private source = "";

  update(current: string): StreamingBlocks {
    if (!current.startsWith(this.source)) {
      this.stable = [];
      this.stableEnd = 0;
      this.scanPos = 0;
      this.fence = null;
      this.inContainer = false;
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
        if (closesFence(line, fence)) {
          this.fence = null;
          if (fence.topLevel) boundary = newline + 1;
        }
        continue;
      }
      const opener = fenceOpener(line);
      if (opener !== null) {
        // An indented fence continues an open list item or quote; at column 0 it always interrupts it.
        const topLevel = opener.indent === 0 || !this.inContainer;
        this.fence = { marker: opener.marker, length: opener.length, topLevel, start: lineStart, bodyStart: newline + 1, lang: opener.info.trim().split(/\s+/)[0] ?? "" };
        if (topLevel) {
          boundary = Math.max(boundary, lineStart);
          this.inContainer = false;
        }
      } else if (line.trim() === "") {
        boundary = newline + 1;
        this.inContainer = false;
      } else if (CONTAINER_LINE.test(line)) this.inContainer = true;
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
  return { type: "code", raw: current.slice(fence.start, Math.max(fence.bodyStart, end)), lang: fence.lang, text: body.replace(/\r\n?/g, "\n").replace(/\n$/, "") };
}

export function createStreamingBlocks(text: Accessor<string>, name: string): Accessor<StreamingBlocks> {
  const blocks = new StreamingMarkdown();
  return createMemo(() => blocks.update(text()), { name });
}
