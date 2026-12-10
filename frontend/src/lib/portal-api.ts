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

function optSignal(signal?: AbortSignal): { readonly signal?: AbortSignal } {
  return signal === undefined ? {} : { signal };
}

function buildUrl(path: string, params: object): string {
  const query = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) {
    if ((typeof value === "string" && value !== "") || typeof value === "number") query.set(key, String(value));
  }
  const qs = query.toString();
  return qs === "" ? path : `${path}?${qs}`;
}

export function formatApiError(error: { readonly kind: string; readonly status?: number }, context: string): string {
  return error.kind === "http" ? `${context} (HTTP ${String(error.status ?? 0)}).` : "Control is unreachable.";
}

export function fetchInbox(signal?: AbortSignal): Promise<ApiResult<InboxResponse>> {
  return requestJson(InboxResponse, "/portal/api/inbox", optSignal(signal));
}

export interface BoardFilters {
  readonly project_id?: string;
  readonly state?: string;
  readonly mode?: string;
  readonly q?: string;
}

export function fetchBoard(filters: BoardFilters = {}, signal?: AbortSignal): Promise<ApiResult<BoardResponse>> {
  return requestJson(BoardResponse, buildUrl("/portal/api/board", filters), optSignal(signal));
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
  return requestJson(WorkroomOverview, `/portal/api/workrooms/${encodeURIComponent(workroomId)}/overview`, optSignal(signal));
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
  return requestJson(SessionsResponse, buildUrl("/portal/api/archive/sessions", filters), optSignal(signal));
}

export function fetchSessionTurns(sessionId: string, incarnation?: number, signal?: AbortSignal): Promise<ApiResult<SessionTurnsResponse>> {
  return requestJson(
    SessionTurnsResponse,
    buildUrl(`/portal/api/archive/sessions/${encodeURIComponent(sessionId)}/turns`, { incarnation }),
    optSignal(signal),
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
  return requestJson(MemoryNotesResponse, "/portal/api/archive/memory-notes", optSignal(signal));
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
  return requestJson(FleetResponse, "/portal/api/fleet", optSignal(signal));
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
