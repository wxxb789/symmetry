import "@typespec/http";
import "@typespec/openapi";
using TypeSpec.Http;
using TypeSpec.OpenAPI;

namespace Symmetry.Protocol.Http.Instances;

@route("/api/v2/instances/{instance_id}/revoke")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op revokeInstance(
  ...ProtocolHeaders,
  @path instance_id: Uuid,
  @body body: InstanceRevokeRequest,
): NoContent;

@route("/api/v2/instances/{instance_id}/poster-authorization")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op authorizePoster(
  ...ProtocolHeaders,
  @path instance_id: Uuid,
  @body body: PosterAuthorizationRequest,
): InstancePosterAuthorizationView;

@route("/api/v2/instances/{instance_id}/vcs-custody-attestation")
@post
@extension("x-producer", "browser")
@extension("x-credential", "user_session_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op attestVcsCustody(
  ...ProtocolHeaders,
  @path instance_id: Uuid,
  @body body: VcsCustodyAttestationRequest,
): InstanceVcsCustodyView;

@route("/api/v2/instances/{instance_id}/credentials/{name}")
@get
@extension("x-producer", "daemon")
@extension("x-transition", "fetch-team-credential")
@extension("x-idempotency-key", "read-only")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "read_only")
@extension("x-body-cap-bytes", 0)
op showCredential(
  ...ProtocolHeaders,
  @path instance_id: Uuid,
  @path name: string,
  @query claim_id?: Uuid,
  @query generation?: int64,
  @query run_id?: Uuid,
  @query runtime_epoch?: int64,
): HarnessTeamCredential;

@route("/api/v2/instances/{instance_id}/worktrees/{local_worktree_id}")
@put
@extension("x-producer", "daemon")
@extension("x-transition", "register-worktree")
@extension("x-idempotency-key", "instance_id,local_worktree_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op registerWorktree(
  ...ProtocolHeaders,
  @path instance_id: Uuid,
  @path local_worktree_id: Sha256Hex,
  @body body: WorktreeRegistration,
): CreatedWorktreeAck | WorktreeAck;

@route("/api/v2/instances/{instance_id}/heartbeat")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "heartbeat")
@extension("x-idempotency-key", "no-durable-key")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op worktreeHeartbeat(
  ...ProtocolHeaders,
  @path instance_id: Uuid,
  @body body: WorktreeHeartbeat,
): WorktreeHeartbeatAck;

@route("/api/v2/instances/{instance_id}/worktree-claims")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "claim-worktree")
@extension("x-idempotency-key", "no-durable-key")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op claimWorktree(
  ...ProtocolHeaders,
  @path instance_id: Uuid,
  @body body: WorktreeClaim,
): WorktreeAck;

@route("/api/v2/instances/{instance_id}/worktree-claims/release")
@post
@extension("x-producer", "daemon")
@extension("x-transition", "release-worktree")
@extension("x-idempotency-key", "run_id,launch_id")
@extension("x-credential", "instance_token_privileged")
@extension("x-idempotency", "natural_key")
@extension("x-body-cap-bytes", 1048576)
op releaseWorktree(
  ...ProtocolHeaders,
  @path instance_id: Uuid,
  @body body: WorktreeRelease,
): WorktreeAck;
