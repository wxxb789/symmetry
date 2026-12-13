import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Tasks;

@route("/api/v2/tasks/{task_id}/driver")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "client_command_id")
@extension("x-body-cap-bytes", 1048576)
op takeDriver(...ProtocolHeaders, @path task_id: Uuid, @body body: DriverCommand): OperationReceipt;

@route("/api/v2/tasks/{task_id}/pause-takeover")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "client_command_id")
@extension("x-body-cap-bytes", 1048576)
op pauseTakeover(...ProtocolHeaders, @path task_id: Uuid, @body body: PauseTakeoverRequest): OperationReceipt;

@route("/api/v2/tasks/{task_id}/gdd")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "client_command_id")
@extension("x-body-cap-bytes", 1048576)
op gddControl(...ProtocolHeaders, @path task_id: Uuid, @body body: GddControlAction): OperationReceipt;

@route("/api/v2/tasks/{task_id}/gdd/human-grants")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "client_command_id")
@extension("x-body-cap-bytes", 1048576)
op gddHumanGrant(...ProtocolHeaders, @path task_id: Uuid, @body body: GddHumanGrantRequest): CreatedReceipt;

@route("/api/v2/tasks/{task_id}/switch")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "client_command_id")
@extension("x-body-cap-bytes", 1048576)
op switchAgent(...ProtocolHeaders, @path task_id: Uuid, @body body: SwitchAgentRequest): AcceptedReceipt;

@route("/api/v2/tasks/{task_id}/artifacts")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op pinArtifact(...ProtocolHeaders, @path task_id: Uuid, @body body: ArtifactPinRequest): OperationReceipt;

@route("/api/v2/tasks/{task_id}/relay-transfers")
@post
@extension("x-producer", "daemon")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 2097152)
op stageRelayTransfer(
  ...ProtocolHeaders,
  @path task_id: Uuid,
  @body body: RelayStageRequest,
): OperationReceipt;

@route("/api/v2/tasks/{task_id}/diff")
@put
@extension("x-producer", "daemon")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op updateDiffProjection(
  ...ProtocolHeaders,
  @path task_id: Uuid,
  @body body: DiffProjectionRequest,
): OperationReceipt;

@route("/portal/api/tasks")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op createTask(...ProtocolHeaders, @body body: CreateTaskRequest): CreatedReceipt;

@route("/portal/api/tasks/{task_id}/state")
@put
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op updateTaskState(
  ...ProtocolHeaders,
  @path task_id: Uuid,
  @body body: UpdateTaskStateRequest,
): OperationReceipt;
