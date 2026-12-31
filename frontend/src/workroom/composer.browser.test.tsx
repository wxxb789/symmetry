import { render } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { describe, expect, it, vi } from "vitest";
import { page } from "vitest/browser";
import type { CommandEntry, CommandStatus } from "../lib/workroom-channel.ts";
import { createTestRoom } from "../test-support/room.ts";
import { TURN, WORKROOM_ID } from "../test-support/wire.ts";
import { Composer } from "./composer.tsx";
import { FixtureWorkroom } from "./fixture-workroom.tsx";

const stored = (key: "draft" | "queued-steer" | "draft-in-flight"): string | null => localStorage.getItem(`symmetry:${key}:${WORKROOM_ID}`);
const field = (): HTMLTextAreaElement => document.querySelector("textarea") as HTMLTextAreaElement;
const click = (name: string | RegExp): Promise<void> => page.getByRole("button", { name }).click();

/** A composer over a hand-settled command log. */
function mount(initial: { live?: boolean; streaming?: boolean } = {}) {
  const [live, setLive] = createSignal(initial.live ?? true);
  const [streaming, setStreaming] = createSignal(initial.streaming ?? false);
  const [log, setLog] = createSignal<ReadonlyMap<string, CommandEntry>>(new Map());
  const settle = (clientMsgId: string, status: CommandStatus, body: string | null = null, reason: CommandEntry["reason"] = null): void => {
    setLog((previous) => new Map(previous).set(clientMsgId, { clientMsgId, kind: "post_message", payload: {}, body, status, reason, seq: null }));
    flush();
  };
  let sent = 0;
  const onSend = vi.fn((body: string) => {
    sent += 1;
    const id = `msg-${String(sent)}`;
    queueMicrotask(() => settle(id, "pending", body));
    return id;
  });
  const onRetry = vi.fn();
  const restore = vi.fn((id: string, body: string) => queueMicrotask(() => settle(id, "unknown", body)));
  const view = render(() => (
    <Composer
      workroomId={WORKROOM_ID}
      target="Codex"
      confirmedLive={live()}
      streamingActive={streaming()}
      onSend={onSend}
      onRetry={onRetry}
      restore={restore}
      command={(id) => log().get(id)}
    />
  ));
  return {
    view,
    onSend,
    onRetry,
    restore,
    settle,
    setLive: (value: boolean): void => {
      setLive(value);
      flush();
    },
    setStreaming: (value: boolean): void => {
      setStreaming(value);
      flush();
    },
  };
}

async function type(body: string): Promise<void> {
  await page.getByRole("textbox").fill(body);
}

describe("a sent draft", () => {
  it("stays read-only and persisted until synced, then clears with its storage", async () => {
    const composer = mount();
    await type("ship it");
    await click(/^Send ⌘/);
    await expect.element(page.getByRole("button", { name: /^Sending/ })).toBeDisabled();
    expect(field().readOnly).toBe(true);
    expect(field().value).toBe("ship it");
    expect(stored("draft")).toBe("ship it");

    composer.settle("msg-1", "synced");
    await expect.element(page.getByRole("textbox")).toHaveValue("");
    expect(stored("draft")).toBeNull();
    expect(stored("draft-in-flight")).toBeNull();
  });

  it("offers a same-id retry when delivery is unknown", async () => {
    const composer = mount();
    await type("ship it");
    await click(/^Send ⌘/);
    composer.settle("msg-1", "unknown");
    await click("Retry send");
    expect(composer.onRetry).toHaveBeenCalledExactlyOnceWith("msg-1");
    expect(composer.onSend).toHaveBeenCalledTimes(1);
  });

  it("keeps a rejected draft editable and says why", async () => {
    const composer = mount();
    await type("ship it");
    await click(/^Send ⌘/);
    composer.settle("msg-1", "rejected", "ship it", "invalid_request");
    await expect.element(page.getByRole("status")).toMatchTextContent("Not sent · invalid_request");
    expect(field().readOnly).toBe(false);
    expect(field().value).toBe("ship it");
  });

  it("is restored read-only under the same id after leaving before the receipt", async () => {
    const first = mount();
    await type("ship it");
    await click(/^Send ⌘/);
    first.view.unmount();

    const second = mount();
    await expect.element(page.getByRole("button", { name: "Retry send" })).toBeVisible();
    expect(second.restore).toHaveBeenCalledExactlyOnceWith("msg-1", "ship it");
    expect(field().value).toBe("ship it");
    expect(field().readOnly).toBe(true);
    await click("Retry send");
    expect(second.onRetry).toHaveBeenCalledExactlyOnceWith("msg-1");
    expect(second.onSend).not.toHaveBeenCalled();

    second.settle("msg-1", "synced");
    await expect.element(page.getByRole("textbox")).toHaveValue("");
    expect(stored("draft-in-flight")).toBeNull();
  });
});

async function queueThenDrain() {
  const composer = mount({ streaming: true });
  await type("steer A");
  await click("Queue steer");
  await type("draft B");
  composer.setStreaming(false);
  expect(composer.onSend).toHaveBeenCalledExactlyOnceWith("steer A");
  return composer;
}

describe("a queued steer", () => {

  it.each(["synced", "rejected"] as const)("never touches the newer draft when %s", async (outcome) => {
    const composer = await queueThenDrain();
    expect(field().readOnly).toBe(false);
    composer.settle("msg-1", outcome, "steer A", outcome === "rejected" ? "invalid_request" : null);
    expect(field().value).toBe("draft B");
    expect(stored("draft")).toBe("draft B");
    // A rejected steer returns to the queued slot and is not resent on its own.
    expect(stored("queued-steer")).toBe(outcome === "rejected" ? "steer A" : null);
    expect(composer.onSend).toHaveBeenCalledTimes(1);
  });

  it.each([
    { blocker: "the room is not live", initial: { live: false }, unblock: (c: ReturnType<typeof mount>) => c.setLive(true) },
    { blocker: "a turn is streaming", initial: { streaming: true }, unblock: (c: ReturnType<typeof mount>) => c.setStreaming(false) },
  ])("is held while $blocker, then drains once", ({ initial, unblock }) => {
    localStorage.setItem(`symmetry:queued-steer:${WORKROOM_ID}`, "steer A");
    const composer = mount(initial);
    flush();
    expect(composer.onSend).not.toHaveBeenCalled();
    unblock(composer);
    expect(composer.onSend).toHaveBeenCalledExactlyOnceWith("steer A");
    expect(stored("queued-steer")).toBeNull();
  });

  it("waits for the in-flight draft to be acknowledged", async () => {
    const composer = mount({ streaming: true });
    await type("steer A");
    await click("Queue steer");
    await type("draft B");
    await click(/^Send ⌘/);
    composer.setStreaming(false);
    expect(composer.onSend).toHaveBeenCalledExactlyOnceWith("draft B");
    composer.settle("msg-1", "synced");
    expect(composer.onSend).toHaveBeenLastCalledWith("steer A");
    expect(composer.onSend).toHaveBeenCalledTimes(2);
  });

  it("drains in the workroom when a turn ends without ever streaming text", async () => {
    localStorage.setItem(`symmetry:queued-steer:${WORKROOM_ID}`, "steer A");
    const { room, sent } = createTestRoom({ cutSeq: 3, activeTurns: [TURN] });
    render(() => <FixtureWorkroom room={() => room} />);
    await expect.poll(() => room.state()).toBe("live");
    expect(sent.pushes).toEqual([]);
    room.server.turnEnded({ ...TURN, outcome: "completed" });
    await expect.poll(() => sent.pushes.map((push) => [push.event, push.payload["body"]])).toEqual([["post_message", "steer A"]]);
  });
});
