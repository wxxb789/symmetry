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

model CreatedOperationAck {
  @statusCode statusCode: 201;
  @body body: OperationAck;
}

model CreatedReceipt {
  @statusCode statusCode: 201;
  @body body: OperationReceipt;
}

model AcceptedReceipt {
  @statusCode statusCode: 202;
  @body body: OperationReceipt;
}

@jsonSchema
model OperationAck {
  ok: true;
  outcome?: string;
  replayed?: boolean;
}

@jsonSchema
model OperationReceipt {
  outcome?: string;
  replayed?: boolean;
  @minValue(1)
  @maxValue(9007199254740991)
  seq?: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq?: int64;
  event_id?: Uuid;
  @minLength(1)
  @maxLength(128)
  client_msg_id?: string;
  @maxLength(128)
  epoch_id?: string;
  @maxProperties(64)
  dispositions?: unknown;
  @maxProperties(256)
  receipt?: unknown;
}

@jsonSchema
model PortalPage {
  items: unknown[];
  @maxLength(64)
  next_cursor?: string;
  @minValue(0)
  @maxValue(9007199254740991)
  total?: int64;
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
  @maxLength(128)
  id?: string;
  @minLength(1)
  @maxLength(256)
  method: string;
  @maxProperties(256)
  params?: unknown;
}

@jsonSchema
model McpResponse {
  jsonrpc: "2.0";
  @maxLength(128)
  id?: string;
  result?: unknown;
  error?: unknown;
}

@jsonSchema
model WebhookEnvelope {
  @maxLength(128)
  event?: string;
  payload: unknown;
}
