import { expect, it, vi } from "vitest";
import { page } from "vitest/browser";
import { archiveSession, archiveTurn, memoryNote, memoryRevision } from "../test-support/portal.ts";
import { renderAtRoute } from "../test-support/render.tsx";
import { uuid } from "../test-support/wire.ts";
import { SessionsMemoryView } from "./sessions-view.tsx";

const HOSTILE = '<script>window.pwned = 1</script><iframe src="/x"></iframe><img src="/x" onerror="window.pwned = 1">';

const inert = (): void => {
  expect(document.querySelectorAll("main script, main iframe, main img")).toHaveLength(0);
  expect(document.body.textContent).toContain("<script>");
};

it("renders hostile snippets and markdown inert and routes each action to its handler", async () => {
  const session = archiveSession({ session_id: uuid(201) });
  const turn = archiveTurn(1, { content_text: HOSTILE });
  const proposal = memoryRevision({ revision_id: uuid(900), title: "Proposal", disposition: "proposed" });
  const note = memoryNote({
    current_revision: memoryRevision({
      body_markdown: HOSTILE,
      citations: [{ turn_id: turn.turn_id, session_id: session.session_id, incarnation_seq: 2, turn_seq: 7, excerpt: "x" }],
    }),
    pending_proposals: [proposal],
  });
  const onQuarantineTurn = vi.fn();
  const onApproveRevision = vi.fn(() => true);
  const onSelectSession = vi.fn();
  const view = () => (
    <SessionsMemoryView
      sessions={[session]}
      turnHits={[
        {
          turn_id: turn.turn_id,
          session_id: session.session_id,
          incarnation_seq: 1,
          turn_seq: 1,
          role: "assistant",
          harness_kind: "codex",
          project_id: session.project_id,
          user_id: session.user_id,
          tool_name: null,
          files_touched: [],
          occurred_at: null,
          snippet: { text: `${HOSTILE} needle`, match_spans: [[HOSTILE.length + 1, HOSTILE.length + 7]] },
          match_field: "content_text",
          matched_in: "content_text",
          portal_path: "/portal/archive/x",
        },
      ]}
      turns={[turn]}
      selectedSession={session}
      notes={[note]}
      loadingSessions={false}
      loadingTurns={false}
      loadingNotes={false}
      error={null}
      statusMessage={null}
      onSelectSession={onSelectSession}
      onQuarantineTurn={onQuarantineTurn}
      onApproveRevision={onApproveRevision}
      onRejectRevision={() => true}
      onPinNote={() => true}
      onEditNote={() => true}
      onSupersedeNote={() => true}
    />
  );
  const { container } = renderAtRoute("/portal/sessions", view);
  await expect.element(page.getByRole("article")).toBeInTheDocument();
  inert();
  expect([...container.querySelectorAll("mark")].map((mark) => mark.textContent)).toEqual(["needle"]);
  await page.getByRole("button", { name: "Quarantine" }).click({ force: true });
  expect(onQuarantineTurn).toHaveBeenCalledExactlyOnceWith(turn);

  await page.getByRole("tab", { name: "Team Dreaming Memory" }).click();
  await page.getByRole("button", { name: "Approve" }).click();
  expect(onApproveRevision).toHaveBeenCalledExactlyOnceWith(note, proposal);
  inert();
  await page.getByRole("button", { name: /#t7/ }).click();
  expect(onSelectSession).toHaveBeenCalledExactlyOnceWith(session.session_id, 2, 7);
  expect((window as { pwned?: number }).pwned).toBeUndefined();
});
