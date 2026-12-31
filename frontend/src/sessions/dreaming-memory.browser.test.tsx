import { render } from "@solidjs/testing-library";
import { describe, expect, it, vi } from "vitest";
import { page } from "vitest/browser";
import { memoryNote, memoryRevision, type MemoryRevision } from "../test-support/portal.ts";
import { uuid } from "../test-support/wire.ts";
import { DreamingMemoryView, type LoadedRevisionsPage } from "./dreaming-memory.tsx";

const revision = (n: number, title: string, disposition: MemoryRevision["disposition"] = "proposed") =>
  memoryRevision({
    revision_id: uuid(850 + n),
    revision: n,
    title,
    disposition,
    body_markdown: `Body of ${title}`,
    citations: [{ turn_id: uuid(1), session_id: uuid(201), incarnation_seq: 2, turn_seq: 7, excerpt: "x" }],
  });
const historyPage = (revisions: MemoryRevision[], nextCursor: string | null = null): LoadedRevisionsPage => ({
  revisions,
  hasMore: nextCursor !== null,
  nextCursor,
});

async function mount(load: (noteId: string, cursor?: string | null) => Promise<LoadedRevisionsPage | null>, proposals: MemoryRevision[] = []) {
  const handlers = {
    onOpenCitation: vi.fn(),
    onPin: vi.fn(),
    onApprove: vi.fn(() => Promise.resolve(true)),
    onReject: vi.fn(() => Promise.resolve(true)),
    onEdit: vi.fn(),
    onSupersede: vi.fn(),
  };
  const note = memoryNote({ revision_count: 8, revisions: [], pending_proposals: proposals });
  render(() => <DreamingMemoryView notes={[note]} loading={false} selectedNoteId={null} statusMessage={null} onLoadRevisions={load} {...handlers} />);
  await page.getByRole("button", { name: /^Actions for/ }).click();
  await page.getByRole("button", { name: "History (8)" }).click();
  return handlers;
}

const row = (title: string) => page.getByRole("listitem").filter({ hasText: title });
const decisions = () => page.getByRole("button", { name: /^(Approve|Reject)$/ });

it("pages history, expands a revision's body and citations, and approves it there", async () => {
  let approved = false;
  const load = vi.fn((_noteId: string, cursor?: string | null) =>
    Promise.resolve(
      cursor === "older" ? historyPage([revision(6, "Older proposal", approved ? "approved" : "proposed")]) : historyPage([revision(7, "Newer", "approved")], "older"),
    ),
  );
  const handlers = await mount(load);
  await page.getByRole("button", { name: "Load older revisions" }).click();
  const older = row("Older proposal");
  await older.getByRole("button", { name: "Inspect" }).click();
  await expect.element(older.getByText("Body of Older proposal")).toBeVisible();
  await older.getByRole("button", { name: /inc 2 · #7/ }).click();
  expect(handlers.onOpenCitation).toHaveBeenCalledExactlyOnceWith(uuid(201), 2, 7);

  approved = true;
  load.mockImplementationOnce(() => Promise.resolve(historyPage([revision(6, "Older proposal", "approved")])));
  await older.getByRole("button", { name: "Approve" }).click();
  await expect.element(row("Older proposal")).toMatchTextContent("approved · Older proposal");
  expect(decisions().query()).toBeNull();
});

describe("after a decision", () => {
  it.each([
    { button: "Approve", disposition: "approved" },
    { button: "Reject", disposition: "rejected" },
  ])("$button stays $disposition when the history readback fails", async ({ button, disposition }) => {
    let reads = 0;
    await mount(() => Promise.resolve((reads += 1) === 1 ? historyPage([revision(6, "Older proposal")]) : null));
    await row("Older proposal").getByRole("button", { name: button }).click();
    await expect.poll(() => reads).toBe(2);
    await expect.element(row("Older proposal")).toMatchTextContent(`${disposition} · Older proposal`);
    expect(decisions().query()).toBeNull();
  });

  it("discards a history load that was already in flight", async () => {
    const stale = Promise.withResolvers<LoadedRevisionsPage>();
    let reads = 0;
    const inline = revision(6, "Inline proposal");
    await mount(() => ((reads += 1) === 1 ? stale.promise : Promise.resolve(historyPage([revision(6, "Inline proposal", "approved")]))), [inline]);
    await page.getByRole("button", { name: "Approve" }).click();
    await expect.element(row("Inline proposal")).toMatchTextContent("approved · Inline proposal");
    stale.resolve(historyPage([inline]));
    await new Promise((resolve) => requestAnimationFrame(resolve));
    await expect.element(row("Inline proposal")).toMatchTextContent("approved · Inline proposal");
  });
});
