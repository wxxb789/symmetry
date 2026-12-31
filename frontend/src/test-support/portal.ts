/** Contract-valid portal HTTP views. Builders take shallow overrides; see `wire.ts` for Workroom payloads. */
import { AT, contract, TASK_ID, USER, uuid, WORKROOM_ID, type Wire } from "./wire.ts";

type Item<K extends Parameters<typeof contract>[0], F extends keyof Wire<K>> = Wire<K>[F] extends readonly (infer T)[] ? T : never;

export const PROJECT = { id: uuid(100), name: "Symmetry Core", slug: "sym" };
export const CSRF_TOKEN = "c".repeat(43);

export const authSession = (overrides: Partial<Wire<"auth-session">> = {}): Wire<"auth-session"> =>
  contract("auth-session", {
    schema_version: "symmetry.v2.auth_session",
    expires_at: AT,
    csrf_token: CSRF_TOKEN,
    user: { ...USER },
    ...overrides,
  });

export function inbox(items: Item<"portal-inbox-view", "items">[] = []): Wire<"portal-inbox-view"> {
  const counts = { total: items.length, approvals: 0, attention: 0, relays: 0, conflicts: 0, threads: 0 };
  return contract("portal-inbox-view", { user_id: USER.id, items, counts });
}

/** Everything allowed, as the driver sees an open task. */
const allowedActions = () => ({
  can_takeover: true,
  can_switch_agent: true,
  can_cancel: true,
  can_update_state: true,
  is_driver: true,
  disabled_reason: null,
});

export type BoardTask = Item<"portal-board-view", "tasks">;

export const boardTask = (overrides: Partial<BoardTask> = {}): BoardTask =>
  contract("portal-task-view", {
    id: TASK_ID,
    reference: "SYM-1",
    number: 1,
    project_id: PROJECT.id,
    project_slug: PROJECT.slug,
    project_name: PROJECT.name,
    title: "Enforce the worktree writer lock",
    state: "open",
    lock_version: 1,
    execution_mode: "interactive",
    mode_generation: 1,
    driver_user_id: null,
    driver_name: null,
    driver_revision: 1,
    host_instance_id: null,
    workroom_id: WORKROOM_ID,
    default_agent_profile: "codex",
    room_seq: 0,
    state_version: 1,
    allowed_actions: allowedActions(),
    updated_at: AT,
    inserted_at: AT,
    ...overrides,
  });

export const board = (overrides: Partial<Wire<"portal-board-view">> = {}): Wire<"portal-board-view"> =>
  contract("portal-board-view", { projects: [PROJECT], tasks: [], workrooms: [], has_more: false, next_cursor: null, ...overrides });

export type ArchiveSession = Item<"portal-archive-sessions-view", "sessions">;
export type ArchiveTurn = Item<"portal-session-turns-view", "turns">;

export const archiveSession = (overrides: Partial<ArchiveSession> = {}): ArchiveSession => ({
  session_id: uuid(200),
  native_session_id: "native-1",
  title: "Writer lock investigation",
  harness_kind: "codex",
  harness_version: null,
  origin: "daemon",
  origin_kind: "run",
  git_branch: "main",
  head_oid: null,
  outcome: null,
  project_id: PROJECT.id,
  project_slug: PROJECT.slug,
  user_id: USER.id,
  member_name: USER.display_name,
  turn_count: 1,
  incarnation_seq: 1,
  started_at: AT,
  last_activity_at: AT,
  files_touched: [],
  ...overrides,
});

export const archiveTurn = (seq: number, overrides: Partial<ArchiveTurn> = {}): ArchiveTurn => ({
  turn_id: uuid(1000 + seq),
  session_id: uuid(200),
  incarnation_seq: 1,
  turn_seq: seq,
  role: "assistant",
  model: null,
  tool_name: null,
  files_touched: [],
  content_text: `turn ${String(seq)}`,
  is_quarantined: false,
  is_imported_seed: false,
  occurred_at: AT,
  ...overrides,
});

export const sessions = (overrides: Partial<Wire<"portal-archive-sessions-view">> = {}): Wire<"portal-archive-sessions-view"> =>
  contract("portal-archive-sessions-view", {
    mode: "browse",
    query: "",
    projects: [PROJECT],
    members: [],
    sessions: [],
    turn_hits: [],
    has_more: false,
    next_cursor: null,
    turns_has_more: false,
    turns_next_cursor: null,
    ...overrides,
  });

export const sessionTurns = (
  turns: ArchiveTurn[],
  overrides: Partial<Wire<"portal-session-turns-view">> = {},
): Wire<"portal-session-turns-view"> =>
  contract("portal-session-turns-view", {
    session: archiveSession({ turn_count: turns.length }),
    turns,
    has_older: false,
    has_newer: false,
    window_start_seq: turns[0]?.turn_seq ?? null,
    window_end_seq: turns.at(-1)?.turn_seq ?? null,
    ...overrides,
  });

export type MemoryNote = Item<"portal-memory-notes-view", "notes">;
export type MemoryRevision = MemoryNote["revisions"][number];

export const memoryRevision = (overrides: Partial<MemoryRevision> = {}): MemoryRevision => ({
  revision_id: uuid(300),
  revision: 1,
  title: "Worktree identity",
  summary_line: "Identify worktrees by inode",
  body_markdown: "Use `st_dev` and `st_ino`.",
  authored_by_kind: "user",
  human_verified: true,
  disposition: "approved",
  inserted_at: AT,
  citations: [],
  ...overrides,
});

export function memoryNote(overrides: Partial<MemoryNote> = {}): MemoryNote {
  const current = overrides.current_revision === undefined ? memoryRevision() : overrides.current_revision;
  return {
    note_id: uuid(301),
    project_id: PROJECT.id,
    slug: "worktree-identity",
    category: "architecture_decision",
    state: "active",
    lock_version: 1,
    pinned: false,
    pinned_by_user_id: null,
    superseded_by_note_id: null,
    updated_at: AT,
    revision_count: 1,
    current_revision: current,
    pending_proposals: [],
    revisions: current === null ? [] : [current],
    ...overrides,
  };
}

export const memoryNotes = (notes: MemoryNote[] = []): Wire<"portal-memory-notes-view"> =>
  contract("portal-memory-notes-view", { notes, has_more: false, next_cursor: null });

export type FleetInstance = Item<"portal-fleet-view", "instances">;

export const fleetInstance = (overrides: Partial<FleetInstance> = {}): FleetInstance => ({
  instance_id: uuid(400),
  owner_user_id: USER.id,
  member_name: USER.display_name,
  instance_kind: "member",
  hostname: "devbox",
  os: "linux",
  arch: "amd64",
  status: "active",
  online: true,
  presence_state: "online",
  bundle_revision_id: null,
  bundle_revision: null,
  manifest_sha256: null,
  drift_count: 0,
  drift: {},
  provenance: [],
  harnesses: [],
  reported_at: AT,
  ...overrides,
});

export const fleet = (overrides: Partial<Wire<"portal-fleet-view">> = {}): Wire<"portal-fleet-view"> =>
  contract("portal-fleet-view", {
    team_id: uuid(401),
    instances: [],
    merge_proposals: [],
    pending_approvals: [],
    revisions: [],
    current_bundle: null,
    ...overrides,
  });

export const workroomOverview = (
  overrides: Partial<Wire<"portal-workroom-overview-view">> = {},
): Wire<"portal-workroom-overview-view"> =>
  contract("portal-workroom-overview-view", {
    workroom_id: WORKROOM_ID,
    task_id: TASK_ID,
    project_id: PROJECT.id,
    project_slug: PROJECT.slug,
    reference: "SYM-1",
    title: "Enforce the worktree writer lock",
    state: "in_progress",
    execution_mode: "interactive",
    mode_generation: 1,
    driver_user_id: USER.id,
    driver_name: USER.display_name,
    driver_revision: 1,
    state_version: 1,
    allowed_actions: allowedActions(),
    host_instance_id: null,
    host_hostname: null,
    worktree_id: null,
    worktree_path: null,
    default_agent_profile: "codex",
    relay_transfers: [],
    teammates: [],
    owned_instances: [],
    gdd_stage_subject_oid: null,
    active_runs: [],
    pending_approvals: [],
    ...overrides,
  });
