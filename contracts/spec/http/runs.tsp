import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Runs;

@route("/api/v2/runs/{run_id}/terminal/{transition_id}")
@put
@extension("x-producer", "daemon")
@extension("x-transition", "settle-terminal")
@extension("x-idempotency-key", "run_id,transition_id")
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

@route("/api/v2/runs/{run_id}/progress")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "renew-run")
@extension("x-idempotency-key", "run_id,observed_room_seq")
@extension("x-credential", "run_or_instance_token")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op recordProgress(
  ...ProtocolHeaders,
  @path run_id: Uuid,
  @body body: RunProgressRequest,
): RunProgressReceipt;

@route("/api/v2/runs/{run_id}/turns")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "start-turn")
@extension("x-idempotency-key", "no-durable-key")
@extension("x-credential", "run_or_instance_token")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op startTurn(...ProtocolHeaders, @path run_id: Uuid, @body body: StartTurnRequest): RunStartTurnReceipt;

@route("/api/v2/runs/{run_id}/steer/{command_id}/applied")
@put
@extension("x-producer", "daemon")
@extension("x-transition", "settle-steer-applied")
@extension("x-idempotency-key", "run_id,command_id")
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
@extension("x-transition", "settle-steer-unapplied")
@extension("x-idempotency-key", "run_id,command_id")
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
@extension("x-transition", "publish-reply")
@extension("x-idempotency-key", "no-durable-key")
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
@extension("x-transition", "hold-draft")
@extension("x-idempotency-key", "run_id,turn_id")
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
@extension("x-transition", "request-approval")
@extension("x-idempotency-key", "approval_id")
@extension("x-credential", "run_or_instance_token")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op requestApproval(
  ...ProtocolHeaders,
  @path run_id: Uuid,
  @body body: ApprovalRequest,
): RunApprovalReceipt;
