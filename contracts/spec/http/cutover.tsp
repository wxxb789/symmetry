import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Cutover;

@route("/api/v2/cutover/drain")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op showCutoverDrain(...ProtocolHeaders): CutoverDrainStatus;

@route("/api/v2/cutover/drain")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op enterCutoverDrain(
  ...ProtocolHeaders,
  @body body?: CutoverEnterDrainRequest,
): CutoverDrainStatus;

@route("/api/v2/cutover/drain/exit")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op exitCutoverDrain(
  ...ProtocolHeaders,
  @body body: CutoverExitDrainRequest,
): CutoverDrainStatus;

@route("/api/v2/cutover/inventory")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op getCutoverFleetInventory(...ProtocolHeaders): CutoverAffectedFleetInventory;
