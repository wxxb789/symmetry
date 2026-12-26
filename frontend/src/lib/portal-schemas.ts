import * as v from "valibot";
import { portalPath } from "./portal-path.ts";
import { ActiveRunProjection, ExecutionMode, PendingApprovalProjection } from "./wire-schemas.ts";

const Str = v.string();
const OptStr = v.optional(v.nullable(Str));
const Num = v.number();
const Bool = v.boolean();

/** Safe same-origin `/portal/...` link validator (P3-17). */
const SafePortalHref = v.pipe(
  Str,
  v.check((input) => {
    if (typeof window === "undefined") return input.startsWith("/portal/") && !input.includes("..") && !input.includes("\\");
    return portalPath(input) !== null;
  }, "href must be a same-origin /portal/ path"),
);

// --- Inbox -------------------------------------------------------------------

export const InboxItem = v.object({
  id: Str,
  kind: Str,
  title: Str,
  detail: Str,
  href: SafePortalHref,
  workroom_id: v.nullable(Str),
  approval_id: v.optional(v.nullable(Str)),
  run_id: v.optional(v.nullable(Str)),
  turn_id: v.optional(v.nullable(Str)),
  can_act: v.optional(Bool),
  severity: v.picklist(["attention", "info"]),
  occurred_at: v.nullable(Str),
});
export type InboxItem = v.InferOutput<typeof InboxItem>;

export const InboxResponse = v.object({
  items: v.array(InboxItem),
  counts: v.object({
    total: Num,
    approvals: Num,
    attention: Num,
    relays: Num,
    conflicts: Num,
    threads: Num,
  }),
  user_id: Str,
});
export type InboxResponse = v.InferOutput<typeof InboxResponse>;

// --- Projects & Tasks Board --------------------------------------------------

export const ProjectSummary = v.object({ id: Str, name: Str, slug: Str });
export type ProjectSummary = v.InferOutput<typeof ProjectSummary>;

export const TaskState = v.picklist(["open", "in_progress", "in_review", "blocked", "done", "archived"]);
export type TaskState = v.InferOutput<typeof TaskState>;

export const BoardTask = v.object({
  id: Str,
  reference: Str,
  number: Num,
  project_id: Str,
  project_slug: v.nullable(Str),
  project_name: v.nullable(Str),
  title: Str,
  state: TaskState,
  lock_version: v.optional(Num),
  execution_mode: ExecutionMode,
  mode_generation: Num,
  driver_user_id: v.nullable(Str),
  driver_name: v.nullable(Str),
  driver_revision: Num,
  host_instance_id: v.nullable(Str),
  workroom_id: v.nullable(Str),
  default_agent_profile: Str,
  room_seq: Num,
  updated_at: v.nullable(Str),
  inserted_at: v.nullable(Str),
});
export type BoardTask = v.InferOutput<typeof BoardTask>;

export const ActiveWorkroomSummary = v.object({
  id: Str,
  task_id: v.nullable(Str),
  reference: Str,
  title: Str,
  harness: v.picklist(["CX", "CC", "CP", "OMP"]),
  execution_mode: ExecutionMode,
  room_seq: Num,
  state: v.picklist(["streaming", "idle", "attention"]),
  updated_at: v.nullable(Str),
});
export type ActiveWorkroomSummary = v.InferOutput<typeof ActiveWorkroomSummary>;

export const BoardResponse = v.object({
  projects: v.array(ProjectSummary),
  tasks: v.array(BoardTask),
  has_more: v.optional(Bool),
  next_cursor: OptStr,
  workrooms: v.array(ActiveWorkroomSummary),
});
export type BoardResponse = v.InferOutput<typeof BoardResponse>;

export const CreatedTaskResponse = v.object({
  id: Str,
  workroom_id: Str,
  project_id: Str,
  project_slug: Str,
  reference: Str,
  number: Num,
  title: Str,
  state: TaskState,
  lock_version: v.optional(Num),
  execution_mode: ExecutionMode,
  driver_user_id: Str,
  driver_revision: Num,
  default_agent_profile: Str,
});
export type CreatedTaskResponse = v.InferOutput<typeof CreatedTaskResponse>;

// --- Workroom Overview & Relay -----------------------------------------------

export const RelayTransferPreview = v.object({
  transfer_id: Str,
  candidate_oid: Str,
  file_manifest_sha256: Str,
  manifest: v.record(Str, v.unknown()),
  excluded_paths: v.array(Str),
  target_instance_id: Str,
  target_hostname: OptStr,
  target_owner_user_id: OptStr,
  target_owner_name: OptStr,
  state: Str,
  expires_at: v.nullable(Str),
});
export type RelayTransferPreview = v.InferOutput<typeof RelayTransferPreview>;

export const Teammate = v.object({
  id: Str,
  display_name: Str,
  email: v.nullable(Str),
});
export type Teammate = v.InferOutput<typeof Teammate>;

export const RegisteredWorktree = v.object({
  worktree_id: Str,
  local_worktree_id: Str,
  display_path: OptStr,
  reported_at: OptStr,
});
export type RegisteredWorktree = v.InferOutput<typeof RegisteredWorktree>;

export const OwnedInstanceSummary = v.object({
  instance_id: Str,
  hostname: Str,
  os: Str,
  arch: Str,
  worktrees: v.optional(v.array(RegisteredWorktree), []),
});
export type OwnedInstanceSummary = v.InferOutput<typeof OwnedInstanceSummary>;

export const BindWorktreeReceipt = v.object({
  task_id: Str,
  host_instance_id: Str,
  worktree_id: Str,
  local_worktree_id: Str,
  driver_revision: Num,
  replayed: Bool,
});
export type BindWorktreeReceipt = v.InferOutput<typeof BindWorktreeReceipt>;

export const WorkroomOverview = v.object({
  workroom_id: Str,
  task_id: v.nullable(Str),
  project_id: Str,
  project_slug: v.nullable(Str),
  reference: Str,
  title: Str,
  state: Str,
  execution_mode: ExecutionMode,
  mode_generation: Num,
  driver_user_id: v.nullable(Str),
  driver_name: v.nullable(Str),
  driver_revision: Num,
  host_instance_id: v.nullable(Str),
  host_hostname: v.nullable(Str),
  worktree_id: v.optional(v.nullable(Str)),
  worktree_path: v.optional(v.nullable(Str)),
  default_agent_profile: Str,
  relay_transfers: v.array(RelayTransferPreview),
  teammates: v.array(Teammate),
  owned_instances: v.optional(v.array(OwnedInstanceSummary)),
  gdd_stage_subject_oid: OptStr,
  active_runs: v.optional(v.array(ActiveRunProjection)),
  pending_approvals: v.optional(v.array(PendingApprovalProjection)),
});
export type WorkroomOverview = v.InferOutput<typeof WorkroomOverview>;

export const RelayInviteReceipt = v.object({
  workroom_id: Str,
  event_seq: Num,
  invited_user_id: Str,
  invited_display_name: Str,
  state: Str,
  driver_transferred: Bool,
  replayed: v.optional(Bool),
});
export type RelayInviteReceipt = v.InferOutput<typeof RelayInviteReceipt>;

// --- Session Explorer & Team Dreaming Memory ---------------------------------

export const ArchivedSession = v.object({
  session_id: Str,
  native_session_id: Str,
  title: OptStr,
  harness_kind: Str,
  harness_version: OptStr,
  origin: OptStr,
  origin_kind: OptStr,
  git_branch: OptStr,
  head_oid: OptStr,
  outcome: OptStr,
  project_id: Str,
  project_slug: OptStr,
  user_id: Str,
  member_name: OptStr,
  turn_count: Num,
  incarnation_seq: v.optional(Num),
  started_at: OptStr,
  last_activity_at: OptStr,
  matching_turns: v.optional(Num),
  files_touched: v.optional(v.array(Str)),
});
export type ArchivedSession = v.InferOutput<typeof ArchivedSession>;

export const SearchTurnHit = v.object({
  turn_id: Str,
  session_id: Str,
  incarnation_seq: Num,
  turn_seq: Num,
  role: Str,
  harness_kind: OptStr,
  project_id: OptStr,
  user_id: OptStr,
  tool_name: OptStr,
  files_touched: v.optional(v.array(Str)),
  snippet: v.object({
    text: Str,
    match_spans: v.array(v.tuple([Num, Num])),
  }),
  occurred_at: OptStr,
});
export type SearchTurnHit = v.InferOutput<typeof SearchTurnHit>;

export const MemberSummary = v.object({ id: Str, display_name: Str });
export type MemberSummary = v.InferOutput<typeof MemberSummary>;

export const SessionsResponse = v.object({
  mode: v.picklist(["browse", "search"]),
  query: Str,
  sessions: v.array(ArchivedSession),
  turn_hits: v.array(SearchTurnHit),
  has_more: Bool,
  next_cursor: OptStr,
  turns_has_more: v.optional(Bool),
  turns_next_cursor: OptStr,
  projects: v.optional(v.array(ProjectSummary)),
  members: v.optional(v.array(MemberSummary)),
});
export type SessionsResponse = v.InferOutput<typeof SessionsResponse>;

export const ArchivedTurn = v.object({
  turn_id: Str,
  session_id: Str,
  incarnation_seq: Num,
  turn_seq: Num,
  role: Str,
  model: OptStr,
  tool_name: OptStr,
  files_touched: v.array(Str),
  content_text: Str,
  is_quarantined: Bool,
  is_imported_seed: Bool,
  occurred_at: OptStr,
});
export type ArchivedTurn = v.InferOutput<typeof ArchivedTurn>;

export const SessionTurnsResponse = v.object({
  session: ArchivedSession,
  turns: v.array(ArchivedTurn),
  has_older: v.optional(Bool),
  has_newer: v.optional(Bool),
  window_start_seq: v.optional(v.nullable(Num)),
  window_end_seq: v.optional(v.nullable(Num)),
});
export type SessionTurnsResponse = v.InferOutput<typeof SessionTurnsResponse>;

export const MemoryCitation = v.object({
  turn_id: Str,
  session_id: Str,
  incarnation_seq: Num,
  turn_seq: Num,
  excerpt: Str,
});
export type MemoryCitation = v.InferOutput<typeof MemoryCitation>;

export const MemoryRevision = v.object({
  revision_id: Str,
  revision: Num,
  title: Str,
  summary_line: Str,
  body_markdown: Str,
  authored_by_kind: Str,
  human_verified: Bool,
  disposition: Str,
  inserted_at: OptStr,
  citations: v.array(MemoryCitation),
});
export type MemoryRevision = v.InferOutput<typeof MemoryRevision>;

export const MemoryNote = v.object({
  note_id: Str,
  project_id: Str,
  slug: Str,
  category: Str,
  state: Str,
  lock_version: v.optional(Num),
  pinned: Bool,
  pinned_by_user_id: OptStr,
  superseded_by_note_id: OptStr,
  updated_at: OptStr,
  revision_count: v.optional(Num),
  current_revision: v.nullable(MemoryRevision),
  pending_proposals: v.array(MemoryRevision),
  revisions: v.array(MemoryRevision),
});
export type MemoryNote = v.InferOutput<typeof MemoryNote>;

export const MemoryNotesResponse = v.object({
  notes: v.array(MemoryNote),
  has_more: v.optional(Bool),
  next_cursor: OptStr,
});
export type MemoryNotesResponse = v.InferOutput<typeof MemoryNotesResponse>;

export const MemoryNoteRevisionsResponse = v.object({
  note_id: Str,
  revisions: v.array(MemoryRevision),
  has_more: v.optional(Bool),
  next_cursor: OptStr,
});
export type MemoryNoteRevisionsResponse = v.InferOutput<typeof MemoryNoteRevisionsResponse>;

/** Control's authoritative quarantine receipt (`Quarantine.quarantine/2`, P1-04). */
export const QuarantineReceipt = v.object({
  quarantined_turns: v.optional(Num),
  turn_ids: v.optional(v.array(Str)),
  affected_sessions: v.optional(v.array(Str)),
  redacted_revisions: v.optional(v.array(Str)),
});
export type QuarantineReceipt = v.InferOutput<typeof QuarantineReceipt>;

// --- Instances & Unified Harness Fleet ---------------------------------------

export const CapabilityMatrix = v.object({
  start: v.optional(Bool),
  stream_events: v.optional(Bool),
  cancel: v.optional(Bool),
  steer_mode: OptStr,
  resume: v.optional(Bool),
  readonly_enforcement: OptStr,
  local_ccc_target: v.optional(Bool),
  approval_bridge: v.optional(Bool),
  usage_reporting: OptStr,
});
export type CapabilityMatrix = v.InferOutput<typeof CapabilityMatrix>;

export const VerifiedCapabilities = v.object({
  executable_resolved: v.optional(Bool),
  version_responded: v.optional(Bool),
  local_ccc_resolved: v.optional(Bool),
});
export type VerifiedCapabilities = v.InferOutput<typeof VerifiedCapabilities>;

export const CliCapability = v.object({
  kind: Str,
  executable: OptStr,
  version: OptStr,
  version_source: OptStr,
  installed: v.optional(Bool),
  transport: OptStr,
  capabilities: v.optional(CapabilityMatrix),
  declared_capabilities: v.optional(CapabilityMatrix),
  verified: v.optional(VerifiedCapabilities),
  limitations: v.optional(v.array(Str)),
  // Legacy flat fields tolerated for fixture compatibility without overriding nested authoritative probes.
  steer_mode: OptStr,
  readonly_mode: v.optional(Bool),
  approval_bridge: v.optional(Bool),
  ccc_switch: v.optional(Bool),
  worktree_lock: v.optional(Bool),
});
export type CliCapability = v.InferOutput<typeof CliCapability>;

export const DriftProvenanceEntry = v.object({
  artifact_id: v.optional(Str),
  kind: OptStr,
  scope: OptStr,
  target_path: v.optional(Str),
  bundle_revision_id: OptStr,
  status: v.optional(Str),
  owner: v.optional(Str),
  content_sha256: OptStr,
  received_at: OptStr,
  summary: OptStr,
  detail: OptStr,
});
export type DriftProvenanceEntry = v.InferOutput<typeof DriftProvenanceEntry>;

export const FleetInstance = v.object({
  instance_id: Str,
  owner_user_id: Str,
  member_name: Str,
  instance_kind: Str,
  hostname: Str,
  os: Str,
  arch: Str,
  status: Str,
  online: Bool,
  presence_state: v.optional(v.picklist(["online", "disconnected", "unknown"])),
  bundle_revision_id: v.nullable(Str),
  bundle_revision: v.nullable(Num),
  manifest_sha256: v.nullable(Str),
  drift_count: Num,
  drift: v.record(Str, v.array(v.unknown())),
  provenance: v.array(DriftProvenanceEntry),
  harnesses: v.array(CliCapability),
  reported_at: v.nullable(Str),
});
export type FleetInstance = v.InferOutput<typeof FleetInstance>;

export const BundleArtifact = v.object({
  id: Str,
  kind: Str,
  scope: Str,
  target_path: Str,
  content_sha256: Str,
  executable: Bool,
  approved: Bool,
  approval_state: v.optional(v.picklist(["approved", "pending", "not_required"])),
});
export type BundleArtifact = v.InferOutput<typeof BundleArtifact>;

export const BundleRevision = v.object({
  revision_id: Str,
  revision: Num,
  manifest_sha256: Str,
  git_commit_oid: Str,
  origin: Str,
  note: v.nullable(Str),
  executable_change: Bool,
  approved_by_name: v.nullable(Str),
  approved_at: v.nullable(Str),
  inserted_at: v.nullable(Str),
  artifacts: v.optional(v.array(BundleArtifact)),
});
export type BundleRevision = v.InferOutput<typeof BundleRevision>;

export const MergeProposal = v.object({
  proposal_id: Str,
  instance_id: Str,
  hostname: Str,
  owner_user_id: Str,
  artifact_id: Str,
  target_path: Str,
  state: Str,
  preview_sha256: Str,
  unified_diff: Str,
  base_content_sha256: Str,
  created_at: v.nullable(Str),
});
export type MergeProposal = v.InferOutput<typeof MergeProposal>;

export const FleetResponse = v.object({
  team_id: OptStr,
  instances: v.array(FleetInstance),
  revisions: v.array(BundleRevision),
  current_bundle: v.nullable(BundleRevision),
  pending_approvals: v.array(BundleArtifact),
  merge_proposals: v.array(MergeProposal),
});
export type FleetResponse = v.InferOutput<typeof FleetResponse>;
