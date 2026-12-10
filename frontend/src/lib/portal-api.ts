import * as v from "valibot";
import { requestJson, type ApiResult } from "./api.ts";
import {
  BoardResponse,
  CreatedTaskResponse,
  FleetResponse,
  InboxResponse,
  MemoryNotesResponse,
  SessionsResponse,
  SessionTurnsResponse,
  WorkroomOverview,
  type TaskState,
} from "./portal-schemas.ts";

const OkRecord = v.record(v.string(), v.unknown());

export function fetchInbox(signal?: AbortSignal): Promise<ApiResult<InboxResponse>> {
  return requestJson(InboxResponse, "/portal/api/inbox", signal === undefined ? {} : { signal });
}

export interface BoardFilters {
  readonly project_id?: string;
  readonly state?: string;
  readonly mode?: string;
  readonly q?: string;
}

export function fetchBoard(filters: BoardFilters = {}, signal?: AbortSignal): Promise<ApiResult<BoardResponse>> {
  const query = new URLSearchParams();
  if (filters.project_id) query.set("project_id", filters.project_id);
  if (filters.state) query.set("state", filters.state);
  if (filters.mode) query.set("mode", filters.mode);
  if (filters.q) query.set("q", filters.q);
  const qs = query.toString();
  const url = qs === "" ? "/portal/api/board" : `/portal/api/board?${qs}`;
  return requestJson(BoardResponse, url, signal === undefined ? {} : { signal });
}

export function createTask(payload: {
  readonly title: string;
  readonly project_id?: string;
  readonly default_agent_profile?: string;
  readonly contract?: string;
}): Promise<ApiResult<CreatedTaskResponse>> {
  return requestJson(CreatedTaskResponse, "/portal/api/tasks", { method: "POST", body: payload });
}

export function updateTaskState(taskId: string, state: TaskState): Promise<ApiResult<Record<string, unknown>>> {
  return requestJson(OkRecord, `/portal/api/tasks/${encodeURIComponent(taskId)}/state`, { method: "PUT", body: { state } });
}

export function fetchWorkroomOverview(workroomId: string, signal?: AbortSignal): Promise<ApiResult<WorkroomOverview>> {
  return requestJson(
    WorkroomOverview,
    `/portal/api/workrooms/${encodeURIComponent(workroomId)}/overview`,
    signal === undefined ? {} : { signal },
  );
}

export function consentRelayTransfer(
  transferId: string,
  payload: { readonly candidate_oid: string; readonly file_manifest_sha256: string; readonly target_instance_id: string },
): Promise<ApiResult<Record<string, unknown>>> {
  return requestJson(OkRecord, `/api/v2/relay-transfers/${encodeURIComponent(transferId)}/consent`, {
    method: "POST",
    body: payload,
  });
}

export interface SessionFilters {
  readonly query?: string;
  readonly project_id?: string;
  readonly author?: string;
  readonly harness?: string;
  readonly branch?: string;
  readonly outcome?: string;
}

export function fetchSessions(filters: SessionFilters = {}, signal?: AbortSignal): Promise<ApiResult<SessionsResponse>> {
  const query = new URLSearchParams();
  if (filters.query) query.set("query", filters.query);
  if (filters.project_id) query.set("project_id", filters.project_id);
  if (filters.author) query.set("author", filters.author);
  if (filters.harness) query.set("harness", filters.harness);
  if (filters.branch) query.set("branch", filters.branch);
  if (filters.outcome) query.set("outcome", filters.outcome);
  const qs = query.toString();
  const url = qs === "" ? "/portal/api/archive/sessions" : `/portal/api/archive/sessions?${qs}`;
  return requestJson(SessionsResponse, url, signal === undefined ? {} : { signal });
}

export function fetchSessionTurns(sessionId: string, incarnation?: number, signal?: AbortSignal): Promise<ApiResult<SessionTurnsResponse>> {
  const qs = incarnation !== undefined ? `?incarnation=${String(incarnation)}` : "";
  return requestJson(
    SessionTurnsResponse,
    `/portal/api/archive/sessions/${encodeURIComponent(sessionId)}/turns${qs}`,
    signal === undefined ? {} : { signal },
  );
}

export function quarantineTurn(payload: {
  readonly turn_id?: string;
  readonly session_id?: string;
  readonly incarnation_seq?: number;
  readonly turn_seq?: number;
  readonly reason: string;
}): Promise<ApiResult<Record<string, unknown>>> {
  return requestJson(OkRecord, "/api/v2/archive/quarantine", {
    method: "POST",
    body: { schema_version: "symmetry.v2.archive_quarantine_request", ...payload },
  });
}

export function fetchMemoryNotes(signal?: AbortSignal): Promise<ApiResult<MemoryNotesResponse>> {
  return requestJson(MemoryNotesResponse, "/portal/api/archive/memory-notes", signal === undefined ? {} : { signal });
}

export function toggleMemoryPin(noteId: string, pinned: boolean): Promise<ApiResult<Record<string, unknown>>> {
  return requestJson(OkRecord, `/portal/api/archive/memory-notes/${encodeURIComponent(noteId)}/pin`, {
    method: "POST",
    body: { pinned },
  });
}

export function approveMemoryRevision(revisionId: string): Promise<ApiResult<Record<string, unknown>>> {
  return requestJson(OkRecord, `/api/v2/archive/memory-revisions/${encodeURIComponent(revisionId)}/approve`, { method: "POST", body: {} });
}

export function rejectMemoryRevision(revisionId: string): Promise<ApiResult<Record<string, unknown>>> {
  return requestJson(OkRecord, `/api/v2/archive/memory-revisions/${encodeURIComponent(revisionId)}/reject`, { method: "POST", body: {} });
}

export function editMemoryNote(
  noteId: string,
  payload: { readonly title: string; readonly summary_line: string; readonly body_markdown: string },
): Promise<ApiResult<Record<string, unknown>>> {
  return requestJson(OkRecord, `/api/v2/archive/memory-notes/${encodeURIComponent(noteId)}/edit`, { method: "POST", body: payload });
}

export function supersedeMemoryNote(noteId: string, byNoteId: string): Promise<ApiResult<Record<string, unknown>>> {
  return requestJson(OkRecord, `/api/v2/archive/memory-notes/${encodeURIComponent(noteId)}/supersede`, {
    method: "POST",
    body: { by_note_id: byNoteId },
  });
}

export function fetchFleet(signal?: AbortSignal): Promise<ApiResult<FleetResponse>> {
  return requestJson(FleetResponse, "/portal/api/fleet", signal === undefined ? {} : { signal });
}

export function approveHarnessArtifact(
  instanceId: string,
  payload: { readonly artifact_id: string; readonly content_sha256: string; readonly acknowledge_executable_change: true },
): Promise<ApiResult<Record<string, unknown>>> {
  return requestJson(OkRecord, `/api/v2/instances/${encodeURIComponent(instanceId)}/harness/approvals`, {
    method: "POST",
    body: { schema_version: "symmetry.v2.harness_approval", ...payload },
  });
}

export function consentMergeProposal(
  proposalId: string,
  payload: { readonly instance_id: string; readonly proposal_sha256: string; readonly consent: true },
): Promise<ApiResult<Record<string, unknown>>> {
  return requestJson(OkRecord, `/api/v2/harness/merge-proposals/${encodeURIComponent(proposalId)}/consent`, {
    method: "POST",
    body: { schema_version: "symmetry.v2.harness_proposal_consent", ...payload },
  });
}
