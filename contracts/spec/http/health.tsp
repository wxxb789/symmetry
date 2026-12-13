import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Health;

@route("/healthz")
@get
@extension("x-producer", "health")
@extension("x-credential", "none")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op healthz(...OptionalProtocolHeaders): OperationAck;

@route("/healthz/live")
@get
@extension("x-producer", "health")
@extension("x-credential", "none")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op livez(...OptionalProtocolHeaders): OperationAck;

@route("/healthz/ready")
@get
@extension("x-producer", "health")
@extension("x-credential", "none")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op readyz(...OptionalProtocolHeaders): OperationAck;
