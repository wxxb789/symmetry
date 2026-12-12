import { cleanup, render } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import { page, userEvent } from "vitest/browser";
import "../styles/app.css";
import type { CommandEntry } from "../lib/workroom-channel.ts";
import { Composer } from "./composer.tsx";
import { DiffLines } from "./inspector.tsx";
import { RowBody } from "./rows.tsx";
import { fixtureFrames } from "./fixture-data.ts";
import { advanceFixtureCut, createFixtureSource } from "./fixture-source.ts";
import type { WorkroomSource } from "./source.ts";
import { Timeline } from "./timeline.tsx";

afterEach(() => {
  cleanup();
  localStorage.clear();
});

async function until(check: () => boolean, ms = 5000): Promise<void> {
  const deadline = performance.now() + ms;
  while (!check()) {
    if (performance.now() > deadline) throw new Error("condition not reached");
    const { promise, resolve } = Promise.withResolvers<undefined>();
    setTimeout(resolve, 16);
    await promise;
  }
}

function mount(scrollKey: string): () => WorkroomSource {
  let source: WorkroomSource | undefined;
  render(() => {
    source = createFixtureSource({ cutSeq: 2000 });
    return (
      <div style={{ height: "800px", display: "flex", "flex-direction": "column" }}>
        <Timeline source={source} scrollKey={scrollKey} lens="focused" />
      </div>
    );
  });
  return () => {
    if (source === undefined) throw new Error("source not created");
    return source;
  };
}

const scroller = (): HTMLElement => {
  const element = document.querySelector<HTMLElement>('[role="log"]');
  if (element === null) throw new Error("timeline missing");
  return element;
};

describe("timeline windows", () => {
  it("Jump to latest replaces a paged-away window with the live tail and pins to it", async () => {
    await page.viewport(1200, 900);
    const get = mount("jump");
    await until(() => get().channel.phase === "live" && document.querySelector("[data-row-key]") !== null);
    const source = get();
    expect(source.channel.replaceWindow({ events: fixtureFrames(300, 500), redaction_version: 0 }, source.channel.historyTicket())).toBe("applied");
    source.view.sync();
    advanceFixtureCut(source, 2010);
    flush();
    scroller().scrollTop = 0;
    await until(() => [...document.querySelectorAll("button")].some((button) => button.textContent.includes("Jump to latest")));
    const jump = [...document.querySelectorAll("button")].find((button) => button.textContent.includes("Jump to latest"));
    jump?.click();
    await until(() => !source.channel.hasNewer && document.querySelector(`[data-row-key="evt-1-2010"]`) !== null);
    const log = scroller();
    await until(() => log.scrollHeight - log.scrollTop - log.clientHeight <= 24);
    expect(source.channel.entries.at(-1)?.seq).toBe(2010);
    await until(() => source.channel.followTail);
  });

  it("restores the saved reading position (event + offset) from a paged-back window, flushing it on teardown", async () => {
    await page.viewport(1200, 900);
    const first = mount("restore");
    await until(() => first().channel.phase === "live" && document.querySelector("[data-row-key]") !== null);
    expect(first().channel.replaceWindow({ events: fixtureFrames(1000, 1200), redaction_version: 0 }, first().channel.historyTicket())).toBe("applied");
    first().view.sync();
    flush();
    await until(() => document.querySelector('[data-row-key="evt-1-1100"]') !== null || scroller().scrollHeight > 0);
    scroller().scrollTop = Math.round(scroller().scrollHeight / 2);
    await until(() => scroller().querySelector("[data-row-key]") !== null);
    const { promise, resolve } = Promise.withResolvers<undefined>();
    requestAnimationFrame(() => resolve(undefined));
    await promise;
    // Leave within the 250 ms persistence debounce.
    cleanup();
    const saved = localStorage.getItem("symmetry:scroll:restore");
    expect(saved).toMatch(/^\d+:-?\d+(\.\d+)?$/);
    const [seq = 0, delta = 0] = (saved ?? "").split(":").map(Number);
    expect(seq).toBeGreaterThanOrEqual(1000);
    expect(seq).toBeLessThan(1200);

    const second = mount("restore");
    await until(() => second().channel.phase === "live");
    // The tail window (1401..2000) does not contain the anchor: the slice around it is loaded and scrolled to.
    const key = `evt-1-${String(seq)}`;
    await until(() => document.querySelector(`[data-row-key="${key}"]`) !== null);
    await until(() => {
      const row = document.querySelector(`[data-row-key="${key}"]`);
      return row !== null && Math.abs(scroller().getBoundingClientRect().top - row.getBoundingClientRect().top - delta) < 1;
    });
    expect(second().channel.hasNewer).toBe(true);
  });
});

const entry = (clientMsgId: string, body: string, status: CommandEntry["status"]): CommandEntry => ({
  clientMsgId,
  kind: "post_message",
  payload: { body },
  body,
  status,
  reason: status === "rejected" ? "forbidden" : null,
  outcome: null,
  seq: null,
});

describe("composer delivery", () => {
  it("keeps the draft until acknowledged, retries a receipt-less message under its id, and keeps a rejected one editable", async () => {
    const [commands, setCommands] = createSignal<readonly CommandEntry[]>([]);
    const sends: { body: string; id: string | undefined }[] = [];
    render(() => (
      <Composer
        workroomId="w1"
        target="Codex"
        onSend={(body, id) => {
          sends.push({ body, id });
          const clientMsgId = id ?? `m${String(sends.length)}`;
          setCommands([entry(clientMsgId, body, "pending")]);
          return clientMsgId;
        }}
        restore={() => undefined}
        command={(id) => commands().find((command) => command.clientMsgId === id)}
      />
    ));
    const field = document.querySelector("textarea");
    const submit = document.querySelector<HTMLButtonElement>('button[type="submit"]');
    if (field === null || submit === null) throw new Error("composer missing");
    await userEvent.type(field, "ship it");
    submit.click();
    flush();
    expect(sends).toEqual([{ body: "ship it", id: undefined }]);
    expect(field.value).toBe("ship it");
    expect(field.readOnly).toBe(true);
    expect(localStorage.getItem("symmetry:draft:w1")).toBe("ship it");

    setCommands([entry("m1", "ship it", "unknown")]);
    flush();
    expect(submit.textContent).toContain("Retry send");
    submit.click();
    flush();
    expect(sends.at(-1)).toEqual({ body: "ship it", id: "m1" });

    setCommands([entry("m1", "ship it", "synced")]);
    flush();
    expect(field.value).toBe("");
    expect(localStorage.getItem("symmetry:draft:w1")).toBeNull();

    await userEvent.type(field, "second");
    submit.click();
    flush();
    setCommands([entry("m3", "second", "rejected")]);
    flush();
    expect(field.value).toBe("second");
    expect(field.readOnly).toBe(false);
    expect(document.body.textContent).toContain("Not sent · forbidden");
  });
});

describe("P2 regressions: DiffLines height parity & CollapsibleTools Trace/shimmer", () => {
  it("DiffLines virtualized rows render at exact 28px height matching virtualizer estimate", async () => {
    const lines = Array.from({ length: 160 }, (_, idx) => ({
      kind: idx % 3 === 0 ? ("add" as const) : ("context" as const),
      oldNo: idx + 1,
      newNo: idx + 1,
      text: `line ${String(idx + 1)}`,
    }));
    const view = render(() => (
      <div class="font-mono text-mono-xs leading-5 tabular-nums">
        <DiffLines lines={lines} />
      </div>
    ));
    flush();
    await until(() => view.container.querySelectorAll(".grid").length > 0);
    const rows = view.container.querySelectorAll<HTMLElement>(".grid");
    expect(rows.length).toBeGreaterThan(0);
    expect(rows.length).toBeLessThan(160);
    const firstRow = rows[0];
    expect(firstRow).toBeDefined();
    if (firstRow !== undefined) expect(Math.round(firstRow.getBoundingClientRect().height)).toBe(28);
    const spacer = view.container.querySelector<HTMLElement>('[style*="height"]');
    expect(spacer?.style.height).toBe(`${String(160 * 28)}px`);
  });

  it("CollapsibleTools collapses cleanly in Trace lens and shimmers only for active tools", async () => {
    const [lens, setLens] = createSignal<"focused" | "trace">("trace");
    const completedModel = {
      kind: "event" as const,
      key: "evt-1-1",
      seq: 1,
      event: {
        schema_version: "symmetry.v2.room_event" as const,
        workroom_id: "w1",
        seq: 1,
        id: "e1",
        kind: "message" as const,
        author_kind: "agent" as const,
        author_agent_profile: "codex",
        occurred_at: "2026-12-12T10:00:00Z",
        payload: {
          body: "Done.",
          tool_summary: "2 tool calls · 140 ms",
          tool_calls: [{ name: "read", status: "ok", duration_ms: 40 }],
        },
      },
    };
    const runningModel = {
      kind: "event" as const,
      key: "evt-1-2",
      seq: 2,
      event: {
        ...completedModel.event,
        seq: 2,
        id: "e2",
        payload: {
          body: "Working…",
          tool_summary: "1 tool call · running",
          tool_calls: [{ name: "bash", status: "running", duration_ms: null }],
        },
      },
    };
    const view = render(() => (
      <div class="flex flex-col gap-md">
        <RowBody model={completedModel} streamText={undefined} rowKey="evt-1-1" lens={lens()} />
        <RowBody model={runningModel} streamText={undefined} rowKey="evt-1-2" lens={lens()} />
      </div>
    ));
    flush();
    const completedBtn = view.getByRole("button", { name: /2 tool calls/ });
    expect(completedBtn.getAttribute("aria-expanded")).toBe("true");
    expect(completedBtn.parentElement?.classList.contains("tool-shimmer")).toBe(false);

    const runningBtn = view.getByRole("button", { name: /1 tool call/ });
    expect(runningBtn.parentElement?.classList.contains("tool-shimmer")).toBe(true);

    await userEvent.click(completedBtn);
    flush();
    expect(completedBtn.getAttribute("aria-expanded")).toBe("false");

    // Switching lens resets user override to the new lens default
    setLens("focused");
    flush();
    expect(completedBtn.getAttribute("aria-expanded")).toBe("false");
    setLens("trace");
    flush();
    expect(completedBtn.getAttribute("aria-expanded")).toBe("true");
  });
});
