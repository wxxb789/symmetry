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
op takeDriver(...ProtocolHeaders, @path task_id: Uuid, @body body: DriverCommand): RunDriverReceipt;

@route("/api/v2/tasks/{task_id}/pause-takeover")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "client_command_id")
@extension("x-body-cap-bytes", 1048576)
op pauseTakeover(...ProtocolHeaders, @path task_id: Uuid, @body body: PauseTakeoverRequest): RunDriverReceipt;

@route("/api/v2/tasks/{task_id}/gdd")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "client_command_id")
@extension("x-body-cap-bytes", 1048576)
op gddControl(...ProtocolHeaders, @path task_id: Uuid, @body body: GddControlAction): RunGddControlReceipt;

@route("/api/v2/tasks/{task_id}/gdd/human-grants")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "client_command_id")
@extension("x-body-cap-bytes", 1048576)
op gddHumanGrant(...ProtocolHeaders, @path task_id: Uuid, @body body: GddHumanGrantRequest): CreatedGddHumanGrantView;

@route("/api/v2/tasks/{task_id}/switch")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "client_command_id")
@extension("x-body-cap-bytes", 1048576)
op switchAgent(...ProtocolHeaders, @path task_id: Uuid, @body body: SwitchAgentRequest): AcceptedTaskSwitchReceipt;

@route("/api/v2/tasks/{task_id}/bind")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "client_command_id")
@extension("x-body-cap-bytes", 1048576)
op bindTaskWorktree(...ProtocolHeaders, @path task_id: Uuid, @body body: BindWorktreeRequest): BindWorktreeReceipt;

@route("/api/v2/tasks/{task_id}/artifacts")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op pinArtifact(...ProtocolHeaders, @path task_id: Uuid, @body body: ArtifactPinRequest): TaskArtifactPinReceipt;

@route("/api/v2/tasks/{task_id}/relay-transfers")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "stage-relay")
@extension("x-idempotency-key", "no-durable-key")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 2097152)
op stageRelayTransfer(
  ...ProtocolHeaders,
  @path task_id: Uuid,
  @body body: RelayStageRequest,
): TaskRelayStageReceipt;

@route("/api/v2/tasks/{task_id}/diff")
@put
@extension("x-producer", "daemon")
@extension("x-transition", "project-diff")
@extension("x-idempotency-key", "no-durable-key")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op updateDiffProjection(
  ...ProtocolHeaders,
  @path task_id: Uuid,
  @body body: DiffProjectionRequest,
): WorkroomDiffProjectionReceipt;

@route("/portal/api/tasks")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op createTask(...ProtocolHeaders, @body body: CreateTaskRequest): CreatedPortalCreatedTaskView;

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
): PortalTaskStateView;
