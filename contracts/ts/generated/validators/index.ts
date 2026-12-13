import { approvalRequest } from "./approval-request.ts";
import { approveToolRequest } from "./approve-tool-request.ts";
import { archiveDreamRequest } from "./archive-dream-request.ts";
import { archiveIngestRequest } from "./archive-ingest-request.ts";
import { archiveIngestResponse } from "./archive-ingest-response.ts";
import { archiveMutationRequest } from "./archive-mutation-request.ts";
import { archiveQuarantineRequest } from "./archive-quarantine-request.ts";
import { archiveSearchRequest } from "./archive-search-request.ts";
import { archiveTurn } from "./archive-turn.ts";
import { artifactPinRequest } from "./artifact-pin-request.ts";
import { authConfig } from "./auth-config.ts";
import { authSession } from "./auth-session.ts";
import { createTaskRequest } from "./create-task-request.ts";
import { diffProjectionRequest } from "./diff-projection-request.ts";
import { driverCommand } from "./driver-command.ts";
import { enrollRequest } from "./enroll-request.ts";
import { enrollResponse } from "./enroll-response.ts";
import { errorCode } from "./error-code.ts";
import { fleetJoinReply } from "./fleet-join-reply.ts";
import { fleetPresenceDiff } from "./fleet-presence-diff.ts";
import { fleetPresenceState } from "./fleet-presence-state.ts";
import { gddControlAction } from "./gdd-control-action.ts";
import { gddEffectReceipt } from "./gdd-effect-receipt.ts";
import { gddFreezeSubjectRequest } from "./gdd-freeze-subject-request.ts";
import { gddHumanGrantRequest } from "./gdd-human-grant-request.ts";
import { gddIntentAdmit } from "./gdd-intent-admit.ts";
import { gddIntentCreate } from "./gdd-intent-create.ts";
import { gddPublicationDestination } from "./gdd-publication-destination.ts";
import { gddPublicationResult } from "./gdd-publication-result.ts";
import { gddStageIntent } from "./gdd-stage-intent.ts";
import { gitOid } from "./git-oid.ts";
import { harnessApproval } from "./harness-approval.ts";
import { harnessApprovals } from "./harness-approvals.ts";
import { harnessBundle } from "./harness-bundle.ts";
import { harnessBundlePublish } from "./harness-bundle-publish.ts";
import { harnessDrift } from "./harness-drift.ts";
import { harnessKind } from "./harness-kind.ts";
import { harnessMergeProposal } from "./harness-merge-proposal.ts";
import { harnessMergeProposalAck } from "./harness-merge-proposal-ack.ts";
import { harnessProposalConsent } from "./harness-proposal-consent.ts";
import { harnessReport } from "./harness-report.ts";
import { harnessTeamCredential } from "./harness-team-credential.ts";
import { instanceRevokeRequest } from "./instance-revoke-request.ts";
import { loginSessionRequest } from "./login-session-request.ts";
import { loginStartRequest } from "./login-start-request.ts";
import { loginStartResponse } from "./login-start-response.ts";
import { looseGitOid } from "./loose-git-oid.ts";
import { mcpRequest } from "./mcp-request.ts";
import { mcpResponse } from "./mcp-response.ts";
import { operationAck } from "./operation-ack.ts";
import { operationReceipt } from "./operation-receipt.ts";
import { pauseTakeoverRequest } from "./pause-takeover-request.ts";
import { phoenixFrameTuple } from "./phoenix-frame-tuple.ts";
import { pinMemoryNoteRequest } from "./pin-memory-note-request.ts";
import { portalPage } from "./portal-page.ts";
import { postMessageRequest } from "./post-message-request.ts";
import { posterAuthorizationRequest } from "./poster-authorization-request.ts";
import { prReviewAdmitRequest } from "./pr-review-admit-request.ts";
import { prReviewPacket } from "./pr-review-packet.ts";
import { prReviewResult } from "./pr-review-result.ts";
import { prReviewSubmission } from "./pr-review-submission.ts";
import { protocolVersion } from "./protocol-version.ts";
import { recallTokenRequest } from "./recall-token-request.ts";
import { receiptAck } from "./receipt-ack.ts";
import { receipts } from "./receipts.ts";
import { redactEventRequest } from "./redact-event-request.ts";
import { relayCompleteRequest } from "./relay-complete-request.ts";
import { relayConsentRequest } from "./relay-consent-request.ts";
import { relayEnvelope } from "./relay-envelope.ts";
import { relayInviteRequest } from "./relay-invite-request.ts";
import { relayReconcileRequest } from "./relay-reconcile-request.ts";
import { relayReserveRequest } from "./relay-reserve-request.ts";
import { relayStageRequest } from "./relay-stage-request.ts";
import { retryDisposition } from "./retry-disposition.ts";
import { roomDiffProjection } from "./room-diff-projection.ts";
import { roomDiffUpdated } from "./room-diff-updated.ts";
import { roomEvent } from "./room-event.ts";
import { roomGetSwitchRequest } from "./room-get-switch-request.ts";
import { roomHeldDraftRequest } from "./room-held-draft-request.ts";
import { roomMessageRequest } from "./room-message-request.ts";
import { roomStateUpdated } from "./room-state-updated.ts";
import { runChunk } from "./run-chunk.ts";
import { runCommand } from "./run-command.ts";
import { runCommandAck } from "./run-command-ack.ts";
import { runCommandFramePayload } from "./run-command-frame-payload.ts";
import { runFence } from "./run-fence.ts";
import { runFenceTuple } from "./run-fence-tuple.ts";
import { runTokenDelta } from "./run-token-delta.ts";
import { runTurnEnded } from "./run-turn-ended.ts";
import { runTurnStarted } from "./run-turn-started.ts";
import { sessionCheckinRequest } from "./session-checkin-request.ts";
import { sha256Hex } from "./sha256-hex.ts";
import { startTurnRequest } from "./start-turn-request.ts";
import { steerAppliedRequest } from "./steer-applied-request.ts";
import { steerUnappliedRequest } from "./steer-unapplied-request.ts";
import { switchAgentRequest } from "./switch-agent-request.ts";
import { switchCompletion } from "./switch-completion.ts";
import { switchResumedRequest } from "./switch-resumed-request.ts";
import { terminalReceipt } from "./terminal-receipt.ts";
import { terminalTransition } from "./terminal-transition.ts";
import { threadSummarizeRequest } from "./thread-summarize-request.ts";
import { timestamp } from "./timestamp.ts";
import { timestampNano } from "./timestamp-nano.ts";
import { tokenGrant } from "./token-grant.ts";
import { updatePlanItemRequest } from "./update-plan-item-request.ts";
import { updateTaskStateRequest } from "./update-task-state-request.ts";
import { uuid } from "./uuid.ts";
import { vcsCustodyAttestationRequest } from "./vcs-custody-attestation-request.ts";
import { webhookEnvelope } from "./webhook-envelope.ts";
import { wireError } from "./wire-error.ts";
import { workroomAdmitRequest } from "./workroom-admit-request.ts";
import { workroomJoin } from "./workroom-join.ts";
import { workroomJoinRequest } from "./workroom-join-request.ts";
import { workroomLiveFrame } from "./workroom-live-frame.ts";
import { worktreeAck } from "./worktree-ack.ts";
import { worktreeClaim } from "./worktree-claim.ts";
import { worktreeHeartbeat } from "./worktree-heartbeat.ts";
import { worktreeHeartbeatAck } from "./worktree-heartbeat-ack.ts";
import { worktreeRegistration } from "./worktree-registration.ts";
import { worktreeRelease } from "./worktree-release.ts";

export const validators = {
  "approval-request": approvalRequest,
  "approve-tool-request": approveToolRequest,
  "archive-dream-request": archiveDreamRequest,
  "archive-ingest-request": archiveIngestRequest,
  "archive-ingest-response": archiveIngestResponse,
  "archive-mutation-request": archiveMutationRequest,
  "archive-quarantine-request": archiveQuarantineRequest,
  "archive-search-request": archiveSearchRequest,
  "archive-turn": archiveTurn,
  "artifact-pin-request": artifactPinRequest,
  "auth-config": authConfig,
  "auth-session": authSession,
  "create-task-request": createTaskRequest,
  "diff-projection-request": diffProjectionRequest,
  "driver-command": driverCommand,
  "enroll-request": enrollRequest,
  "enroll-response": enrollResponse,
  "error-code": errorCode,
  "fleet-join-reply": fleetJoinReply,
  "fleet-presence-diff": fleetPresenceDiff,
  "fleet-presence-state": fleetPresenceState,
  "gdd-control-action": gddControlAction,
  "gdd-effect-receipt": gddEffectReceipt,
  "gdd-freeze-subject-request": gddFreezeSubjectRequest,
  "gdd-human-grant-request": gddHumanGrantRequest,
  "gdd-intent-admit": gddIntentAdmit,
  "gdd-intent-create": gddIntentCreate,
  "gdd-publication-destination": gddPublicationDestination,
  "gdd-publication-result": gddPublicationResult,
  "gdd-stage-intent": gddStageIntent,
  "git-oid": gitOid,
  "harness-approval": harnessApproval,
  "harness-approvals": harnessApprovals,
  "harness-bundle": harnessBundle,
  "harness-bundle-publish": harnessBundlePublish,
  "harness-drift": harnessDrift,
  "harness-kind": harnessKind,
  "harness-merge-proposal": harnessMergeProposal,
  "harness-merge-proposal-ack": harnessMergeProposalAck,
  "harness-proposal-consent": harnessProposalConsent,
  "harness-report": harnessReport,
  "harness-team-credential": harnessTeamCredential,
  "instance-revoke-request": instanceRevokeRequest,
  "login-session-request": loginSessionRequest,
  "login-start-request": loginStartRequest,
  "login-start-response": loginStartResponse,
  "loose-git-oid": looseGitOid,
  "mcp-request": mcpRequest,
  "mcp-response": mcpResponse,
  "operation-ack": operationAck,
  "operation-receipt": operationReceipt,
  "pause-takeover-request": pauseTakeoverRequest,
  "phoenix-frame-tuple": phoenixFrameTuple,
  "pin-memory-note-request": pinMemoryNoteRequest,
  "portal-page": portalPage,
  "post-message-request": postMessageRequest,
  "poster-authorization-request": posterAuthorizationRequest,
  "pr-review-admit-request": prReviewAdmitRequest,
  "pr-review-packet": prReviewPacket,
  "pr-review-result": prReviewResult,
  "pr-review-submission": prReviewSubmission,
  "protocol-version": protocolVersion,
  "recall-token-request": recallTokenRequest,
  "receipt-ack": receiptAck,
  "receipts": receipts,
  "redact-event-request": redactEventRequest,
  "relay-complete-request": relayCompleteRequest,
  "relay-consent-request": relayConsentRequest,
  "relay-envelope": relayEnvelope,
  "relay-invite-request": relayInviteRequest,
  "relay-reconcile-request": relayReconcileRequest,
  "relay-reserve-request": relayReserveRequest,
  "relay-stage-request": relayStageRequest,
  "retry-disposition": retryDisposition,
  "room-diff-projection": roomDiffProjection,
  "room-diff-updated": roomDiffUpdated,
  "room-event": roomEvent,
  "room-get-switch-request": roomGetSwitchRequest,
  "room-held-draft-request": roomHeldDraftRequest,
  "room-message-request": roomMessageRequest,
  "room-state-updated": roomStateUpdated,
  "run-chunk": runChunk,
  "run-command": runCommand,
  "run-command-ack": runCommandAck,
  "run-command-frame-payload": runCommandFramePayload,
  "run-fence": runFence,
  "run-fence-tuple": runFenceTuple,
  "run-token-delta": runTokenDelta,
  "run-turn-ended": runTurnEnded,
  "run-turn-started": runTurnStarted,
  "session-checkin-request": sessionCheckinRequest,
  "sha256-hex": sha256Hex,
  "start-turn-request": startTurnRequest,
  "steer-applied-request": steerAppliedRequest,
  "steer-unapplied-request": steerUnappliedRequest,
  "switch-agent-request": switchAgentRequest,
  "switch-completion": switchCompletion,
  "switch-resumed-request": switchResumedRequest,
  "terminal-receipt": terminalReceipt,
  "terminal-transition": terminalTransition,
  "thread-summarize-request": threadSummarizeRequest,
  "timestamp": timestamp,
  "timestamp-nano": timestampNano,
  "token-grant": tokenGrant,
  "update-plan-item-request": updatePlanItemRequest,
  "update-task-state-request": updateTaskStateRequest,
  "uuid": uuid,
  "vcs-custody-attestation-request": vcsCustodyAttestationRequest,
  "webhook-envelope": webhookEnvelope,
  "wire-error": wireError,
  "workroom-admit-request": workroomAdmitRequest,
  "workroom-join": workroomJoin,
  "workroom-join-request": workroomJoinRequest,
  "workroom-live-frame": workroomLiveFrame,
  "worktree-ack": worktreeAck,
  "worktree-claim": worktreeClaim,
  "worktree-heartbeat": worktreeHeartbeat,
  "worktree-heartbeat-ack": worktreeHeartbeatAck,
  "worktree-registration": worktreeRegistration,
  "worktree-release": worktreeRelease,
} as const;

export type SchemaName = keyof typeof validators;
export type Validator = (typeof validators)[SchemaName];
