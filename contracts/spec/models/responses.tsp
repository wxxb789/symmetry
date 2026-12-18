import "@typespec/http";
import "@typespec/json-schema";
using TypeSpec.Http;
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

@jsonSchema
model NoContent {
  @statusCode statusCode: 204;
}

model CreatedEnrollResponse {
  @statusCode statusCode: 201;
  @body body: EnrollResponse;
}

model CreatedTokenGrant {
  @statusCode statusCode: 201;
  @body body: TokenGrant;
}

model CreatedAuthSession {
  @statusCode statusCode: 201;
  @body body: AuthSession;
}

model CreatedLoginStartResponse {
  @statusCode statusCode: 201;
  @body body: LoginStartResponse;
}

model AcceptedTaskSwitchReceipt {
  @statusCode statusCode: 202;
  @body body: TaskSwitchReceipt;
}

model AcceptedArchiveDreamReceipt {
  @statusCode statusCode: 202;
  @body body: ArchiveDreamReceipt;
}

model AcceptedEmptyResponse {
  @statusCode statusCode: 202;
}

model AcceptedWebhookAck {
  @statusCode statusCode: 202;
  @body body: WebhookAck;
}

model ServiceUnavailableHealthStatus {
  @statusCode statusCode: 503;
  @body body: HealthStatus;
}

model CreatedHarnessBundle {
  @statusCode statusCode: 201;
  @body body: HarnessBundle;
}

model CreatedHarnessMergeProposalAck {
  @statusCode statusCode: 201;
  @body body: HarnessMergeProposalAck;
}

model CreatedGddHumanGrantView {
  @statusCode statusCode: 201;
  @body body: GddHumanGrantView;
}

model CreatedGddCreatedIntentView {
  @statusCode statusCode: 201;
  @body body: GddCreatedIntentView;
}

model CreatedWorktreeAck {
  @statusCode statusCode: 201;
  @body body: WorktreeAck;
}

model CreatedPortalCreatedTaskView {
  @statusCode statusCode: 201;
  @body body: PortalCreatedTaskView;
}

@jsonSchema
model OperationAck {
  ok: true;
  outcome?: string;
  replayed?: boolean;
}

@jsonSchema
model TokenGrant {
  @minLength(1)
  @maxLength(16384)
  token: string;
  expires_at: Timestamp;
}

model HtmlResponse {
  @header("Content-Type") contentType: "text/html; charset=utf-8";
  @body body: string;
}

@jsonSchema
model McpRequest {
  jsonrpc: "2.0";
  id?: (string | int64 | null);
  @minLength(1)
  @maxLength(256)
  method: string;
  @maxProperties(256)
  params?: unknown;
}

@jsonSchema
model McpResponse {
  jsonrpc: "2.0";
  id?: (string | int64 | null);
  result?: unknown;
  error?: unknown;
}

@jsonSchema
model WebhookEnvelope {
  @maxLength(128)
  event?: string;
  payload: unknown;
}
