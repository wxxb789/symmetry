import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Harness;

@route("/api/v2/harness/bundles")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 4194304)
op publishHarnessBundle(
  ...ProtocolHeaders,
  @body body: HarnessBundlePublish,
): CreatedHarnessBundle | HarnessBundle;

@route("/api/v2/instances/{instance_id}/harness/approvals")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op approveHarnessArtifact(
  ...ProtocolHeaders,
  @path instance_id: Uuid,
  @body body: HarnessApproval,
): HarnessApprovals;

@route("/api/v2/harness/merge-proposals/{proposal_id}/consent")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op consentHarnessProposal(
  ...ProtocolHeaders,
  @path proposal_id: string,
  @body body: HarnessProposalConsent,
): HarnessMergeProposalAck;

@route("/api/v2/instances/{instance_id}/harness/bundle")
@get
@extension("x-producer", "daemon")
@extension("x-transition", "get-harness-bundle")
@extension("x-idempotency-key", "read-only")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op currentHarnessBundle(
  ...ProtocolHeaders,
  @path instance_id: Uuid,
  @query run_id?: Uuid,
  @query revision_id?: Uuid,
): HarnessBundle;

@route("/api/v2/instances/{instance_id}/harness/approvals")
@get
@extension("x-producer", "daemon")
@extension("x-transition", "list-harness-approvals")
@extension("x-idempotency-key", "read-only")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op harnessApprovals(...ProtocolHeaders, @path instance_id: Uuid): HarnessApprovals;

@route("/api/v2/instances/{instance_id}/harness/drift")
@get
@extension("x-producer", "daemon")
@extension("x-transition", "read-harness-drift")
@extension("x-idempotency-key", "read-only")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op harnessDrift(...ProtocolHeaders, @path instance_id: Uuid): HarnessDrift;

@route("/portal/api/instances/{instance_id}/harness/drift")
@get
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op userHarnessDrift(...ProtocolHeaders, @path instance_id: Uuid): HarnessDrift;

@route("/api/v2/instances/{instance_id}/harness/merge-proposals")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "submit-harness-proposal")
@extension("x-idempotency-key", "instance_id,proposal_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 2097152)
op submitHarnessProposal(
  ...ProtocolHeaders,
  @path instance_id: Uuid,
  @body body: HarnessMergeProposal,
): CreatedHarnessMergeProposalAck;

@route("/api/v2/instances/{instance_id}/harness/merge-proposals/{proposal_id}")
@get
@extension("x-producer", "daemon")
@extension("x-transition", "observe-or-admit-harness-apply")
@extension("x-idempotency-key", "instance_id,proposal_id,proposal_sha256,attempt_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op harnessProposalStatus(
  ...ProtocolHeaders,
  @path instance_id: Uuid,
  @path proposal_id: string,
  @query admit?: boolean,
  @query attempt_id?: string,
  @query proposal_sha256?: Sha256Hex,
): HarnessMergeProposalAck;

@route("/api/v2/instances/{instance_id}/harness/merge-proposals/{proposal_id}/applied")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "settle-harness-apply")
@extension("x-idempotency-key", "instance_id,proposal_id,proposal_sha256,attempt_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op harnessProposalApplied(
  ...ProtocolHeaders,
  @path instance_id: Uuid,
  @path proposal_id: string,
  @query attempt_id?: string,
  @query proposal_sha256?: Sha256Hex,
): HarnessMergeProposalAck;

@route("/api/v2/instances/{instance_id}/harness/merge-proposals/{proposal_id}/release-admission")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "release-harness-apply")
@extension("x-idempotency-key", "instance_id,proposal_id,proposal_sha256,attempt_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op harnessProposalReleaseAdmission(
  ...ProtocolHeaders,
  @path instance_id: Uuid,
  @path proposal_id: string,
  @query attempt_id?: string,
  @query proposal_sha256?: Sha256Hex,
): HarnessMergeProposalAck;
