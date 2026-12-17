import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Portal;

@route("/portal/api/inbox")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op portalInbox(...ProtocolHeaders): PortalInboxView;

@route("/portal/api/board")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op portalBoard(
  ...ProtocolHeaders,
  @query project_id?: Uuid,
  @query state?: "open" | "in_progress" | "in_review" | "blocked" | "done" | "archived",
  @query mode?: ExecutionMode,
  @query q?: string,
  @query cursor?: int64,
  @query limit?: int64,
): PortalBoardView;

@route("/portal/api/workrooms/{workroom_id}/overview")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op workroomOverview(...ProtocolHeaders, @path workroom_id: Uuid): PortalWorkroomOverviewView;

@route("/portal/api/archive/sessions")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op portalArchiveSessions(
  ...ProtocolHeaders,
  @query query?: string,
  @query project_id?: Uuid,
  @query author?: Uuid,
  @query harness?: HarnessKind,
  @query outcome?: "active" | "succeeded" | "failed" | "aborted" | "unknown",
  @query branch?: string,
  @query cursor?: int64,
  @query turns_cursor?: int64,
  @query scope?: "both" | "sessions" | "turns",
  @query limit?: int64,
): PortalArchiveSessionsView;

@route("/portal/api/archive/sessions/{session_id}/turns")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op portalSessionTurns(
  ...ProtocolHeaders,
  @path session_id: Uuid,
  @query incarnation?: int64,
  @query around_turn?: int64,
  @query after_turn?: int64,
  @query before_turn?: int64,
  @query cursor?: int64,
  @query limit?: int64,
): PortalSessionTurnsView;

@route("/portal/api/archive/memory-notes")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op portalMemoryNotes(
  ...ProtocolHeaders,
  @query project_id?: Uuid,
  @query cursor?: int64,
  @query limit?: int64,
): PortalMemoryNotesView;

@route("/portal/api/archive/memory-notes/{note_id}/revisions")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op portalMemoryNoteRevisions(
  ...ProtocolHeaders,
  @path note_id: Uuid,
  @query cursor?: int64,
  @query limit?: int64,
): PortalMemoryNoteRevisionsView;

@route("/portal/api/archive/memory-notes/{note_id}/pin")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op portalPinMemoryNote(
  ...ProtocolHeaders,
  @path note_id: Uuid,
  @body body: PinMemoryNoteRequest,
): PortalMemoryPinView;

@route("/portal/api/fleet")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op portalFleet(...ProtocolHeaders): PortalFleetView;

@route("/portal/api/workrooms/{workroom_id}/relay-invite")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "client_command_id")
@extension("x-body-cap-bytes", 1048576)
op relayInvite(
  ...ProtocolHeaders,
  @path workroom_id: Uuid,
  @body body: RelayInviteRequest,
): PortalRelayInviteReceipt;
