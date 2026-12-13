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
op portalBoard(...ProtocolHeaders): PortalBoardView;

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
op portalArchiveSessions(...ProtocolHeaders): PortalArchiveSessionsView;

@route("/portal/api/archive/sessions/{session_id}/turns")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op portalSessionTurns(
  ...ProtocolHeaders,
  @path session_id: Uuid,
  @query cursor?: int64,
  @query limit?: int64,
): PortalSessionTurnsView;

@route("/portal/api/archive/memory-notes")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op portalMemoryNotes(...ProtocolHeaders): PortalMemoryNotesView;

@route("/portal/api/archive/memory-notes/{note_id}/revisions")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op portalMemoryNoteRevisions(...ProtocolHeaders, @path note_id: Uuid): PortalMemoryNoteRevisionsView;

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
