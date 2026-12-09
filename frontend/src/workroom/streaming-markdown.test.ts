import type { Token, Tokens } from "marked";
import { describe, expect, it } from "vitest";
import { isClosedFence } from "../lib/markdown-lex.ts";
import { StreamingMarkdown, type StreamingBlocks } from "./streaming-markdown.ts";

/** Streams `text` one character at a time, returning every intermediate result. */
function stream(text: string): StreamingBlocks[] {
  const blocks = new StreamingMarkdown();
  return Array.from({ length: text.length }, (_, i) => blocks.update(text.slice(0, i + 1)));
}

const codeTokens = (tokens: readonly Token[]): Tokens.Code[] => tokens.filter((token): token is Tokens.Code => token.type === "code");

describe("StreamingMarkdown", () => {
  it("promotes a closed fence at its closing line even when prose follows without a blank line", () => {
    const text = "Intro\n```ts\nconst a = 1;\n```\nMore prose right after";
    const steps = stream(text);
    const closedAt = text.indexOf("```\n", 10) + 4;
    const promoted = steps[closedAt - 1];
    const fence = codeTokens(promoted?.stable ?? [])[0];
    expect(fence?.text).toBe("const a = 1;");
    expect(fence !== undefined && isClosedFence(fence)).toBe(true);
    // Every later flush keeps the same token object: the block is never re-lexed or re-queued.
    for (const step of steps.slice(closedAt)) {
      expect(codeTokens(step.stable)[0]).toBe(fence);
      expect(codeTokens(step.tail)).toHaveLength(0);
    }
  });

  it("keeps a long open fence as one unlexed, unclosed tail block", () => {
    const body = Array.from({ length: 200 }, (_, i) => `line ${String(i)}`).join("\n");
    const steps = stream(`Text\n\n\`\`\`go\n${body}\n\`\``);
    for (const step of steps.slice(12)) {
      expect(step.tail).toHaveLength(1);
      const tail = step.tail[0] as Tokens.Code;
      expect(tail.type).toBe("code");
      expect(tail.lang).toBe("go");
      expect(isClosedFence(tail)).toBe(false);
    }
    // The trailing partial closer is held back, not shown as code.
    const lastTail = steps.at(-1)?.tail[0] as Tokens.Code | undefined;
    expect(lastTail?.text.endsWith("line 199")).toBe(true);
  });

  it("closes a fence only with the same marker at least as long as the opener", () => {
    const blocks = new StreamingMarkdown();
    const open = "````ts\nx\n~~~~\n```\n";
    const stillOpen = blocks.update(open);
    expect(codeTokens(stillOpen.stable)).toHaveLength(0);
    expect(isClosedFence(stillOpen.tail[0] as Tokens.Code)).toBe(false);
    const closed = blocks.update(`${open}\`\`\`\`\nafter`);
    const fence = codeTokens(closed.stable)[0];
    expect(fence?.text).toBe("x\n~~~~\n```");
    expect(fence !== undefined && isClosedFence(fence)).toBe(true);
  });

  it("starts over when the text is not an extension of the previous one", () => {
    const blocks = new StreamingMarkdown();
    blocks.update("```ts\nlet a\n```\n");
    const reset = blocks.update("Plain\n\n");
    expect(codeTokens(reset.stable)).toHaveLength(0);
    expect(reset.stable.map((token) => token.raw).join("")).toBe("Plain\n\n");
  });
});
