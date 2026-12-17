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
@extension("x-body-cap-bytes", 1048576)
op githubWebhook(
  ...OptionalProtocolHeaders,
  @header("X-GitHub-Event") github_event?: string,
  @header("X-GitHub-Hook-ID") github_hook_id?: string,
  @header("X-GitHub-Delivery") github_delivery?: string,
  @header("X-Hub-Signature-256") hub_signature_256?: string,
  @body body: WebhookEnvelope,
): AcceptedWebhookAck | WebhookAck;

@route("/api/v2/webhooks/azure-devops")
@post
@extension("x-producer", "webhook")
@extension("x-credential", "webhook_signature")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op azureDevOpsWebhook(
  ...OptionalProtocolHeaders,
  @body body: WebhookEnvelope,
): AcceptedWebhookAck | WebhookAck;
