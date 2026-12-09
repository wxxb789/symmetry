import type { Token } from "marked";
import { createMemo, type Accessor } from "solid-js";
import { lexMarkdown, lexUncached } from "../lib/safe-markdown.tsx";

export interface StreamingBlocks {
  readonly stable: readonly Token[];
  readonly tail: readonly Token[];
}

export function createStreamingBlocks(text: Accessor<string>, name: string): Accessor<StreamingBlocks> {
  let stable: Token[] = [];
  let stableEnd = 0;
  let scanPos = 0;
  let inFence = false;
  let source = "";
  return createMemo(
    () => {
      const current = text();
      if (!current.startsWith(source)) {
        stable = [];
        stableEnd = 0;
        scanPos = 0;
        inFence = false;
      }
      source = current;
      let boundary = stableEnd;
      for (;;) {
        const newline = current.indexOf("\n", scanPos);
        if (newline < 0) break;
        const line = current.slice(scanPos, newline);
        if (/^ {0,3}(```|~~~)/.test(line)) inFence = !inFence;
        else if (!inFence && line.trim() === "" && newline > boundary) boundary = newline + 1;
        scanPos = newline + 1;
      }
      if (boundary > stableEnd) {
        stable = [...stable, ...lexMarkdown(current.slice(stableEnd, boundary))];
        stableEnd = boundary;
      }
      return { stable, tail: lexUncached(current.slice(stableEnd)) };
    },
    { name },
  );
}
