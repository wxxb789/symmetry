import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Webhooks;

@route("/api/v2/webhooks/github")
@post
@extension("x-producer", "webhook")
@extension("x-credential", "webhook_signature")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 2097152)
op githubWebhook(...OptionalProtocolHeaders, @body body: WebhookEnvelope): OperationAck;

@route("/api/v2/webhooks/azure-devops")
@post
@extension("x-producer", "webhook")
@extension("x-credential", "webhook_signature")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 2097152)
op azureDevOpsWebhook(...OptionalProtocolHeaders, @body body: WebhookEnvelope): OperationAck;
