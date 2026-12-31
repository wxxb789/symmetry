import { render } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { describe, expect, it } from "vitest";
import { page } from "vitest/browser";
import type { RoomEvent } from "../lib/contract.ts";
import { highlighterStats } from "../lib/highlighter.ts";
import type { RowModel } from "../lib/workroom-store.ts";
import { createTestRoom } from "../test-support/room.ts";
import { message, roomEvent } from "../test-support/wire.ts";
import { RowBody } from "./rows.tsx";
import { Timeline } from "./timeline.tsx";

const eventRow = (event: RoomEvent): RowModel => ({ kind: "event", key: event.id, seq: event.seq, event });

const withTools = (status: string): RoomEvent => {
  const base = message(1, "done");
  return { ...base, payload: { ...base.payload, tool_calls: [{ name: "grep", status }] } } as RoomEvent;
};

const toggle = () => page.getByRole("button", { name: /1 tool call/ });

describe("reading lenses", () => {
  // The room contract has no tool fields; the renderer still reads them, so they are added past the validator.

  it.each([
    { lens: "focused", metadata: false, expanded: "false" },
    { lens: "trace", metadata: true, expanded: "true" },
    { lens: "skim", metadata: false, expanded: null },
  ])("$lens shows metadata=$metadata and tool group expanded=$expanded", ({ lens, metadata, expanded }) => {
    const { container } = render(() => <RowBody model={eventRow(withTools("completed"))} streamText={undefined} rowKey="r" lens={lens} />);
    expect(container.textContent.includes("seq #1")).toBe(metadata);
    expect(toggle().query()?.getAttribute("aria-expanded") ?? null).toBe(expanded);
  });

  it("forgets the reader's tool-group toggle when the lens changes", async () => {
    const [lens, setLens] = createSignal("focused");
    render(() => <RowBody model={eventRow(withTools("completed"))} streamText={undefined} rowKey="r" lens={lens()} />);
    await toggle().click();
    await expect.element(toggle()).toHaveAttribute("aria-expanded", "true");
    setLens("trace");
    flush();
    await toggle().click();
    await expect.element(toggle()).toHaveAttribute("aria-expanded", "false");
    setLens("focused");
    flush();
    setLens("trace");
    flush();
    await expect.element(toggle()).toHaveAttribute("aria-expanded", "true");
  });

  it.each([
    { status: "running", shimmer: true },
    { status: "completed", shimmer: false },
  ])("shimmers a $status tool group: $shimmer", ({ status, shimmer }) => {
    const { container } = render(() => <RowBody model={eventRow(withTools(status))} streamText={undefined} rowKey="r" />);
    expect(container.querySelector(".tool-shimmer") !== null).toBe(shimmer);
  });
});

describe("redaction control", () => {
  it("is busy only on the event whose redaction is pending", async () => {
    const { room, sent } = createTestRoom({ cutSeq: 3 });
    await expect.poll(() => room.state()).toBe("live");
    render(() => (
      <div style={{ height: "900px", display: "flex", "flex-direction": "column" }}>
        <Timeline room={room} scrollKey="redact" lens="focused" />
      </div>
    ));
    await page.getByRole("button", { name: "Redact event #2" }).click();
    const busy = page.getByRole("button", { name: "Redacting event #2" });
    await expect.element(busy).toBeDisabled();
    await expect.element(busy).toHaveTextContent("Redacting…");
    await expect.element(page.getByRole("button", { name: "Redact event #3" })).toBeEnabled();
    expect(sent.posts).toHaveLength(1);
  });

  it("is absent on the redaction record itself", () => {
    const record = roomEvent(2, "redaction_applied", { target_event_id: message(1).id, target_seq: 1, redaction_version: 1 });
    render(() => <RowBody model={eventRow(record)} streamText={undefined} rowKey="r" onRedact={() => {}} />);
    expect(page.getByRole("button", { name: /^Redact/ }).query()).toBeNull();
  });
});

it("renders one code block for a fence streamed in chunks and highlights it once", async () => {
  const source = "```ts\nconst streamedOnce = 1;\n```\n\nafter the fence\n";
  const [text, setText] = createSignal("");
  const stream: RowModel = { kind: "stream", key: "stream:r:t", turnKey: "r:t", runId: "r", turnId: "t", incomplete: false };
  const { container } = render(() => <RowBody model={stream} streamText={text()} rowKey="stream:r:t" />);
  const before = highlighterStats().dispatched;
  for (let end = 4; end < source.length + 4; end += 4) {
    setText(source.slice(0, end));
    flush();
  }
  await expect.poll(() => container.querySelector(".shiki-token")).not.toBeNull();
  expect(container.querySelectorAll(".code-well")).toHaveLength(1);
  expect(highlighterStats().dispatched - before).toBe(1);
});
