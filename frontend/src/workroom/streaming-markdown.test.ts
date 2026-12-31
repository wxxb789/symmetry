import type { Tokens } from "marked";
import { describe, expect, it } from "vitest";
import { isClosedFence, lexMarkdown } from "../lib/markdown-lex.ts";
import { StreamingMarkdown, type StreamingBlocks } from "./streaming-markdown.ts";

const code = (blocks: StreamingBlocks, from: "stable" | "tail"): Tokens.Code[] =>
  blocks[from].filter((token): token is Tokens.Code => token.type === "code");

/** Streams `source` character by character and returns the final blocks. */
function stream(source: string): StreamingBlocks {
  const markdown = new StreamingMarkdown();
  let blocks = markdown.update("");
  for (let end = 1; end <= source.length; end += 1) blocks = markdown.update(source.slice(0, end));
  return blocks;
}

describe("a streamed fence", () => {
  it.each([
    { name: "a plain closer", source: "```ts\na\n```\n", text: "a" },
    { name: "a closer indented three spaces", source: "```ts\na\n   ```\n", text: "a" },
    { name: "CRLF endings", source: "```ts\r\na\r\nb\r\n```\r\n", text: "a\nb" },
    { name: "a longer closer", source: "~~~ts\na\n~~~~\n", text: "a" },
  ])("is promoted once at $name and never lexed again", ({ source, text }) => {
    const markdown = new StreamingMarkdown();
    const beforeNewline = markdown.update(source.slice(0, -1));
    expect(code(beforeNewline, "stable")).toEqual([]);

    const closed = markdown.update(source);
    const promoted = code(closed, "stable");
    expect(promoted.map((token) => token.text)).toEqual([text]);
    expect(promoted.map(isClosedFence)).toEqual([true]);

    const later = markdown.update(`${source}\nmore text\n\nand more\n`);
    expect(code(later, "stable")[0]).toBe(promoted[0]);
    expect(code(later, "stable")).toHaveLength(1);
  });

  it.each([
    { name: "tildes inside backticks", opener: "```", line: "~~~" },
    { name: "a shorter run", opener: "````", line: "```" },
    { name: "a four-space indent", opener: "```", line: "    ```" },
    { name: "a no-break space suffix", opener: "```", line: "```\u00a0" },
    { name: "trailing text", opener: "```", line: "``` end" },
  ])("stays one open block after $name, in the splitter and the full lexer alike", ({ opener, line }) => {
    const source = `${opener}\nbody\n${line}\n`;
    const streamed = stream(source);
    expect(streamed.stable).toEqual([]);
    expect(code(streamed, "tail").map((token) => token.text)).toEqual([`body\n${line}`]);

    const lexed = lexMarkdown(source).filter((token): token is Tokens.Code => token.type === "code");
    expect(lexed.map(isClosedFence)).toEqual([false]);
  });

  it("hides a partly received closer from the open block", () => {
    expect(code(stream("````\nbody\n``"), "tail").map((token) => token.text)).toEqual(["body"]);
  });
});

it("restarts lexing when the new text does not extend the old", () => {
  const markdown = new StreamingMarkdown();
  markdown.update("first\n\nsecond");
  const blocks = markdown.update("other\n\ntext");
  expect([...blocks.stable, ...blocks.tail].map((token) => token.raw).join("")).toBe("other\n\ntext");
});

it("keeps a fence indented under a list item inside that list", () => {
  const blocks = stream("- item\n  ```\n  nested\n  ```\n- next\n");
  const tokens = [...blocks.stable, ...blocks.tail];
  expect(tokens.map((token) => token.type)).toEqual(["list"]);
  expect((tokens[0] as Tokens.List).items).toHaveLength(2);
});
