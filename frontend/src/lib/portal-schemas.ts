import * as v from "valibot";
import { ExecutionMode } from "./wire-schemas.ts";

const Str = v.string();
const OptStr = v.optional(v.nullable(Str));
const Num = v.number();
const Bool = v.boolean();

// --- Inbox -------------------------------------------------------------------

export const InboxItem = v.object({
  id: Str,
  kind: Str,
  title: Str,
  detail: Str,
  href: Str,
  workroom_id: v.nullable(Str),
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
  harness: v.picklist(["CX", "CC", "OMP"]),
  execution_mode: ExecutionMode,
  room_seq: Num,
  state: v.picklist(["streaming", "idle", "attention"]),
  updated_at: v.nullable(Str),
});
export type ActiveWorkroomSummary = v.InferOutput<typeof ActiveWorkroomSummary>;

export const BoardResponse = v.object({
  projects: v.array(ProjectSummary),
  tasks: v.array(BoardTask),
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
  default_agent_profile: Str,
  relay_transfers: v.array(RelayTransferPreview),
  teammates: v.array(Teammate),
});
export type WorkroomOverview = v.InferOutput<typeof WorkroomOverview>;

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

export const SessionsResponse = v.object({
  mode: v.picklist(["browse", "search"]),
  query: Str,
  sessions: v.array(ArchivedSession),
  turn_hits: v.array(SearchTurnHit),
  has_more: Bool,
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
  pinned: Bool,
  pinned_by_user_id: OptStr,
  superseded_by_note_id: OptStr,
  updated_at: OptStr,
  current_revision: v.nullable(MemoryRevision),
  pending_proposals: v.array(MemoryRevision),
  revisions: v.array(MemoryRevision),
});
export type MemoryNote = v.InferOutput<typeof MemoryNote>;

export const MemoryNotesResponse = v.object({
  notes: v.array(MemoryNote),
});
export type MemoryNotesResponse = v.InferOutput<typeof MemoryNotesResponse>;

// --- Instances & Unified Harness Fleet ---------------------------------------

export const CliCapability = v.object({
  kind: Str,
  version: OptStr,
  installed: v.optional(Bool),
  transport: OptStr,
  steer_mode: OptStr,
  readonly_mode: v.optional(Bool),
  approval_bridge: v.optional(Bool),
  ccc_switch: v.optional(Bool),
  worktree_lock: v.optional(Bool),
});
export type CliCapability = v.InferOutput<typeof CliCapability>;

export const DriftProvenanceEntry = v.object({
  artifact_id: v.optional(Str),
  target_path: v.optional(Str),
  status: v.optional(Str),
  owner: v.optional(Str),
  content_sha256: OptStr,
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
  instances: v.array(FleetInstance),
  revisions: v.array(BundleRevision),
  current_bundle: v.nullable(BundleRevision),
  pending_approvals: v.array(BundleArtifact),
  merge_proposals: v.array(MergeProposal),
});
export type FleetResponse = v.InferOutput<typeof FleetResponse>;
