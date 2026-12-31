import type * as v from "valibot";
import type { ProtocolComponents } from "@symmetry/contracts/browser";
import { requestJson, type ApiError, type ApiResult } from "./api.ts";
import {
  BindWorktreeReceipt,
  BoardResponse,
  HarnessApprovals,
  MemoryRevisionReceipt,
  MemorySupersedeReceipt,
  MergeProposalAck,
  RelayConsentReceipt,
  CreatedTaskResponse,
  FleetResponse,
  InboxResponse,
  MemoryNoteRevisionsResponse,
  MemoryNotesResponse,
  MemoryPinReceipt,
  QuarantineReceipt,
  RelayInviteReceipt,
  SessionsResponse,
  SessionTurnsResponse,
  TaskStateReceipt,
  WorkroomOverview,
  type TaskState,
} from "./contract.ts";

function optSignal(signal?: AbortSignal): { readonly signal?: AbortSignal } {
  return signal === undefined ? {} : { signal };
}

function buildUrl(path: string, params: object): string {
  const query = new URLSearchParams();
  for (const [key, value] of Object.entries(params)) {
    if (value !== undefined && value !== null && value !== "") query.set(key, String(value));
  }
  const suffix = query.toString();
  return suffix === "" ? path : `${path}?${suffix}`;
}

export function extractErrorCode(error: ApiError): string | null {
  if (error.kind !== "http") return null;
  if (typeof error.body === "object" && error.body !== null && "error" in error.body) {
    const code = (error.body as Record<string, unknown>)["error"];
    if (typeof code === "string" && code !== "") return code;
  }
  return null;
}

export function formatApiError(error: ApiError, context: string): string {
  if (error.kind === "http") {
    const code = extractErrorCode(error);
    if (code === "group_revalidation_required" || error.status === 401) {
      return `${context}: session or group verification expired — sign in again.`;
    }
    if (code === "version_conflict" || code === "disposition_conflict" || error.status === 409) {
      return `${context}: stale version (${code ?? "conflict"}) — refresh and retry.`;
    }
    if (code === "search_timeout" || error.status === 504) {
      return `${context}: full-text search timed out — narrow filters or query terms.`;
    }
    return code === null ? `${context} (HTTP ${String(error.status)}).` : `${context}: ${code} (HTTP ${String(error.status)}).`;
  }
  if (error.kind === "wire") return `${context}: invalid server response (${error.error.code}).`;
  if (error.kind === "too_large") return `${context}: response exceeded size budget.`;
  return "Control is unreachable.";
}

export function fetchInbox(signal?: AbortSignal): Promise<ApiResult<InboxResponse>> {
  return requestJson(InboxResponse, "/portal/api/inbox", optSignal(signal));
}

export interface BoardFilters {
  readonly project_id?: string;
  readonly state?: string;
  readonly mode?: string;
  readonly q?: string;
  readonly cursor?: string;
  readonly limit?: number;
}

export function fetchBoard(filters: BoardFilters = {}, signal?: AbortSignal): Promise<ApiResult<BoardResponse>> {
  return requestJson(BoardResponse, buildUrl("/portal/api/board", filters), optSignal(signal));
}

/** The compile-time generated OpenAPI 3.1 request model; never a hand-maintained duplicate. */
export type CreateTaskPayload = ProtocolComponents["schemas"]["CreateTaskRequest"];

export function createTask(payload: CreateTaskPayload): Promise<ApiResult<v.InferOutput<typeof CreatedTaskResponse>>> {
  return requestJson(CreatedTaskResponse, "/portal/api/tasks", { method: "POST", body: payload });
}

export function updateTaskState(
  taskId: string,
  state: TaskState,
  expectedLockVersion?: number,
): Promise<ApiResult<TaskStateReceipt>> {
  return requestJson(TaskStateReceipt, `/portal/api/tasks/${encodeURIComponent(taskId)}/state`, {
    method: "PUT",
    body: {
      state,
      ...(expectedLockVersion === undefined ? {} : { expected_lock_version: expectedLockVersion }),
    },
  });
}

export function fetchWorkroomOverview(workroomId: string, signal?: AbortSignal): Promise<ApiResult<WorkroomOverview>> {
  return requestJson(WorkroomOverview, `/portal/api/workrooms/${encodeURIComponent(workroomId)}/overview`, optSignal(signal));
}

export type BindWorktreePayload = ProtocolComponents["schemas"]["BindWorktreeRequest"];

export function bindTaskWorktree(taskId: string, payload: BindWorktreePayload): Promise<ApiResult<v.InferOutput<typeof BindWorktreeReceipt>>> {
  return requestJson(BindWorktreeReceipt, `/api/v2/tasks/${encodeURIComponent(taskId)}/bind`, {
    method: "POST",
    body: payload,
  });
}

export function sendRelayInvite(
  workroomId: string,
  payload: { readonly target_user_id: string; readonly note?: string; readonly client_command_id: string },
): Promise<ApiResult<v.InferOutput<typeof RelayInviteReceipt>>> {
  return requestJson(RelayInviteReceipt, `/portal/api/workrooms/${encodeURIComponent(workroomId)}/relay-invite`, {
    method: "POST",
    body: payload,
  });
}

export function consentRelayTransfer(
  transferId: string,
  payload: { readonly candidate_oid: string; readonly file_manifest_sha256: string; readonly target_instance_id: string },
): Promise<ApiResult<v.InferOutput<typeof RelayConsentReceipt>>> {
  return requestJson(RelayConsentReceipt, `/api/v2/relay-transfers/${encodeURIComponent(transferId)}/consent`, {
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
  readonly cursor?: string;
  readonly turns_cursor?: string;
  readonly scope?: "both" | "sessions" | "turns";
  readonly limit?: number;
}

export function fetchSessions(filters: SessionFilters = {}, signal?: AbortSignal): Promise<ApiResult<SessionsResponse>> {
  return requestJson(SessionsResponse, buildUrl("/portal/api/archive/sessions", filters), optSignal(signal));
}

export interface SessionTurnsParams {
  readonly incarnation?: number;
  readonly around_turn?: number;
  readonly after_turn?: number;
  readonly before_turn?: number;
}

export function fetchSessionTurns(
  sessionId: string,
  params: SessionTurnsParams = {},
  signal?: AbortSignal,
): Promise<ApiResult<SessionTurnsResponse>> {
  return requestJson(
    SessionTurnsResponse,
    buildUrl(`/portal/api/archive/sessions/${encodeURIComponent(sessionId)}/turns`, params),
    optSignal(signal),
  );
}

/** Sends the `turn_ids` variant of the TypeSpec `ArchiveQuarantineRequest` (Draft 2020-12). */
export function quarantineTurns(payload: {
  readonly turn_ids: readonly string[];
  readonly project_id?: string;
  readonly reason: string;
}): Promise<ApiResult<QuarantineReceipt>> {
  return requestJson(QuarantineReceipt, "/api/v2/archive/quarantine", {
    method: "POST",
    body: {
      schema_version: "symmetry.v2.archive_quarantine_request",
      turn_ids: payload.turn_ids,
      ...(payload.project_id === undefined ? {} : { project_id: payload.project_id }),
      reason: payload.reason,
    },
  });
}

export function fetchMemoryNotes(
  params: { readonly cursor?: string; readonly project_id?: string } = {},
  signal?: AbortSignal,
): Promise<ApiResult<MemoryNotesResponse>> {
  return requestJson(MemoryNotesResponse, buildUrl("/portal/api/archive/memory-notes", params), optSignal(signal));
}

export function fetchMemoryNoteRevisions(
  noteId: string,
  params: { readonly cursor?: string; readonly limit?: number } = {},
  signal?: AbortSignal,
): Promise<ApiResult<v.InferOutput<typeof MemoryNoteRevisionsResponse>>> {
  return requestJson(
    MemoryNoteRevisionsResponse,
    buildUrl(`/portal/api/archive/memory-notes/${encodeURIComponent(noteId)}/revisions`, params),
    optSignal(signal),
  );
}

export function toggleMemoryPin(
  noteId: string,
  pinned: boolean,
  expectedLockVersion?: number,
): Promise<ApiResult<v.InferOutput<typeof MemoryPinReceipt>>> {
  return requestJson(MemoryPinReceipt, `/portal/api/archive/memory-notes/${encodeURIComponent(noteId)}/pin`, {
    method: "POST",
    body: {
      pinned,
      ...(expectedLockVersion === undefined ? {} : { expected_lock_version: expectedLockVersion }),
    },
  });
}

export function approveMemoryRevision(
  revisionId: string,
  cas: { readonly expected_lock_version?: number; readonly expected_disposition?: string } = {},
): Promise<ApiResult<v.InferOutput<typeof MemoryRevisionReceipt>>> {
  return requestJson(MemoryRevisionReceipt, `/api/v2/archive/memory-revisions/${encodeURIComponent(revisionId)}/approve`, {
    method: "POST",
    body: cas,
  });
}

export function rejectMemoryRevision(
  revisionId: string,
  cas: { readonly expected_lock_version?: number; readonly expected_disposition?: string } = {},
): Promise<ApiResult<v.InferOutput<typeof MemoryRevisionReceipt>>> {
  return requestJson(MemoryRevisionReceipt, `/api/v2/archive/memory-revisions/${encodeURIComponent(revisionId)}/reject`, {
    method: "POST",
    body: cas,
  });
}

export function editMemoryNote(
  noteId: string,
  payload: {
    readonly title: string;
    readonly summary_line: string;
    readonly body_markdown: string;
    readonly base_revision_id?: string;
    readonly expected_lock_version?: number;
  },
): Promise<ApiResult<v.InferOutput<typeof MemoryRevisionReceipt>>> {
  return requestJson(MemoryRevisionReceipt, `/api/v2/archive/memory-notes/${encodeURIComponent(noteId)}/edit`, { method: "POST", body: payload });
}

export function supersedeMemoryNote(
  noteId: string,
  byNoteId: string,
  expectedLockVersion?: number,
): Promise<ApiResult<v.InferOutput<typeof MemorySupersedeReceipt>>> {
  return requestJson(MemorySupersedeReceipt, `/api/v2/archive/memory-notes/${encodeURIComponent(noteId)}/supersede`, {
    method: "POST",
    body: {
      by_note_id: byNoteId,
      ...(expectedLockVersion === undefined ? {} : { expected_lock_version: expectedLockVersion }),
    },
  });
}

export function fetchFleet(signal?: AbortSignal): Promise<ApiResult<FleetResponse>> {
  return requestJson(FleetResponse, "/portal/api/fleet", optSignal(signal));
}

/** Sends the TypeSpec `HarnessApproval` payload (Draft 2020-12). */
export function approveHarnessArtifact(
  instanceId: string,
  payload: { readonly artifact_id: string; readonly content_sha256: string; readonly executable_change_acknowledged: true },
): Promise<ApiResult<v.InferOutput<typeof HarnessApprovals>>> {
  return requestJson(HarnessApprovals, `/api/v2/instances/${encodeURIComponent(instanceId)}/harness/approvals`, {
    method: "POST",
    body: {
      schema_version: "symmetry.v2.harness_approval",
      artifact_id: payload.artifact_id,
      content_sha256: payload.content_sha256,
      executable_change_acknowledged: payload.executable_change_acknowledged,
    },
  });
}

export function consentMergeProposal(
  proposalId: string,
  payload: { readonly instance_id: string; readonly proposal_sha256: string; readonly consent: true },
): Promise<ApiResult<v.InferOutput<typeof MergeProposalAck>>> {
  return requestJson(MergeProposalAck, `/api/v2/harness/merge-proposals/${encodeURIComponent(proposalId)}/consent`, {
    method: "POST",
    body: { schema_version: "symmetry.v2.harness_proposal_consent", ...payload },
  });
}
