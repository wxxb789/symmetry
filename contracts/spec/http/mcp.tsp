import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Mcp;

@route("/mcp/symmetry")
@post
@extension("x-producer", "mcp")
@extension("x-credential", "mcp_token")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 1048576)
op mcpSymmetry(
  ...ProtocolHeaders,
  @query run_id?: Uuid,
  @body body: McpRequest,
): McpResponse | AcceptedEmptyResponse;
