import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Shell;

@route("/portal/")
@get
@extension("x-producer", "browser")
@extension("x-credential", "none")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op portalShell(...OptionalProtocolHeaders): HtmlResponse;

@route("/portal/auth/callback")
@get
@extension("x-producer", "browser")
@extension("x-credential", "none")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op portalAuthCallback(...OptionalProtocolHeaders): HtmlResponse;

@route("/portal/{path}")
@get
@extension("x-producer", "browser")
@extension("x-credential", "none")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
@extension("x-path-splat", "path")
op portalCatchAll(...OptionalProtocolHeaders, @path path: string): HtmlResponse;
