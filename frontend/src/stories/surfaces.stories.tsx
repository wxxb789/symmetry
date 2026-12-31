import type { JSX } from "@solidjs/web";
import { createRouter, memoryHistory } from "@solidjs/router";
import { Match, Switch, untrack } from "solid-js";
import type { Meta, StoryObj } from "storybook-solidjs-vite";
import { BoardView } from "../board/board-page.tsx";
import { InboxView } from "../inbox/inbox-page.tsx";
import { InstancesFleetView } from "../instances/instances-page.tsx";
import type { BoardResponse, CliCapability, FleetResponse, InboxResponse, ArchivedSession, ArchivedTurn, MemoryNote, SearchTurnHit } from "../lib/contract.ts";
import { SessionsMemoryView } from "../sessions/sessions-page.tsx";
import { AppShell } from "../shell/app-shell.tsx";
import { FIXTURE_USER } from "../workroom/fixture-workroom.tsx";

const DEMO_WORKROOMS = [
  { id: "wr-142", title: "SYM-142 · Worktree writer lock", harness: "CX" as const, state: "streaming" as const },
  { id: "wr-138", title: "SYM-138 · Entra PKCE login", harness: "CC" as const, state: "idle" as const },
  { id: "wr-135", title: "SYM-135 · Solid 2 virtualizer", harness: "OMP" as const, state: "attention" as const },
];

const DEMO_INBOX: InboxResponse = {
  user_id: FIXTURE_USER.id,
  counts: { total: 4, approvals: 1, attention: 1, relays: 1, conflicts: 1, threads: 0 },
  items: [
    {
      id: "approval:1",
      kind: "pending_approval",
      title: "Approval needed · bash (git push --force-with-lease)",
      detail: "SYM-142 · Enforce host filesystem worktree writer lock",
      href: "/portal/workrooms/wr-142",
      workroom_id: "wr-142",
      severity: "attention",
      occurred_at: "2026-12-10T10:15:00Z",
    },
    {
      id: "exec:1",
      kind: "steer_unknown",
      title: "steer_unknown · codex",
      detail: "SYM-135 · Solid 2 virtualizer scroll anchor",
      href: "/portal/workrooms/wr-135",
      workroom_id: "wr-135",
      severity: "attention",
      occurred_at: "2026-12-10T10:10:00Z",
    },
    {
      id: "relay:1",
      kind: "incoming_relay",
      title: "Relay staged · 8f4c1a2b",
      detail: "Alice staged candidate snapshot for SYM-142",
      href: "/portal/workrooms/wr-142?tab=participants",
      workroom_id: "wr-142",
      severity: "info",
      occurred_at: "2026-12-10T09:50:00Z",
    },
    {
      id: "dream:1",
      kind: "proposed_conflict",
      title: "Dreaming conflict · worktree-inode-lock",
      detail: "Proposed update conflicts with human-verified architecture_decision note",
      href: "/portal/sessions?view=memory&note=note-1",
      workroom_id: null,
      severity: "attention",
      occurred_at: "2026-12-10T09:20:00Z",
    },
  ],
};

const DEMO_BOARD: BoardResponse = {
  projects: [{ id: "proj-1", name: "Symmetry Core", slug: "sym" }],
  workrooms: [],
  has_more: false,
  next_cursor: null,
  tasks: [
    {
      id: "t-142",
      reference: "SYM-142",
      number: 142,
      project_id: "proj-1",
      project_slug: "sym",
      project_name: "Symmetry Core",
      title: "Enforce host filesystem worktree writer lock",
      state: "in_progress",
      execution_mode: "interactive",
      mode_generation: 2,
      driver_user_id: FIXTURE_USER.id,
      driver_name: "Han",
      driver_revision: 3,
      host_instance_id: "inst-1",
      workroom_id: "wr-142",
      default_agent_profile: "codex",
      room_seq: 44,
      updated_at: "2026-12-10T10:19:00Z",
      inserted_at: "2026-12-10T09:00:00Z",
      lock_version: 3,
      state_version: 3,
      allowed_actions: { can_takeover: true, can_switch_agent: true, can_cancel: true, can_update_state: true, is_driver: true, disabled_reason: null },
    },
    {
      id: "t-138",
      reference: "SYM-138",
      number: 138,
      project_id: "proj-1",
      project_slug: "sym",
      project_name: "Symmetry Core",
      title: "Entra PKCE browser-bound session refresh",
      state: "in_review",
      execution_mode: "gdd",
      mode_generation: 4,
      driver_user_id: "u-alice",
      driver_name: "Alice",
      driver_revision: 1,
      host_instance_id: "inst-2",
      workroom_id: "wr-138",
      default_agent_profile: "claude_code",
      room_seq: 28,
      updated_at: "2026-12-10T08:40:00Z",
      inserted_at: "2026-12-09T14:00:00Z",
      lock_version: 2,
      state_version: 2,
      allowed_actions: { can_takeover: true, can_switch_agent: true, can_cancel: true, can_update_state: true, is_driver: false, disabled_reason: null },
    },
  ],
};

const DEMO_SESSIONS: readonly ArchivedSession[] = [
  {
    session_id: "sess-142",
    native_session_id: "codex-142",
    title: "SYM-142 · Physical worktree lock",
    harness_kind: "codex",
    harness_version: "0.45.0",
    origin: "symmetry_run",
    origin_kind: "human",
    git_branch: "main",
    head_oid: "8f4c1a2b",
    outcome: "succeeded",
    project_id: "proj-1",
    project_slug: "sym",
    user_id: "u-bob",
    member_name: "Bob",
    turn_count: 14,
    incarnation_seq: 1,
    started_at: "2026-12-10T09:10:00Z",
    last_activity_at: "2026-12-10T10:15:00Z",
    files_touched: [],
  },
];

const DEMO_HITS: readonly SearchTurnHit[] = [
  {
    turn_id: "turn-24",
    session_id: "sess-142",
    incarnation_seq: 1,
    turn_seq: 24,
    role: "assistant",
    harness_kind: "codex",
    project_id: "proj-1",
    user_id: "u-bob",
    tool_name: "write_file",
    snippet: { text: "Resolve --git-dir via st_dev and st_ino to defeat bind-mount aliasing.", match_spans: [[22, 28], [33, 39]] },
    occurred_at: "2026-12-10T10:12:00Z",
    files_touched: ["daemon/internal/workspace/identity_posix.go"],
    match_field: "content_text",
    matched_in: "content_text",
    portal_path: "/portal/archive/sess-142?incarnation=1#turn-24",
  },
];

const DEMO_TURNS: readonly ArchivedTurn[] = [
  {
    turn_id: "turn-24",
    session_id: "sess-142",
    incarnation_seq: 1,
    turn_seq: 24,
    role: "assistant",
    model: "gpt-6.2-sol",
    tool_name: "write_file",
    files_touched: ["daemon/internal/workspace/identity_posix.go"],
    content_text: "Replaced lexical path hashing with kernel inode `(st_dev, st_ino)` resolution on `--git-dir`.",
    is_quarantined: false,
    is_imported_seed: false,
    occurred_at: "2026-12-10T10:12:00Z",
  },
];

const DEMO_NOTES: readonly MemoryNote[] = [
  {
    note_id: "note-1",
    project_id: "proj-1",
    slug: "worktree-inode-lock",
    category: "architecture_decision",
    state: "proposed_conflict",
    lock_version: 2,
    revision_count: 2,
    pinned: true,
    pinned_by_user_id: FIXTURE_USER.id,
    superseded_by_note_id: null,
    updated_at: "2026-12-10T09:20:00Z",
    current_revision: {
      revision_id: "rev-1",
      revision: 1,
      title: "Worktree writer locks must key on kernel inode, never lexical path",
      summary_line: "Always resolve --git-dir to st_dev + st_ino (POSIX) or volume serial + file index (Windows).",
      body_markdown: "Bind mounts and directory junctions alias the same Git worktree under distinct path strings.",
      authored_by_kind: "human",
      human_verified: true,
      disposition: "approved",
      inserted_at: "2026-12-08T10:00:00Z",
      citations: [
        {
          turn_id: "turn-24",
          session_id: "sess-142",
          incarnation_seq: 1,
          turn_seq: 24,
          excerpt: "Replaced lexical path hashing with kernel inode resolution.",
        },
      ],
    },
    pending_proposals: [
      {
        revision_id: "rev-2",
        revision: 2,
        title: "Fallback to lexical path when stat fails",
        summary_line: "Dream proposal suggesting lexical fallback on synthetic mounts.",
        body_markdown: "Proposed fallback conflicts with fail-closed attachment policy.",
        authored_by_kind: "dream_worker",
        human_verified: false,
        disposition: "proposed",
        inserted_at: "2026-12-10T09:20:00Z",
        citations: [],
      },
    ],
    revisions: [],
  },
];

function demoHarness(
  kind: CliCapability["kind"],
  steerMode: CliCapability["capabilities"]["steer_mode"],
  readonly: boolean,
): CliCapability {
  const capabilities: CliCapability["capabilities"] = {
    start: true,
    stream_events: true,
    cancel: true,
    steer_mode: steerMode,
    resume: true,
    readonly_enforcement: readonly ? "os_sandbox" : "none",
    local_ccc_target: true,
    approval_bridge: true,
    usage_reporting: "exact",
  };
  return {
    kind,
    installed: true,
    version_source: "executable_probe",
    capabilities,
    declared_capabilities: capabilities,
    verified: { executable_resolved: true, version_responded: true, local_ccc_resolved: true },
    models: [],
    model_source: "not_advertised",
    probed_at: "2026-12-10T10:10:00Z",
    probe_timed_out: false,
    output_overflow: false,
  };
}

const DEMO_FLEET: FleetResponse = {
  team_id: "team-1",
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
      manifest_sha256: "9c4e12ab34567890",
      presence_state: "online",
      drift_count: 0,
      drift: {},
      provenance: [],
      harnesses: [demoHarness("codex", "native_mid_turn", true), demoHarness("omp", "native_mid_turn", true)],
      reported_at: "2026-12-10T10:15:00Z",
    },
    {
      instance_id: "inst-2",
      owner_user_id: "u-maya",
      member_name: "Maya",
      instance_kind: "member",
      hostname: "maya-arch-ws",
      os: "Arch Linux",
      arch: "x64",
      status: "active",
      online: true,
      bundle_revision_id: "brev-23",
      bundle_revision: 23,
      manifest_sha256: "7a1d00ef99887766",
      presence_state: "online",
      drift_count: 1,
      drift: { modified: ["~/.codex/config.toml"] },
      provenance: [
        {
          artifact_id: "codex-mcp",
          kind: "mcp_server",
          scope: "team",
          target_path: "~/.codex/config.toml",
          bundle_revision_id: "brev-23",
          content_sha256: "7a1d00ef99887766",
          received_at: "2026-12-10T10:10:00Z",
          summary: "Team bundle v23 applied",
        },
      ],
      harnesses: [demoHarness("claude_code", "next_turn", false)],
      reported_at: "2026-12-10T10:10:00Z",
    },
  ],
  revisions: [
    {
      revision_id: "brev-24",
      revision: 24,
      manifest_sha256: "9c4e12ab34567890",
      git_commit_oid: "8f4c1a2b",
      origin: "git",
      note: "Add worktree-gc-prune executable skill",
      executable_change: true,
      approved_by_name: "Han",
      approved_at: "2026-12-10T08:00:00Z",
      inserted_at: "2026-12-10T08:00:00Z",
    },
  ],
  current_bundle: {
    revision_id: "brev-24",
    revision: 24,
    manifest_sha256: "9c4e12ab34567890",
    git_commit_oid: "8f4c1a2b",
    origin: "git",
    note: "Add worktree-gc-prune executable skill",
    executable_change: true,
    approved_by_name: "Han",
    approved_at: "2026-12-10T08:00:00Z",
    inserted_at: "2026-12-10T08:00:00Z",
    artifacts: [
      { id: "worktree-gc-prune", kind: "skill", scope: "team", target_path: ".agents/skills/worktree-gc-prune/run.sh", content_sha256: "abc123", executable: true, approved: false, approval_state: "pending" },
      { id: "symmetry-rules", kind: "rule", scope: "team", target_path: "AGENTS.md", content_sha256: "def456", executable: false, approved: false, approval_state: "not_required" },
    ],
  },
  pending_approvals: [
    { id: "worktree-gc-prune", kind: "skill", scope: "team", target_path: ".agents/skills/worktree-gc-prune/run.sh", content_sha256: "abc123", executable: true, approved: false, approval_state: "pending" },
  ],
  merge_proposals: [
    {
      proposal_id: "prop-1",
      instance_id: "inst-1",
      hostname: "han-linux-dev01",
      owner_user_id: FIXTURE_USER.id,
      artifact_id: "codex-mcp",
      target_path: "~/.codex/config.toml",
      state: "pending",
      preview_sha256: "feedbeef12345678",
      unified_diff: "--- a/config.toml\n+++ b/config.toml\n@@ -1,2 +1,3 @@\n [mcp]\n+symmetry = \"/usr/local/bin/symmetry mcp-proxy\"",
      base_content_sha256: "00112233",
      created_at: "2026-12-10T10:12:00Z",
    },
  ],
};

function Framed(props: { readonly path: string; readonly children: JSX.Element }): JSX.Element {
  const Router = createRouter({
    history: memoryHistory(untrack(() => props.path)),
    base: "/portal",
    routes: [
      {
        path: "*rest",
        component: () => (
          <AppShell user={FIXTURE_USER} onlineCount={2} inboxCount={4} workrooms={DEMO_WORKROOMS}>
            {props.children}
          </AppShell>
        ),
      },
    ],
  });
  return <Router>{(routed) => routed.children}</Router>;
}

function SurfaceHarness(props: { readonly surface: "inbox" | "board" | "sessions" | "instances" }): JSX.Element {
  return (
    <Switch>
      <Match when={props.surface === "inbox"}>
      <Framed path="/portal/inbox">
        <InboxView data={DEMO_INBOX} loading={false} error={null} />
      </Framed>
      </Match>
      <Match when={props.surface === "board"}>
      <Framed path="/portal/projects">
        <BoardView data={DEMO_BOARD} loading={false} error={null} />
      </Framed>
      </Match>
      <Match when={props.surface === "sessions"}>
      <Framed path="/portal/sessions?view=memory">
        <SessionsMemoryView
          sessions={DEMO_SESSIONS}
          turnHits={DEMO_HITS}
          turns={DEMO_TURNS}
          selectedSession={DEMO_SESSIONS[0] ?? null}
          notes={DEMO_NOTES}
          loadingSessions={false}
          loadingTurns={false}
          loadingNotes={false}
          error={null}
          statusMessage={null}
          onSelectSession={() => undefined}
          onQuarantineTurn={() => undefined}
          onPinNote={() => undefined}
          onApproveRevision={() => undefined}
          onRejectRevision={() => undefined}
          onEditNote={() => undefined}
          onSupersedeNote={() => undefined}
        />
      </Framed>
      </Match>
      <Match when={props.surface === "instances"}>
    <Framed path="/portal/instances">
      <InstancesFleetView
        data={DEMO_FLEET}
        loading={false}
        error={null}
        statusMessage={null}
        currentUserId={FIXTURE_USER.id}
        onApproveArtifact={() => undefined}
        onConsentProposal={() => undefined}
      />
    </Framed>
      </Match>
    </Switch>
  );
}

const meta = {
  title: "Surfaces/Product Surfaces",
  component: SurfaceHarness,
} satisfies Meta<typeof SurfaceHarness>;

export default meta;
type Story = StoryObj<typeof meta>;

export const Inbox: Story = { args: { surface: "inbox" } };
export const ProjectsBoard: Story = { args: { surface: "board" } };
export const SessionsAndMemory: Story = { args: { surface: "sessions" } };
export const InstancesAndFleet: Story = { args: { surface: "instances" } };
