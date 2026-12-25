import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Auth;

@route("/api/v2/auth/config")
@get
@extension("x-producer", "browser|daemon")
@extension("x-transition", "auth-discovery")
@extension("x-idempotency-key", "read-only")
@extension("x-credential", "none")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op authConfig(...ProtocolHeaders): AuthConfig;

@route("/api/v2/instances/enroll")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "enroll-instance")
@extension("x-idempotency-key", "proof_sha256")
@extension("x-credential", "none")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op enrollInstance(...ProtocolHeaders, @body body: EnrollRequest): CreatedEnrollResponse | EnrollResponse;

@route("/api/v2/instances/{instance_id}/re-enroll")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "re-enroll-instance")
@extension("x-idempotency-key", "proof_sha256")
@extension("x-credential", "none")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op reEnrollInstance(
  ...ProtocolHeaders,
  @path instance_id: Uuid,
  @body body: EnrollRequest,
): CreatedEnrollResponse | EnrollResponse;

@route("/portal/api/auth/login/start")
@post
@extension("x-producer", "browser")
@extension("x-credential", "none")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op loginStart(...ProtocolHeaders, @body body: LoginStartRequest): CreatedLoginStartResponse;

@route("/portal/api/auth/session")
@post
@extension("x-producer", "browser")
@extension("x-credential", "none")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op loginSession(...ProtocolHeaders, @body body: LoginSessionRequest): CreatedAuthSession;

@route("/portal/api/session")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op showSession(...ProtocolHeaders): AuthSession;

@route("/portal/api/logout")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session")
@extension("x-idempotency", "none")
@extension("x-body-cap-bytes", 1048576)
op logout(...ProtocolHeaders): NoContent;

@route("/portal/api/ws-grant")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 0)
op createWsGrant(...ProtocolHeaders): CreatedTokenGrant;

@route("/portal/api/auth/dev-login")
@post
@extension("x-producer", "browser")
@extension("x-credential", "none")
@extension("x-idempotency", "none")
@extension("x-body-cap-bytes", 0)
@extension("x-environments", "dev,test")
op devLogin(...ProtocolHeaders): CreatedAuthSession;

@route("/api/v2/recall-tokens")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "mint-recall-token")
@extension("x-idempotency-key", "no-durable-key")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op createRecallToken(...ProtocolHeaders, @body body: RecallTokenRequest): CreatedTokenGrant;
