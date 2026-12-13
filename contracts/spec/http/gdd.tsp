import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Gdd;

@route("/api/v2/gdd/intents/pending")
@get
@extension("x-producer", "daemon")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op pendingGddIntents(
  ...ProtocolHeaders,
  @query limit?: int64,
  @query all?: boolean,
): PortalPage;

@route("/api/v2/gdd/stage-requests/pending")
@get
@extension("x-producer", "daemon")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op pendingGddStageRequests(...ProtocolHeaders, @query limit?: int64): PortalPage;

@route("/api/v2/gdd/runs/{run_id}/freeze-subject")
@post
@extension("x-producer", "daemon")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op freezeGddSubject(
  ...ProtocolHeaders,
  @path run_id: Uuid,
  @body body: GddFreezeSubjectRequest,
): OperationReceipt;

@route("/api/v2/gdd/intents")
@post
@extension("x-producer", "daemon")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op createGddIntent(...ProtocolHeaders, @body body: GddStageIntentCreate): CreatedReceipt;

@route("/api/v2/gdd/intents/{intent_id}/admit")
@post
@extension("x-producer", "daemon")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op admitGddIntent(
  ...ProtocolHeaders,
  @path intent_id: Uuid,
  @body body: GddStageIntentAdmit,
): OperationReceipt;

@route("/api/v2/gdd/intents/{intent_id}/reconcile")
@post
@extension("x-producer", "daemon")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op reconcileGddIntent(
  ...ProtocolHeaders,
  @path intent_id: Uuid,
  @body body: GddPublicationResult,
): OperationReceipt;

@route("/api/v2/receipts/stop-proof/{switch_id}")
@put
@extension("x-producer", "daemon")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op recordStopProof(
  ...ProtocolHeaders,
  @path switch_id: Uuid,
  @body body: Receipts,
): OperationReceipt;

@route("/api/v2/receipts/effects/{action_key}")
@put
@extension("x-producer", "daemon")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 2097152)
op recordEffectReceipt(
  ...ProtocolHeaders,
  @path action_key: string,
  @body body: GddPublicationResult | GddStageReceipt,
): OperationReceipt;

@route("/api/v2/receipts/pr-reviews/{action_key}")
@put
@extension("x-producer", "daemon")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 2097152)
op recordPrReviewReceipt(
  ...ProtocolHeaders,
  @path action_key: string,
  @body body: PrReviewSubmission,
): OperationReceipt;

@route("/api/v2/pr-reviews/pending")
@get
@extension("x-producer", "daemon")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op pendingPrReviews(...ProtocolHeaders): PortalPage;

@route("/api/v2/pr-reviews/{request_id}/admit")
@post
@extension("x-producer", "daemon")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op admitPrReview(
  ...ProtocolHeaders,
  @path request_id: Uuid,
  @body body: PrReviewAdmitRequest,
): OperationReceipt;
