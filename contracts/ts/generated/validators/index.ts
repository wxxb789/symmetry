import { approvalRequest } from "./approval-request.ts";
import { approveToolRequest } from "./approve-tool-request.ts";
import { archiveDreamReceipt } from "./archive-dream-receipt.ts";
import { archiveDreamRequest } from "./archive-dream-request.ts";
import { archiveIngestRequest } from "./archive-ingest-request.ts";
import { archiveIngestResponse } from "./archive-ingest-response.ts";
import { archiveMemoryNoteList } from "./archive-memory-note-list.ts";
import { archiveMemoryNoteRevisionView } from "./archive-memory-note-revision-view.ts";
import { archiveMemoryNoteSummary } from "./archive-memory-note-summary.ts";
import { archiveMutationRequest } from "./archive-mutation-request.ts";
import { archiveQuarantineReceipt } from "./archive-quarantine-receipt.ts";
import { archiveQuarantineRequest } from "./archive-quarantine-request.ts";
import { archiveSearchReceipt } from "./archive-search-receipt.ts";
import { archiveSearchRequest } from "./archive-search-request.ts";
import { archiveSupersedeNoteView } from "./archive-supersede-note-view.ts";
import { archiveTurn } from "./archive-turn.ts";
import { artifactPinRequest } from "./artifact-pin-request.ts";
import { authConfig } from "./auth-config.ts";
import { authSession } from "./auth-session.ts";
import { bindWorktreeReceipt } from "./bind-worktree-receipt.ts";
import { bindWorktreeRequest } from "./bind-worktree-request.ts";
import { createTaskRequest } from "./create-task-request.ts";
import { cutoverActiveRelayTransferResidual } from "./cutover-active-relay-transfer-residual.ts";
import { cutoverActiveRunResidual } from "./cutover-active-run-residual.ts";
import { cutoverActiveSwitchResidual } from "./cutover-active-switch-residual.ts";
import { cutoverAffectedFleetInventory } from "./cutover-affected-fleet-inventory.ts";
import { cutoverAffectedInstance } from "./cutover-affected-instance.ts";
import { cutoverDrainStatus } from "./cutover-drain-status.ts";
import { cutoverEnterDrainRequest } from "./cutover-enter-drain-request.ts";
import { cutoverExitDrainRequest } from "./cutover-exit-drain-request.ts";
import { cutoverPausingTaskResidual } from "./cutover-pausing-task-residual.ts";
import { cutoverResiduals } from "./cutover-residuals.ts";
import { cutoverUnsettledGddIntentResidual } from "./cutover-unsettled-gdd-intent-residual.ts";
import { cutoverUnsettledPrReviewResidual } from "./cutover-unsettled-pr-review-residual.ts";
import { cutoverWorktreeClaimResidual } from "./cutover-worktree-claim-residual.ts";
import { diffProjectionRequest } from "./diff-projection-request.ts";
import { driverCommand } from "./driver-command.ts";
import { enrollRequest } from "./enroll-request.ts";
import { enrollResponse } from "./enroll-response.ts";
import { errorCode } from "./error-code.ts";
import { executionMode } from "./execution-mode.ts";
import { fleetJoinReply } from "./fleet-join-reply.ts";
import { fleetPresenceDiff } from "./fleet-presence-diff.ts";
import { fleetPresenceMeta } from "./fleet-presence-meta.ts";
import { fleetPresenceState } from "./fleet-presence-state.ts";
import { gddAdmittedIntentView } from "./gdd-admitted-intent-view.ts";
import { gddControlAction } from "./gdd-control-action.ts";
import { gddCreatedIntentView } from "./gdd-created-intent-view.ts";
import { gddEffectReceipt } from "./gdd-effect-receipt.ts";
import { gddFreezeSubjectRequest } from "./gdd-freeze-subject-request.ts";
import { gddFreezeSubjectView } from "./gdd-freeze-subject-view.ts";
import { gddHumanGrantRequest } from "./gdd-human-grant-request.ts";
import { gddHumanGrantView } from "./gdd-human-grant-view.ts";
import { gddIntentAdmit } from "./gdd-intent-admit.ts";
import { gddIntentCreate } from "./gdd-intent-create.ts";
import { gddPendingIntentsView } from "./gdd-pending-intents-view.ts";
import { gddPendingStageRequestsView } from "./gdd-pending-stage-requests-view.ts";
import { gddPublicationDestination } from "./gdd-publication-destination.ts";
import { gddPublicationResult } from "./gdd-publication-result.ts";
import { gddReconciledIntentView } from "./gdd-reconciled-intent-view.ts";
import { gddStageIntent } from "./gdd-stage-intent.ts";
import { gddStageIntentView } from "./gdd-stage-intent-view.ts";
import { gddStageRequestView } from "./gdd-stage-request-view.ts";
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
import { healthStatus } from "./health-status.ts";
import { instancePosterAuthorizationView } from "./instance-poster-authorization-view.ts";
import { instanceRevokeRequest } from "./instance-revoke-request.ts";
import { instanceVcsCustodyView } from "./instance-vcs-custody-view.ts";
import { loginSessionRequest } from "./login-session-request.ts";
import { loginStartRequest } from "./login-start-request.ts";
import { loginStartResponse } from "./login-start-response.ts";
import { looseGitOid } from "./loose-git-oid.ts";
import { mcpRequest } from "./mcp-request.ts";
import { mcpResponse } from "./mcp-response.ts";
import { noLaunchStop } from "./no-launch-stop.ts";
import { operationAck } from "./operation-ack.ts";
import { pauseTakeoverRequest } from "./pause-takeover-request.ts";
import { phoenixFrameTuple } from "./phoenix-frame-tuple.ts";
import { pinMemoryNoteRequest } from "./pin-memory-note-request.ts";
import { portalActiveRun } from "./portal-active-run.ts";
import { portalAllowedActions } from "./portal-allowed-actions.ts";
import { portalArchiveSessionsView } from "./portal-archive-sessions-view.ts";
import { portalBoardView } from "./portal-board-view.ts";
import { portalCreatedTaskView } from "./portal-created-task-view.ts";
import { portalFleetView } from "./portal-fleet-view.ts";
import { portalInboxCounts } from "./portal-inbox-counts.ts";
import { portalInboxView } from "./portal-inbox-view.ts";
import { portalMemoryNoteRevisionsView } from "./portal-memory-note-revisions-view.ts";
import { portalMemoryNotesView } from "./portal-memory-notes-view.ts";
import { portalMemoryPinView } from "./portal-memory-pin-view.ts";
import { portalOwnedInstance } from "./portal-owned-instance.ts";
import { portalPendingApproval } from "./portal-pending-approval.ts";
import { portalProjectRef } from "./portal-project-ref.ts";
import { portalRegisteredWorktree } from "./portal-registered-worktree.ts";
import { portalRelayInviteReceipt } from "./portal-relay-invite-receipt.ts";
import { portalRelayTransferSummary } from "./portal-relay-transfer-summary.ts";
import { portalSessionTurnsView } from "./portal-session-turns-view.ts";
import { portalTaskStateView } from "./portal-task-state-view.ts";
import { portalTaskView } from "./portal-task-view.ts";
import { portalTeammate } from "./portal-teammate.ts";
import { portalWorkroomOverviewView } from "./portal-workroom-overview-view.ts";
import { portalWorkroomSummary } from "./portal-workroom-summary.ts";
import { postMessageRequest } from "./post-message-request.ts";
import { posterAuthorizationRequest } from "./poster-authorization-request.ts";
import { prReviewAdmitReceipt } from "./pr-review-admit-receipt.ts";
import { prReviewAdmitRequest } from "./pr-review-admit-request.ts";
import { prReviewPacket } from "./pr-review-packet.ts";
import { prReviewPendingRequest } from "./pr-review-pending-request.ts";
import { prReviewPendingView } from "./pr-review-pending-view.ts";
import { prReviewReceiptAck } from "./pr-review-receipt-ack.ts";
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
import { roomEvent } from "./room-event.ts";
import { roomEventFramePayload } from "./room-event-frame-payload.ts";
import { roomHeldDraftRequest } from "./room-held-draft-request.ts";
import { roomMessageRequest } from "./room-message-request.ts";
import { roomStateUpdated } from "./room-state-updated.ts";
import { runApprovalReceipt } from "./run-approval-receipt.ts";
import { runChunk } from "./run-chunk.ts";
import { runCommand } from "./run-command.ts";
import { runCommandAck } from "./run-command-ack.ts";
import { runCommandFramePayload } from "./run-command-frame-payload.ts";
import { runDriverReceipt } from "./run-driver-receipt.ts";
import { runFence } from "./run-fence.ts";
import { runFenceFields } from "./run-fence-fields.ts";
import { runFenceTuple } from "./run-fence-tuple.ts";
import { runGddControlReceipt } from "./run-gdd-control-receipt.ts";
import { runHeldDraftReceipt } from "./run-held-draft-receipt.ts";
import { runProgressReceipt } from "./run-progress-receipt.ts";
import { runProgressRequest } from "./run-progress-request.ts";
import { runRoomMessageReceipt } from "./run-room-message-receipt.ts";
import { runStartTurnReceipt } from "./run-start-turn-receipt.ts";
import { runSteerAppliedReceipt } from "./run-steer-applied-receipt.ts";
import { runSteerUnappliedReceipt } from "./run-steer-unapplied-receipt.ts";
import { runTokenDelta } from "./run-token-delta.ts";
import { runTurnEnded } from "./run-turn-ended.ts";
import { runTurnStartedBroadcast } from "./run-turn-started-broadcast.ts";
import { sessionCheckinRequest } from "./session-checkin-request.ts";
import { sha256Hex } from "./sha256-hex.ts";
import { startTurnRequest } from "./start-turn-request.ts";
import { steerAppliedRequest } from "./steer-applied-request.ts";
import { steerUnappliedRequest } from "./steer-unapplied-request.ts";
import { stopProof } from "./stop-proof.ts";
import { switchAgentRequest } from "./switch-agent-request.ts";
import { switchCompletion } from "./switch-completion.ts";
import { switchResumedRequest } from "./switch-resumed-request.ts";
import { taskArtifactPinReceipt } from "./task-artifact-pin-receipt.ts";
import { taskRelayStageReceipt } from "./task-relay-stage-receipt.ts";
import { taskSwitchReceipt } from "./task-switch-receipt.ts";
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
import { webhookAck } from "./webhook-ack.ts";
import { webhookEnvelope } from "./webhook-envelope.ts";
import { wireError } from "./wire-error.ts";
import { workroomAdmitReceipt } from "./workroom-admit-receipt.ts";
import { workroomAdmitRequest } from "./workroom-admit-request.ts";
import { workroomApprovalReply } from "./workroom-approval-reply.ts";
import { workroomChunkReply } from "./workroom-chunk-reply.ts";
import { workroomCommandAckReply } from "./workroom-command-ack-reply.ts";
import { workroomCommandList } from "./workroom-command-list.ts";
import { workroomDiffProjectionReceipt } from "./workroom-diff-projection-receipt.ts";
import { workroomEventsPage } from "./workroom-events-page.ts";
import { workroomInboxItem } from "./workroom-inbox-item.ts";
import { workroomInboxItems } from "./workroom-inbox-items.ts";
import { workroomJoin } from "./workroom-join.ts";
import { workroomJoinRequest } from "./workroom-join-request.ts";
import { workroomLiveFrame } from "./workroom-live-frame.ts";
import { workroomMutationAck } from "./workroom-mutation-ack.ts";
import { workroomPlanReply } from "./workroom-plan-reply.ts";
import { workroomPullCommandsRequest } from "./workroom-pull-commands-request.ts";
import { workroomPullEventsRequest } from "./workroom-pull-events-request.ts";
import { workroomRedactReceipt } from "./workroom-redact-receipt.ts";
import { workroomRelayCompleteReceipt } from "./workroom-relay-complete-receipt.ts";
import { workroomRelayConsentReceipt } from "./workroom-relay-consent-receipt.ts";
import { workroomRelayReconcileReceipt } from "./workroom-relay-reconcile-receipt.ts";
import { workroomRelayReserveReceipt } from "./workroom-relay-reserve-receipt.ts";
import { workroomRelayTransferView } from "./workroom-relay-transfer-view.ts";
import { workroomSwitchCompletionReceipt } from "./workroom-switch-completion-receipt.ts";
import { workroomSwitchHandoff } from "./workroom-switch-handoff.ts";
import { workroomSwitchResumedReceipt } from "./workroom-switch-resumed-receipt.ts";
import { workroomThreadSubscription } from "./workroom-thread-subscription.ts";
import { workroomThreadSummary } from "./workroom-thread-summary.ts";
import { worktreeAck } from "./worktree-ack.ts";
import { worktreeHeartbeat } from "./worktree-heartbeat.ts";
import { worktreeHeartbeatAck } from "./worktree-heartbeat-ack.ts";
import { worktreeRegistration } from "./worktree-registration.ts";
import { worktreeRelease } from "./worktree-release.ts";

export const validators = {
  "approval-request": approvalRequest,
  "approve-tool-request": approveToolRequest,
  "archive-dream-receipt": archiveDreamReceipt,
  "archive-dream-request": archiveDreamRequest,
  "archive-ingest-request": archiveIngestRequest,
  "archive-ingest-response": archiveIngestResponse,
  "archive-memory-note-list": archiveMemoryNoteList,
  "archive-memory-note-revision-view": archiveMemoryNoteRevisionView,
  "archive-memory-note-summary": archiveMemoryNoteSummary,
  "archive-mutation-request": archiveMutationRequest,
  "archive-quarantine-receipt": archiveQuarantineReceipt,
  "archive-quarantine-request": archiveQuarantineRequest,
  "archive-search-receipt": archiveSearchReceipt,
  "archive-search-request": archiveSearchRequest,
  "archive-supersede-note-view": archiveSupersedeNoteView,
  "archive-turn": archiveTurn,
  "artifact-pin-request": artifactPinRequest,
  "auth-config": authConfig,
  "auth-session": authSession,
  "bind-worktree-receipt": bindWorktreeReceipt,
  "bind-worktree-request": bindWorktreeRequest,
  "create-task-request": createTaskRequest,
  "cutover-active-relay-transfer-residual": cutoverActiveRelayTransferResidual,
  "cutover-active-run-residual": cutoverActiveRunResidual,
  "cutover-active-switch-residual": cutoverActiveSwitchResidual,
  "cutover-affected-fleet-inventory": cutoverAffectedFleetInventory,
  "cutover-affected-instance": cutoverAffectedInstance,
  "cutover-drain-status": cutoverDrainStatus,
  "cutover-enter-drain-request": cutoverEnterDrainRequest,
  "cutover-exit-drain-request": cutoverExitDrainRequest,
  "cutover-pausing-task-residual": cutoverPausingTaskResidual,
  "cutover-residuals": cutoverResiduals,
  "cutover-unsettled-gdd-intent-residual": cutoverUnsettledGddIntentResidual,
  "cutover-unsettled-pr-review-residual": cutoverUnsettledPrReviewResidual,
  "cutover-worktree-claim-residual": cutoverWorktreeClaimResidual,
  "diff-projection-request": diffProjectionRequest,
  "driver-command": driverCommand,
  "enroll-request": enrollRequest,
  "enroll-response": enrollResponse,
  "error-code": errorCode,
  "execution-mode": executionMode,
  "fleet-join-reply": fleetJoinReply,
  "fleet-presence-diff": fleetPresenceDiff,
  "fleet-presence-meta": fleetPresenceMeta,
  "fleet-presence-state": fleetPresenceState,
  "gdd-admitted-intent-view": gddAdmittedIntentView,
  "gdd-control-action": gddControlAction,
  "gdd-created-intent-view": gddCreatedIntentView,
  "gdd-effect-receipt": gddEffectReceipt,
  "gdd-freeze-subject-request": gddFreezeSubjectRequest,
  "gdd-freeze-subject-view": gddFreezeSubjectView,
  "gdd-human-grant-request": gddHumanGrantRequest,
  "gdd-human-grant-view": gddHumanGrantView,
  "gdd-intent-admit": gddIntentAdmit,
  "gdd-intent-create": gddIntentCreate,
  "gdd-pending-intents-view": gddPendingIntentsView,
  "gdd-pending-stage-requests-view": gddPendingStageRequestsView,
  "gdd-publication-destination": gddPublicationDestination,
  "gdd-publication-result": gddPublicationResult,
  "gdd-reconciled-intent-view": gddReconciledIntentView,
  "gdd-stage-intent": gddStageIntent,
  "gdd-stage-intent-view": gddStageIntentView,
  "gdd-stage-request-view": gddStageRequestView,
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
  "health-status": healthStatus,
  "instance-poster-authorization-view": instancePosterAuthorizationView,
  "instance-revoke-request": instanceRevokeRequest,
  "instance-vcs-custody-view": instanceVcsCustodyView,
  "login-session-request": loginSessionRequest,
  "login-start-request": loginStartRequest,
  "login-start-response": loginStartResponse,
  "loose-git-oid": looseGitOid,
  "mcp-request": mcpRequest,
  "mcp-response": mcpResponse,
  "no-launch-stop": noLaunchStop,
  "operation-ack": operationAck,
  "pause-takeover-request": pauseTakeoverRequest,
  "phoenix-frame-tuple": phoenixFrameTuple,
  "pin-memory-note-request": pinMemoryNoteRequest,
  "portal-active-run": portalActiveRun,
  "portal-allowed-actions": portalAllowedActions,
  "portal-archive-sessions-view": portalArchiveSessionsView,
  "portal-board-view": portalBoardView,
  "portal-created-task-view": portalCreatedTaskView,
  "portal-fleet-view": portalFleetView,
  "portal-inbox-counts": portalInboxCounts,
  "portal-inbox-view": portalInboxView,
  "portal-memory-note-revisions-view": portalMemoryNoteRevisionsView,
  "portal-memory-notes-view": portalMemoryNotesView,
  "portal-memory-pin-view": portalMemoryPinView,
  "portal-owned-instance": portalOwnedInstance,
  "portal-pending-approval": portalPendingApproval,
  "portal-project-ref": portalProjectRef,
  "portal-registered-worktree": portalRegisteredWorktree,
  "portal-relay-invite-receipt": portalRelayInviteReceipt,
  "portal-relay-transfer-summary": portalRelayTransferSummary,
  "portal-session-turns-view": portalSessionTurnsView,
  "portal-task-state-view": portalTaskStateView,
  "portal-task-view": portalTaskView,
  "portal-teammate": portalTeammate,
  "portal-workroom-overview-view": portalWorkroomOverviewView,
  "portal-workroom-summary": portalWorkroomSummary,
  "post-message-request": postMessageRequest,
  "poster-authorization-request": posterAuthorizationRequest,
  "pr-review-admit-receipt": prReviewAdmitReceipt,
  "pr-review-admit-request": prReviewAdmitRequest,
  "pr-review-packet": prReviewPacket,
  "pr-review-pending-request": prReviewPendingRequest,
  "pr-review-pending-view": prReviewPendingView,
  "pr-review-receipt-ack": prReviewReceiptAck,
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
  "room-event": roomEvent,
  "room-event-frame-payload": roomEventFramePayload,
  "room-held-draft-request": roomHeldDraftRequest,
  "room-message-request": roomMessageRequest,
  "room-state-updated": roomStateUpdated,
  "run-approval-receipt": runApprovalReceipt,
  "run-chunk": runChunk,
  "run-command": runCommand,
  "run-command-ack": runCommandAck,
  "run-command-frame-payload": runCommandFramePayload,
  "run-driver-receipt": runDriverReceipt,
  "run-fence": runFence,
  "run-fence-fields": runFenceFields,
  "run-fence-tuple": runFenceTuple,
  "run-gdd-control-receipt": runGddControlReceipt,
  "run-held-draft-receipt": runHeldDraftReceipt,
  "run-progress-receipt": runProgressReceipt,
  "run-progress-request": runProgressRequest,
  "run-room-message-receipt": runRoomMessageReceipt,
  "run-start-turn-receipt": runStartTurnReceipt,
  "run-steer-applied-receipt": runSteerAppliedReceipt,
  "run-steer-unapplied-receipt": runSteerUnappliedReceipt,
  "run-token-delta": runTokenDelta,
  "run-turn-ended": runTurnEnded,
  "run-turn-started-broadcast": runTurnStartedBroadcast,
  "session-checkin-request": sessionCheckinRequest,
  "sha256-hex": sha256Hex,
  "start-turn-request": startTurnRequest,
  "steer-applied-request": steerAppliedRequest,
  "steer-unapplied-request": steerUnappliedRequest,
  "stop-proof": stopProof,
  "switch-agent-request": switchAgentRequest,
  "switch-completion": switchCompletion,
  "switch-resumed-request": switchResumedRequest,
  "task-artifact-pin-receipt": taskArtifactPinReceipt,
  "task-relay-stage-receipt": taskRelayStageReceipt,
  "task-switch-receipt": taskSwitchReceipt,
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
  "webhook-ack": webhookAck,
  "webhook-envelope": webhookEnvelope,
  "wire-error": wireError,
  "workroom-admit-receipt": workroomAdmitReceipt,
  "workroom-admit-request": workroomAdmitRequest,
  "workroom-approval-reply": workroomApprovalReply,
  "workroom-chunk-reply": workroomChunkReply,
  "workroom-command-ack-reply": workroomCommandAckReply,
  "workroom-command-list": workroomCommandList,
  "workroom-diff-projection-receipt": workroomDiffProjectionReceipt,
  "workroom-events-page": workroomEventsPage,
  "workroom-inbox-item": workroomInboxItem,
  "workroom-inbox-items": workroomInboxItems,
  "workroom-join": workroomJoin,
  "workroom-join-request": workroomJoinRequest,
  "workroom-live-frame": workroomLiveFrame,
  "workroom-mutation-ack": workroomMutationAck,
  "workroom-plan-reply": workroomPlanReply,
  "workroom-pull-commands-request": workroomPullCommandsRequest,
  "workroom-pull-events-request": workroomPullEventsRequest,
  "workroom-redact-receipt": workroomRedactReceipt,
  "workroom-relay-complete-receipt": workroomRelayCompleteReceipt,
  "workroom-relay-consent-receipt": workroomRelayConsentReceipt,
  "workroom-relay-reconcile-receipt": workroomRelayReconcileReceipt,
  "workroom-relay-reserve-receipt": workroomRelayReserveReceipt,
  "workroom-relay-transfer-view": workroomRelayTransferView,
  "workroom-switch-completion-receipt": workroomSwitchCompletionReceipt,
  "workroom-switch-handoff": workroomSwitchHandoff,
  "workroom-switch-resumed-receipt": workroomSwitchResumedReceipt,
  "workroom-thread-subscription": workroomThreadSubscription,
  "workroom-thread-summary": workroomThreadSummary,
  "worktree-ack": worktreeAck,
  "worktree-heartbeat": worktreeHeartbeat,
  "worktree-heartbeat-ack": worktreeHeartbeatAck,
  "worktree-registration": worktreeRegistration,
  "worktree-release": worktreeRelease,
} as const;

export type SchemaName = keyof typeof validators;
export type Validator = (typeof validators)[SchemaName];
