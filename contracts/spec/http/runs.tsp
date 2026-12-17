import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Runs;

@route("/api/v2/runs/{run_id}/terminal/{transition_id}")
@put
@extension("x-producer", "daemon")
@extension("x-credential", "run_or_instance_token")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op settleTerminal(
  ...ProtocolHeaders,
  ...OptionalIdempotencyHeader,
  @path run_id: Uuid,
  @path transition_id: string,
  @body body: TerminalTransition,
): TerminalReceipt;

@route("/api/v2/runs/{run_id}/turns")
@post
@extension("x-producer", "daemon")
@extension("x-credential", "run_or_instance_token")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op startTurn(...ProtocolHeaders, @path run_id: Uuid, @body body: StartTurnRequest): RunStartTurnReceipt;

@route("/api/v2/runs/{run_id}/steer/{command_id}/applied")
@put
@extension("x-producer", "daemon")
@extension("x-credential", "run_or_instance_token")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op steerApplied(
  ...ProtocolHeaders,
  @path run_id: Uuid,
  @path command_id: Uuid,
  @body body: SteerAppliedRequest,
): RunSteerAppliedReceipt;

@route("/api/v2/runs/{run_id}/steer/{command_id}/unapplied")
@put
@extension("x-producer", "daemon")
@extension("x-credential", "run_or_instance_token")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op steerUnapplied(
  ...ProtocolHeaders,
  @path run_id: Uuid,
  @path command_id: Uuid,
  @body body: SteerUnappliedRequest,
): RunSteerUnappliedReceipt;

@route("/api/v2/runs/{run_id}/room-messages")
@post
@extension("x-producer", "daemon")
@extension("x-credential", "run_or_instance_token")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op publishRoomMessage(
  ...ProtocolHeaders,
  @path run_id: Uuid,
  @body body: RoomMessageRequest,
): RunRoomMessageReceipt;

@route("/api/v2/runs/{run_id}/room-held-drafts")
@post
@extension("x-producer", "daemon")
@extension("x-credential", "run_or_instance_token")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op holdRoomDraft(
  ...ProtocolHeaders,
  @path run_id: Uuid,
  @body body: RoomHeldDraftRequest,
): RunHeldDraftReceipt;

@route("/api/v2/runs/{run_id}/approvals")
@post
@extension("x-producer", "daemon")
@extension("x-credential", "run_or_instance_token")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op requestApproval(
  ...ProtocolHeaders,
  @path run_id: Uuid,
  @body body: ApprovalRequest,
): RunApprovalReceipt;
