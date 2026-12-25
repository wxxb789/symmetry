import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Workrooms;

@route("/api/v2/workrooms/{workroom_id}/events")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op listWorkroomEvents(
  ...ProtocolHeaders,
  @path workroom_id: Uuid,
  @query after_seq?: int64,
  @query before_seq?: int64,
  @query to_seq?: int64,
  @query limit?: int64,
): WorkroomEventsPage;

@route("/api/v2/inbox")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op listInbox(...ProtocolHeaders): WorkroomInboxItems;

@route("/api/v2/workrooms/{workroom_id}/events/{seq}/redact")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "client_command_id")
@extension("x-body-cap-bytes", 1048576)
op redactRoomEvent(
  ...ProtocolHeaders,
  @path workroom_id: Uuid,
  @path seq: int64,
  @body body: RedactEventRequest,
): WorkroomRedactReceipt;

@route("/api/v2/workrooms/{workroom_id}/threads/{thread_id}/subscribe")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op subscribeThread(
  ...ProtocolHeaders,
  @path workroom_id: Uuid,
  @path thread_id: Uuid,
): WorkroomThreadSubscription;

@route("/api/v2/workrooms/{workroom_id}/threads/{thread_id}/summarize")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op summarizeThread(
  ...ProtocolHeaders,
  @path workroom_id: Uuid,
  @path thread_id: Uuid,
  @body body: ThreadSummarizeRequest,
): WorkroomThreadSummary;

@route("/api/v2/workrooms/{workroom_id}/admit")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "admit-run")
@extension("x-idempotency-key", "no-durable-key")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op admitNextRun(
  ...ProtocolHeaders,
  @path workroom_id: Uuid,
  @body body: WorkroomAdmitRequest,
): WorkroomAdmitReceipt;

@route("/api/v2/switches/{switch_id}")
@get
@extension("x-producer", "daemon")
@extension("x-transition", "get-switch-handoff")
@extension("x-idempotency-key", "read-only")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op showSwitchHandoff(...ProtocolHeaders, @path switch_id: Uuid): WorkroomSwitchHandoff;

@route("/api/v2/receipts/switch-completion/{switch_id}")
@put
@extension("x-producer", "daemon")
@extension("x-transition", "complete-switch")
@extension("x-idempotency-key", "switch_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op completeSwitch(
  ...ProtocolHeaders,
  ...OptionalIdempotencyHeader,
  @path switch_id: Uuid,
  @body body: SwitchCompletion,
): WorkroomSwitchCompletionReceipt;

@route("/api/v2/switches/{switch_id}/resumed")
@put
@extension("x-producer", "daemon")
@extension("x-transition", "record-switch-resumed")
@extension("x-idempotency-key", "switch_id,target_run_id,target_turn_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op recordSwitchResumed(
  ...ProtocolHeaders,
  @path switch_id: Uuid,
  @body body: SwitchResumedRequest,
): WorkroomSwitchResumedReceipt;

@route("/api/v2/relay-transfers/{transfer_id}")
@get
@extension("x-producer", "daemon")
@extension("x-transition", "get-relay-transfer")
@extension("x-idempotency-key", "read-only")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op showRelayTransfer(...ProtocolHeaders, @path transfer_id: Uuid): WorkroomRelayTransferView;

@route("/api/v2/relay-transfers/{transfer_id}/consent")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op consentRelayTransfer(
  ...ProtocolHeaders,
  @path transfer_id: Uuid,
  @body body: RelayConsentRequest,
): WorkroomRelayConsentReceipt;

@route("/api/v2/relay-transfers/{transfer_id}/reserve")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "reserve-relay")
@extension("x-idempotency-key", "transfer_id,target_worktree_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op reserveRelayTransfer(
  ...ProtocolHeaders,
  @path transfer_id: Uuid,
  @body body: RelayReserveRequest,
): WorkroomRelayReserveReceipt;

@route("/api/v2/relay-transfers/{transfer_id}/reconcile")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "reconcile-relay")
@extension("x-idempotency-key", "transfer_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op reconcileRelayTransfer(
  ...ProtocolHeaders,
  @path transfer_id: Uuid,
  @body body: RelayReconcileRequest,
): WorkroomRelayReconcileReceipt;

@route("/api/v2/relay-transfers/{transfer_id}/complete")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "complete-relay")
@extension("x-idempotency-key", "transfer_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op completeRelayTransfer(
  ...ProtocolHeaders,
  @path transfer_id: Uuid,
  @body body: RelayCompleteRequest,
): WorkroomRelayCompleteReceipt;
