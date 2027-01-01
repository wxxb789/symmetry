import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Gdd;

@route("/api/v2/gdd/intents/pending")
@get
@extension("x-producer", "daemon")
@extension("x-transition", "list-gdd-intents")
@extension("x-idempotency-key", "read-only")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op pendingGddIntents(
  ...ProtocolHeaders,
  @query limit?: int64,
  @query all?: boolean,
): GddPendingIntentsView;

@route("/api/v2/gdd/stage-requests/pending")
@get
@extension("x-producer", "daemon")
@extension("x-transition", "list-gdd-requests")
@extension("x-idempotency-key", "read-only")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op pendingGddStageRequests(...ProtocolHeaders, @query limit?: int64): GddPendingStageRequestsView;

@route("/api/v2/gdd/runs/{run_id}/freeze-subject")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "freeze-gdd-subject")
@extension("x-idempotency-key", "run_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op freezeGddSubject(
  ...ProtocolHeaders,
  @path run_id: Uuid,
  @body body: GddFreezeSubjectRequest,
): GddFreezeSubjectView;

@route("/api/v2/gdd/intents")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "create-gdd-intent")
@extension("x-idempotency-key", "task_id,action_key")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op createGddIntent(...ProtocolHeaders, @body body: GddStageIntentCreate): CreatedGddCreatedIntentView | GddCreatedIntentView;

@route("/api/v2/gdd/intents/{intent_id}/admit")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "admit-gdd-intent")
@extension("x-idempotency-key", "intent_id,instance_id,run_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op admitGddIntent(
  ...ProtocolHeaders,
  @path intent_id: Uuid,
  @body body: GddStageIntentAdmit,
): GddAdmittedIntentView;

@route("/api/v2/gdd/intents/{intent_id}/reconcile")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "reconcile-gdd-intent")
@extension("x-idempotency-key", "intent_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op reconcileGddIntent(
  ...ProtocolHeaders,
  @path intent_id: Uuid,
  @body body: GddPublicationResult,
): GddReconciledIntentView;

@route("/api/v2/receipts/stop-proof/{switch_id}")
@put
@extension("x-producer", "daemon")
@extension("x-transition", "record-switch-stop")
@extension("x-idempotency-key", "switch_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op recordStopProof(
  ...ProtocolHeaders,
  ...OptionalIdempotencyHeader,
  @path switch_id: Uuid,
  @body body: Receipts,
): ReceiptAck;

@route("/api/v2/receipts/effects/{action_key}")
@put
@extension("x-producer", "daemon")
@extension("x-transition", "record-gdd-effect")
@extension("x-idempotency-key", "task_id,action_key")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 2097152)
op recordEffectReceipt(
  ...ProtocolHeaders,
  ...OptionalIdempotencyHeader,
  @path action_key: string,
  @body body: GddEffectReceipt,
): ReceiptAck;

@route("/api/v2/receipts/pr-reviews/{action_key}")
@put
@extension("x-producer", "daemon")
@extension("x-transition", "record-pr-review")
@extension("x-idempotency-key", "action_key")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 2097152)
op recordPrReviewReceipt(
  ...ProtocolHeaders,
  @path action_key: string,
  @body body: GddPublicationResult,
): PrReviewReceiptAck;

@route("/api/v2/pr-reviews/pending")
@get
@extension("x-producer", "daemon")
@extension("x-transition", "list-pr-reviews")
@extension("x-idempotency-key", "read-only")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op pendingPrReviews(
  ...ProtocolHeaders,
  @query limit?: int64,
  @query prefer?: "fresh" | "readback",
): PrReviewPendingView;

@route("/api/v2/pr-reviews/{request_id}/admit")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "admit-pr-review")
@extension("x-idempotency-key", "request_id,instance_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op admitPrReview(
  ...ProtocolHeaders,
  @path request_id: Uuid,
  @body body: PrReviewAdmitRequest,
): { @body body: PrReviewSubmission };
