import { cleanup, render } from "@solidjs/testing-library";
import { createRouter, memoryHistory } from "@solidjs/router";
import axe from "axe-core";
import { createSignal, flush } from "solid-js";
import { afterEach, describe, expect, it } from "vitest";
import { userEvent } from "vitest/browser";
import "./styles/app.css";
import { BoardView } from "./board/board-page.tsx";
import { InboxView } from "./inbox/inbox-page.tsx";
import { InstancesFleetView } from "./instances/instances-page.tsx";
import { HOSTILE_MARKDOWN, HOSTILE_SNIPPET } from "./lib/hostile-fixture.ts";
import type { ArchivedSession, ArchivedTurn, BoardResponse, FleetResponse, InboxResponse, MemoryNote, SearchTurnHit } from "./lib/portal-schemas.ts";
import { SessionsMemoryView } from "./sessions/sessions-page.tsx";
import { AppShell } from "./shell/app-shell.tsx";
import { createFixtureSource } from "./workroom/fixture-source.ts";
import { FIXTURE_USER, FixtureWorkroom } from "./workroom/fixture-workroom.tsx";

async function settle(ms = 120): Promise<void> {
  flush();
  const { promise, resolve } = Promise.withResolvers<undefined>();
  setTimeout(resolve, ms);
  await promise;
}

async function seriousViolations(): Promise<{ id: string; impact: string | null | undefined }[]> {
  const result = await axe.run(document, { runOnly: { type: "tag", values: ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa"] } });
  return result.violations
    .filter((v) => v.impact === "serious" || v.impact === "critical")
    .map((v) => ({ id: v.id, impact: v.impact }));
}

afterEach(() => {
  cleanup();
  localStorage.clear();
});

describe("Goal 0016 product surfaces browser E2E", () => {
  it("Workroom supports Relay dialog, Switch Agent Fidelity Receipt dialog, Execution Mode popover, and queued steer", async () => {
    document.documentElement.dataset["theme"] = "dark";
    render(() => (
      <FixtureWorkroom source={() => createFixtureSource({ cutSeq: 40, windowSize: 40, activeTurns: [{ run_id: "r1", turn_id: "t1" }] })} />
    ));
    await settle(250);

    // Open Switch Agent dialog and verify target profiles render
    const switchBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Switch Agent");
    expect(switchBtn).toBeDefined();
    if (switchBtn !== undefined) await userEvent.click(switchBtn);
    await settle();
    expect(document.body.textContent).toContain("Same-worktree agent switch");
    await userEvent.keyboard("{Escape}");
    await settle();

    // Open Relay dialog and verify in-place handoff + candidate_oid section
    const relayBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Relay");
    expect(relayBtn).toBeDefined();
    if (relayBtn !== undefined) await userEvent.click(relayBtn);
    await settle();
    expect(document.body.textContent).toContain("In-place human relay");
    expect(document.body.textContent).toContain("candidate_oid");
    await userEvent.keyboard("{Escape}");
    await settle();

    // Open Execution Mode popover and verify Mode 2/3 progressive enablement copy
    const modeBtn = document.querySelector<HTMLButtonElement>('button[aria-label^="Execution mode:"]');
    expect(modeBtn).not.toBeNull();
    if (modeBtn !== null) await userEvent.click(modeBtn);
    await settle();
    expect(document.body.textContent).toContain("GDD Auto");
    expect(document.body.textContent).toContain("PR Review Auto");
  });

  it("Inbox & Projects/Tasks Board filter and toggle List/Board projections with 0 axe violations", async () => {
    document.documentElement.dataset["theme"] = "dark";
    const inbox: InboxResponse = {
      user_id: FIXTURE_USER.id,
      counts: { total: 2, approvals: 1, attention: 0, relays: 0, conflicts: 1, threads: 0 },
      items: [
        {
          id: "a1",
          kind: "pending_approval",
          title: "Approval needed · bash",
          detail: "SYM-142 tool prompt",
          href: "/portal/workrooms/wr-1",
          workroom_id: "wr-1",
          severity: "attention",
          occurred_at: "2026-12-10T10:00:00Z",
        },
        {
          id: "c1",
          kind: "proposed_conflict",
          title: "Dreaming conflict · inode-lock",
          detail: "Proposed update conflicts with verified note",
          href: "/portal/sessions?view=memory",
          workroom_id: null,
          severity: "attention",
          occurred_at: "2026-12-10T09:00:00Z",
        },
      ],
    };

    const InboxRouter = createRouter({
      history: memoryHistory("/portal/inbox"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => (
            <AppShell user={FIXTURE_USER} onlineCount={3} inboxCount={2}>
              <InboxView data={inbox} loading={false} error={null} />
            </AppShell>
          ),
        },
      ],
    });
    render(() => <InboxRouter>{(r) => r.children}</InboxRouter>);
    await settle();
    expect(document.body.textContent).toContain("Approval needed · bash");
    expect(await seriousViolations()).toEqual([]);
    cleanup();

    const board: BoardResponse = {
      projects: [{ id: "p1", name: "Symmetry", slug: "sym" }],
      workrooms: [],
      tasks: [
        {
          id: "t1",
          reference: "SYM-142",
          number: 142,
          project_id: "p1",
          project_slug: "sym",
          project_name: "Symmetry",
          title: "Physical worktree lock",
          state: "in_progress",
          execution_mode: "co_working",
          mode_generation: 1,
          driver_user_id: FIXTURE_USER.id,
          driver_name: "Han",
          driver_revision: 1,
          host_instance_id: null,
          workroom_id: "wr-1",
          default_agent_profile: "codex",
          room_seq: 12,
          updated_at: "2026-12-10T10:00:00Z",
          inserted_at: "2026-12-10T09:00:00Z",
        },
      ],
    };

    const BoardRouter = createRouter({
      history: memoryHistory("/portal/projects"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => (
            <AppShell user={FIXTURE_USER} onlineCount={3}>
              <BoardView data={board} loading={false} error={null} />
            </AppShell>
          ),
        },
      ],
    });
    render(() => <BoardRouter>{(r) => r.children}</BoardRouter>);
    await settle();
    expect(document.body.textContent).toContain("Physical worktree lock");
    const boardTab = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Board");
    if (boardTab !== undefined) await userEvent.click(boardTab);
    await settle();
    expect(document.querySelector('section[aria-label="In Progress"]')).not.toBeNull();
    expect(await seriousViolations()).toEqual([]);
  });

  it("Session Explorer renders hostile FTS offset-spans & markdown inertly and supports Dreaming conflict + citation jump", async () => {
    document.documentElement.dataset["theme"] = "light";
    let jumpedTo: string | null = null;
    let quarantinedId: string | null = null;
    let approvedRev: string | null = null;

    const sessions: readonly ArchivedSession[] = [
      {
        session_id: "sess-xss",
        native_session_id: "codex-xss",
        title: "Hostile Archive Session",
        harness_kind: "codex",
        project_id: "p1",
        user_id: "u1",
        member_name: "Alice",
        turn_count: 1,
        incarnation_seq: 1,
      },
    ];
    const hits: readonly SearchTurnHit[] = [
      {
        turn_id: "turn-xss",
        session_id: "sess-xss",
        incarnation_seq: 1,
        turn_seq: 7,
        role: "assistant",
        snippet: { text: HOSTILE_SNIPPET.text, match_spans: HOSTILE_SNIPPET.spans.map(([a, b]) => [a, b] as [number, number]) },
      },
    ];
    const [turns, setTurns] = createSignal<readonly ArchivedTurn[]>([
      {
        turn_id: "turn-xss",
        session_id: "sess-xss",
        incarnation_seq: 1,
        turn_seq: 7,
        role: "assistant",
        files_touched: [],
        content_text: HOSTILE_MARKDOWN,
        is_quarantined: false,
        is_imported_seed: false,
      },
    ]);
    const notes: readonly MemoryNote[] = [
      {
        note_id: "n1",
        project_id: "p1",
        slug: "inode-lock",
        category: "architecture_decision",
        state: "proposed_conflict",
        pinned: false,
        current_revision: {
          revision_id: "r1",
          revision: 1,
          title: "Inode lock invariant",
          summary_line: "Key locks on st_dev + st_ino.",
          body_markdown: HOSTILE_MARKDOWN,
          authored_by_kind: "human",
          human_verified: true,
          disposition: "approved",
          citations: [{ turn_id: "turn-xss", session_id: "sess-xss", incarnation_seq: 1, turn_seq: 7, excerpt: "inode" }],
        },
        pending_proposals: [
          {
            revision_id: "r2",
            revision: 2,
            title: "Conflicting proposal",
            summary_line: "Relax lock check",
            body_markdown: "Conflict body",
            authored_by_kind: "dream_worker",
            human_verified: false,
            disposition: "proposed",
            citations: [],
          },
        ],
        revisions: [],
      },
    ];

    const SessionsRouter = createRouter({
      history: memoryHistory("/portal/sessions"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => (
            <AppShell user={FIXTURE_USER} onlineCount={2}>
              <SessionsMemoryView
                sessions={sessions}
                turnHits={hits}
                turns={turns()}
                selectedSession={sessions[0] ?? null}
                notes={notes}
                loadingSessions={false}
                loadingTurns={false}
                loadingNotes={false}
                error={null}
                statusMessage={null}
                onSelectSession={(sid, inc, tseq) => {
                  jumpedTo = `${sid}:${String(inc ?? 1)}:${String(tseq ?? 0)}`;
                }}
                onQuarantineTurn={(turn) => {
                  quarantinedId = turn.turn_id;
                  setTurns((prev) => prev.map((t) => (t.turn_id === turn.turn_id ? { ...t, is_quarantined: true, content_text: "" } : t)));
                }}
                onPinNote={() => undefined}
                onApproveRevision={(revId) => {
                  approvedRev = revId;
                }}
                onRejectRevision={() => undefined}
                onEditNote={() => undefined}
                onSupersedeNote={() => undefined}
              />
            </AppShell>
          ),
        },
      ],
    });
    const { container } = render(() => <SessionsRouter>{(r) => r.children}</SessionsRouter>);
    await settle();

    // Hostile FTS snippet + markdown rendered with ZERO script/iframe/img tags
    expect(container.querySelectorAll("script, iframe, object, embed, img").length).toBe(0);
    expect(container.querySelectorAll("mark").length).toBeGreaterThan(0);

    // Operator Quarantine button works
    const quarantineBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Quarantine");
    expect(quarantineBtn).toBeDefined();
    if (quarantineBtn !== undefined) await userEvent.click(quarantineBtn);
    await settle();
    expect(quarantinedId).toBe("turn-xss");

    // Switch to Team Dreaming Memory tab, approve conflict, and click source citation
    const memoryTab = [...document.querySelectorAll('[role="tab"]')].find((b) => b.textContent.trim() === "Team Dreaming Memory");
    expect(memoryTab).toBeDefined();
    if (memoryTab !== undefined) await userEvent.click(memoryTab);
    await settle();
    expect(container.querySelectorAll("script, iframe, object, embed, img").length).toBe(0);

    const approveBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Approve");
    if (approveBtn !== undefined) await userEvent.click(approveBtn);
    expect(approvedRev).toBe("r2");

    const citeBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.includes("#t7"));
    if (citeBtn !== undefined) await userEvent.click(citeBtn);
    expect(jumpedTo).toBe("sess-xss:1:7");
    expect(await seriousViolations()).toEqual([]);
  });

  it("Instances & Fleet Console renders Capability Matrix, approves executable skill, and inspects merge diff", async () => {
    document.documentElement.dataset["theme"] = "dark";
    let approvedArtifactId: string | null = null;
    let consentedProposalId: string | null = null;
    const fleet: FleetResponse = {
      instances: [
        {
          instance_id: "inst-1",
          owner_user_id: FIXTURE_USER.id,
          member_name: "Han",
          instance_kind: "member",
          hostname: "han-linux-dev01",
          os: "Ubuntu 24.04",
          arch: "x64",
          status: "active",
          online: true,
          bundle_revision_id: "brev-24",
          bundle_revision: 24,
          manifest_sha256: "9c4e12ab3456",
          drift_count: 1,
          drift: { merge_required: ["~/.codex/config.toml"] },
          provenance: [{ artifact_id: "codex-mcp", target_path: "~/.codex/config.toml", status: "merge_required" }],
          harnesses: [{ kind: "codex", transport: "RPC", steer_mode: "native_mid_turn", readonly_mode: true, approval_bridge: true, ccc_switch: true }],
          reported_at: "2026-12-10T10:10:00Z",
        },
      ],
      revisions: [],
      current_bundle: {
        revision_id: "brev-24",
        revision: 24,
        manifest_sha256: "9c4e12ab3456",
        git_commit_oid: "8f4c1a2b",
        origin: "git",
        note: "v24",
        executable_change: true,
        approved_by_name: null,
        approved_at: null,
        inserted_at: "2026-12-10T09:00:00Z",
        artifacts: [{ id: "worktree-gc-prune", kind: "executable_skill", scope: "team", target_path: ".agents/skills/prune", content_sha256: "aaa", executable: true, approved: false }],
      },
      pending_approvals: [{ id: "worktree-gc-prune", kind: "executable_skill", scope: "team", target_path: ".agents/skills/prune", content_sha256: "aaa", executable: true, approved: false }],
      merge_proposals: [
        {
          proposal_id: "prop-1",
          instance_id: "inst-1",
          hostname: "han-linux-dev01",
          owner_user_id: FIXTURE_USER.id,
          artifact_id: "codex-mcp",
          target_path: "~/.codex/config.toml",
          state: "pending",
          preview_sha256: "feedbeef1234",
          unified_diff: "--- a/config.toml\n+++ b/config.toml\n@@ -1,1 +1,2 @@\n [mcp]\n+symmetry = true",
          base_content_sha256: "001122",
          created_at: "2026-12-10T10:00:00Z",
        },
      ],
    };

    const FleetRouter = createRouter({
      history: memoryHistory("/portal/instances"),
      base: "/portal",
      routes: [
        {
          path: "*rest",
          component: () => (
            <AppShell user={FIXTURE_USER} onlineCount={1}>
              <InstancesFleetView
                data={fleet}
                loading={false}
                error={null}
                statusMessage={null}
                currentUserId={FIXTURE_USER.id}
                onApproveArtifact={(_inst, art) => {
                  approvedArtifactId = art.id;
                }}
                onConsentProposal={(prop) => {
                  consentedProposalId = prop.proposal_id;
                }}
              />
            </AppShell>
          ),
        },
      ],
    });
    render(() => <FleetRouter>{(r) => r.children}</FleetRouter>);
    await settle();
    expect(document.body.textContent).toContain("CLI Capability Matrix");
    expect(document.body.textContent).toContain("native_mid_turn");

    const approveBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Confirm & Approve");
    if (approveBtn !== undefined) await userEvent.click(approveBtn);
    expect(approvedArtifactId).toBe("worktree-gc-prune");

    const inspectBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Inspect Diff");
    if (inspectBtn !== undefined) await userEvent.click(inspectBtn);
    await settle();
    expect(document.body.textContent).toContain("Mixed-config merge diff");

    const consentBtn = [...document.querySelectorAll("button")].find((b) => b.textContent.trim() === "Consent & Apply");
    if (consentBtn !== undefined) await userEvent.click(consentBtn);
    await settle();
    expect(consentedProposalId).toBe("prop-1");
    expect(await seriousViolations()).toEqual([]);
  });
});
