export type paths = {
    readonly "/api/v2/archive/dreaming/{project_id}": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Archive_dreamArchive"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/archive/ingest": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Archive_ingestArchive"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/archive/memory-notes": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Archive_listArchiveMemoryNotes"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/archive/memory-notes/{note_id}/edit": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Archive_editMemoryNote"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/archive/memory-notes/{note_id}/supersede": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Archive_supersedeMemoryNote"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/archive/memory-revisions/{revision_id}/approve": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Archive_approveMemoryRevision"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/archive/memory-revisions/{revision_id}/reject": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Archive_rejectMemoryRevision"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/archive/quarantine": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Archive_quarantineArchive"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/archive/search": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Archive_searchArchive"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/auth/config": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Auth_authConfig"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/cutover/drain": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Cutover_showCutoverDrain"];
        readonly put?: never;
        readonly post: operations["Cutover_enterCutoverDrain"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/cutover/drain/exit": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Cutover_exitCutoverDrain"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/cutover/inventory": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Cutover_getCutoverFleetInventory"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/gdd/intents": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Gdd_createGddIntent"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/gdd/intents/{intent_id}/admit": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Gdd_admitGddIntent"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/gdd/intents/{intent_id}/reconcile": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Gdd_reconcileGddIntent"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/gdd/intents/pending": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Gdd_pendingGddIntents"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/gdd/runs/{run_id}/freeze-subject": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Gdd_freezeGddSubject"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/gdd/stage-requests/pending": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Gdd_pendingGddStageRequests"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/harness/bundles": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Harness_publishHarnessBundle"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/harness/merge-proposals/{proposal_id}/consent": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Harness_consentHarnessProposal"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/inbox": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Workrooms_listInbox"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/credentials/{name}": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Instances_showCredential"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/harness/approvals": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Harness_harnessApprovals"];
        readonly put?: never;
        readonly post: operations["Harness_approveHarnessArtifact"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/harness/bundle": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Harness_currentHarnessBundle"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/harness/drift": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Harness_harnessDrift"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/harness/merge-proposals": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Harness_submitHarnessProposal"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/harness/merge-proposals/{proposal_id}": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Harness_harnessProposalStatus"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/harness/merge-proposals/{proposal_id}/applied": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Harness_harnessProposalApplied"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/harness/merge-proposals/{proposal_id}/release-admission": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Harness_harnessProposalReleaseAdmission"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/heartbeat": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Instances_worktreeHeartbeat"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/poster-authorization": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Instances_authorizePoster"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/re-enroll": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Auth_reEnrollInstance"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/revoke": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Instances_revokeInstance"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/vcs-custody-attestation": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Instances_attestVcsCustody"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/worktree-claims": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Instances_claimWorktree"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/worktree-claims/release": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Instances_releaseWorktree"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/{instance_id}/worktrees/{local_worktree_id}": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put: operations["Instances_registerWorktree"];
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/instances/enroll": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Auth_enrollInstance"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/pr-reviews/{request_id}/admit": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Gdd_admitPrReview"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/pr-reviews/pending": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Gdd_pendingPrReviews"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/recall-tokens": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Auth_createRecallToken"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/receipts/effects/{action_key}": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put: operations["Gdd_recordEffectReceipt"];
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/receipts/pr-reviews/{action_key}": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put: operations["Gdd_recordPrReviewReceipt"];
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/receipts/stop-proof/{switch_id}": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put: operations["Gdd_recordStopProof"];
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/receipts/switch-completion/{switch_id}": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put: operations["Workrooms_completeSwitch"];
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/relay-transfers/{transfer_id}": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Workrooms_showRelayTransfer"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/relay-transfers/{transfer_id}/complete": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Workrooms_completeRelayTransfer"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/relay-transfers/{transfer_id}/consent": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Workrooms_consentRelayTransfer"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/relay-transfers/{transfer_id}/reconcile": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Workrooms_reconcileRelayTransfer"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/relay-transfers/{transfer_id}/reserve": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Workrooms_reserveRelayTransfer"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/runs/{run_id}/approvals": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Runs_requestApproval"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/runs/{run_id}/progress": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Runs_recordProgress"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/runs/{run_id}/room-held-drafts": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Runs_holdRoomDraft"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/runs/{run_id}/room-messages": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Runs_publishRoomMessage"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/runs/{run_id}/steer/{command_id}/applied": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put: operations["Runs_steerApplied"];
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/runs/{run_id}/steer/{command_id}/unapplied": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put: operations["Runs_steerUnapplied"];
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/runs/{run_id}/terminal/{transition_id}": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put: operations["Runs_settleTerminal"];
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/runs/{run_id}/turns": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Runs_startTurn"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/switches/{switch_id}": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Workrooms_showSwitchHandoff"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/switches/{switch_id}/resumed": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put: operations["Workrooms_recordSwitchResumed"];
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/tasks/{task_id}/artifacts": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Tasks_pinArtifact"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/tasks/{task_id}/bind": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Tasks_bindTaskWorktree"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/tasks/{task_id}/diff": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put: operations["Tasks_updateDiffProjection"];
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/tasks/{task_id}/driver": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Tasks_takeDriver"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/tasks/{task_id}/gdd": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Tasks_gddControl"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/tasks/{task_id}/gdd/human-grants": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Tasks_gddHumanGrant"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/tasks/{task_id}/pause-takeover": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Tasks_pauseTakeover"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/tasks/{task_id}/relay-transfers": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Tasks_stageRelayTransfer"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/tasks/{task_id}/switch": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Tasks_switchAgent"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/webhooks/azure-devops": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Webhooks_azureDevOpsWebhook"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/webhooks/github": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Webhooks_githubWebhook"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/workrooms/{workroom_id}/admit": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Workrooms_admitNextRun"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/workrooms/{workroom_id}/events": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Workrooms_listWorkroomEvents"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/workrooms/{workroom_id}/events/{seq}/redact": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Workrooms_redactRoomEvent"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/workrooms/{workroom_id}/threads/{thread_id}/subscribe": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Workrooms_subscribeThread"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/api/v2/workrooms/{workroom_id}/threads/{thread_id}/summarize": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Workrooms_summarizeThread"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/healthz": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Health_healthz"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/healthz/live": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Health_livez"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/healthz/ready": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Health_readyz"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/mcp/symmetry": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Mcp_mcpSymmetry"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Shell_portalShell"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/{path}": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Shell_portalCatchAll"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/archive/memory-notes": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Portal_portalMemoryNotes"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/archive/memory-notes/{note_id}/pin": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Portal_portalPinMemoryNote"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/archive/memory-notes/{note_id}/revisions": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Portal_portalMemoryNoteRevisions"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/archive/sessions": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Portal_portalArchiveSessions"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/archive/sessions/{session_id}/turns": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Portal_portalSessionTurns"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/auth/dev-login": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Auth_devLogin"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/auth/login/start": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Auth_loginStart"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/auth/session": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Auth_loginSession"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/board": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Portal_portalBoard"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/fleet": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Portal_portalFleet"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/inbox": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Portal_portalInbox"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/instances/{instance_id}/harness/drift": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Harness_userHarnessDrift"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/logout": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Auth_logout"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/session": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Auth_showSession"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/tasks": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Tasks_createTask"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/tasks/{task_id}/state": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put: operations["Tasks_updateTaskState"];
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/workrooms/{workroom_id}/overview": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Portal_workroomOverview"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/workrooms/{workroom_id}/relay-invite": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Portal_relayInvite"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/api/ws-grant": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get?: never;
        readonly put?: never;
        readonly post: operations["Auth_createWsGrant"];
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
    readonly "/portal/auth/callback": {
        readonly parameters: {
            readonly query?: never;
            readonly header?: never;
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly get: operations["Shell_portalAuthCallback"];
        readonly put?: never;
        readonly post?: never;
        readonly delete?: never;
        readonly options?: never;
        readonly head?: never;
        readonly patch?: never;
        readonly trace?: never;
    };
};
export type webhooks = Record<string, never>;
export type components = {
    schemas: {
        readonly ApprovalPayload: {
            readonly command?: string;
            readonly summary?: string;
            readonly tool?: string;
            readonly tool_name?: string;
        };
        readonly ApprovalRequest: {
            readonly approval_id: string;
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            readonly payload: components["schemas"]["ApprovalPayload"];
            /** Format: int64 */
            readonly runtime_epoch: number;
            readonly turn_id: string;
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly ApproveToolRequest: {
            readonly approval_request_id: components["schemas"]["Uuid"];
            readonly client_command_id: string;
            /** @enum {string} */
            readonly decision: "approved" | "rejected";
        };
        readonly ArchiveDreamReceipt: {
            readonly job_id: string | number;
            readonly project_id: components["schemas"]["Uuid"];
        };
        readonly ArchiveDreamRequest: {
            readonly reason?: string;
        };
        readonly ArchiveIngestRequest: {
            readonly batch_id: components["schemas"]["Uuid"];
            readonly instance_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.archive_ingest_request";
            readonly sessions: readonly components["schemas"]["ArchiveIngestRequestSessionsItemValue"][];
        };
        readonly ArchiveIngestRequestSessionsItemValue: {
            readonly git_branch?: string;
            readonly harness_kind: components["schemas"]["HarnessKind"];
            readonly head_oid?: components["schemas"]["GitOid"];
            readonly last_activity_at: components["schemas"]["Timestamp"];
            readonly native_session_id: string;
            /** @enum {string} */
            readonly origin: "symmetry_run" | "local_adhoc";
            /** @enum {string} */
            readonly outcome?: "active" | "succeeded" | "failed" | "aborted" | "unknown";
            readonly repository_slug?: string;
            readonly run_id?: components["schemas"]["Uuid"];
            readonly seeded_from_harness_kind?: components["schemas"]["HarnessKind"];
            /** Format: int64 */
            readonly seeded_from_incarnation_seq?: number;
            readonly seeded_from_session_id?: string;
            /** Format: int64 */
            readonly seeded_up_to_turn_seq?: number;
            readonly started_at: components["schemas"]["Timestamp"];
            readonly turns: readonly components["schemas"]["ArchiveIngestRequestSessionsItemValueTurnsItemValue"][];
        };
        readonly ArchiveIngestRequestSessionsItemValueTurnsItemValue: {
            readonly content_sha256: components["schemas"]["Sha256Hex"];
            readonly content_text: string;
            readonly content_truncated?: boolean;
            /** Format: int64 */
            readonly cost_microusd?: number;
            readonly files_touched?: readonly string[];
            /** Format: int64 */
            readonly incarnation_seq: number;
            /** Format: int64 */
            readonly input_tokens?: number;
            readonly is_imported_seed?: boolean;
            readonly model?: string;
            readonly native_entry_id?: string;
            readonly occurred_at?: components["schemas"]["Timestamp"];
            /** Format: int64 */
            readonly omitted_bytes?: number;
            /** Format: int64 */
            readonly output_tokens?: number;
            readonly parent_entry_id?: string;
            /** @enum {string} */
            readonly role: "user" | "assistant" | "tool_call" | "tool_result" | "compaction";
            readonly structured_payload?: unknown;
            readonly tool_name?: string;
            /** Format: int64 */
            readonly turn_seq: number;
        };
        readonly ArchiveIngestResponse: {
            readonly batch_id: components["schemas"]["Uuid"];
            readonly replayed?: boolean;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.archive_ingest_response";
            readonly sessions: readonly components["schemas"]["ArchiveIngestResponseSessionsItemValue"][];
        };
        readonly ArchiveIngestResponseSessionsItemValue: {
            readonly harness_kind: components["schemas"]["HarnessKind"];
            /** Format: int64 */
            readonly incarnation_seq: number;
            readonly native_session_id: string;
            readonly session_id: components["schemas"]["Uuid"];
            readonly turns: readonly components["schemas"]["ArchiveIngestResponseSessionsItemValueTurnsItemValue"][];
        };
        readonly ArchiveIngestResponseSessionsItemValueTurnsItemValue: {
            /** Format: int64 */
            readonly incarnation_seq: number;
            readonly replayed: boolean;
            /** Format: int64 */
            readonly source_incarnation_seq: number;
            readonly turn_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly turn_seq: number;
        };
        readonly ArchiveMemoryNoteList: {
            readonly notes: readonly components["schemas"]["ArchiveMemoryNoteSummary"][];
        };
        readonly ArchiveMemoryNoteRevisionView: {
            /** @enum {string} */
            readonly disposition?: "approved" | "rejected";
            /** Format: int64 */
            readonly lock_version: number;
            readonly note_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly revision?: number;
            readonly revision_id: components["schemas"]["Uuid"];
            readonly state?: string;
        };
        readonly ArchiveMemoryNoteSummary: {
            readonly category: string | null;
            readonly disposition: string;
            readonly note_id: components["schemas"]["Uuid"];
            readonly revision_id: components["schemas"]["Uuid"];
            readonly slug: string | null;
            readonly state: string;
            readonly summary_line: string | null;
            readonly title: string | null;
        };
        readonly ArchiveMutationRequest: {
            readonly base_revision_id?: components["schemas"]["Uuid"];
            readonly body?: string;
            readonly body_markdown?: string;
            readonly by_note_id?: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly expected_disposition?: "proposed" | "approved" | "rejected" | "superseded";
            /** Format: int64 */
            readonly expected_lock_version?: number;
            readonly reason?: string;
            readonly summary_line?: string;
            readonly title?: string;
        };
        readonly ArchiveQuarantineReceipt: {
            readonly affected_sessions: readonly unknown[];
            readonly flagged_credential_ids: readonly unknown[];
            /** Format: int64 */
            readonly quarantined_turns: number;
            readonly redacted_revisions: readonly unknown[];
            /** Format: int64 */
            readonly revoked_lease_count: number;
            readonly rotation_flagged: boolean;
            readonly turn_ids: readonly unknown[];
        };
        readonly ArchiveQuarantineRequest: components["schemas"]["ArchiveQuarantineRequestTurnIds"] | components["schemas"]["ArchiveQuarantineRequestTurns"];
        readonly ArchiveQuarantineRequestCommon: {
            readonly credential_names?: readonly string[];
            readonly project_id?: components["schemas"]["Uuid"];
            readonly reason?: string;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.archive_quarantine_request";
        };
        readonly ArchiveQuarantineRequestTurnIds: {
            readonly credential_names?: readonly string[];
            readonly project_id?: components["schemas"]["Uuid"];
            readonly reason?: string;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.archive_quarantine_request";
            readonly turn_ids: readonly components["schemas"]["Uuid"][];
        };
        readonly ArchiveQuarantineRequestTurns: {
            readonly credential_names?: readonly string[];
            readonly project_id?: components["schemas"]["Uuid"];
            readonly reason?: string;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.archive_quarantine_request";
            readonly turns: readonly components["schemas"]["ArchiveQuarantineTurnTarget"][];
        };
        readonly ArchiveQuarantineTurnTarget: {
            readonly all_incarnations?: boolean;
            /** Format: int64 */
            readonly incarnation_seq?: number;
            readonly session_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly turn_seq: number;
        };
        readonly ArchiveSearchReceipt: {
            readonly next_cursor?: string | null;
            readonly scope: string;
            readonly truncated: boolean;
            readonly turns: readonly unknown[];
        };
        readonly ArchiveSearchRequest: {
            readonly author?: components["schemas"]["Uuid"];
            readonly branch?: string;
            readonly cursor?: string;
            readonly file_path?: string;
            readonly harness?: components["schemas"]["HarnessKind"];
            /** Format: int64 */
            readonly limit?: number;
            /** @enum {string} */
            readonly outcome?: "active" | "succeeded" | "failed" | "aborted" | "unknown";
            readonly project_id?: components["schemas"]["Uuid"];
            readonly query: string;
            readonly repository_slug?: string;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.archive_search_request";
            /** @enum {string} */
            readonly scope?: "recall" | "sessions" | "turns" | "memories";
            readonly since?: components["schemas"]["Timestamp"];
        };
        readonly ArchiveSupersedeNoteView: {
            /** Format: int64 */
            readonly lock_version: number;
            readonly note_id: components["schemas"]["Uuid"];
            readonly superseded_by_note_id: components["schemas"]["Uuid"];
        };
        readonly ArchiveTurn: {
            readonly content_text: string;
            readonly files_touched: readonly string[];
            /** Format: int64 */
            readonly incarnation_seq: number;
            readonly is_imported_seed?: boolean;
            readonly native_entry_id?: string;
            /** @enum {string} */
            readonly role: "user" | "assistant" | "tool_call" | "tool_result" | "compaction";
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.archive_turn";
            readonly session_id: components["schemas"]["Uuid"];
            readonly truncated: boolean;
            readonly turn_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly turn_seq: number;
        };
        readonly ArtifactPinRequest: {
            readonly artifact_key: string;
            readonly kind?: string;
            readonly metadata?: unknown;
            readonly sha256?: string | null;
            readonly title: string;
            readonly uri?: string | null;
        };
        readonly AuthConfig: {
            readonly authority_url: string;
            readonly browser_scopes: readonly components["schemas"]["AuthConfigBrowserScopesItemUnion"][];
            readonly client_id: components["schemas"]["Uuid"];
            readonly enroll_scope: string;
            readonly jwks_url?: string;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.auth_config";
            readonly tenant_id: components["schemas"]["Uuid"];
        };
        /** @enum {string} */
        readonly AuthConfigBrowserScopesItemUnion: "openid" | "profile" | "email";
        readonly AuthSession: {
            readonly csrf_token: string;
            readonly expires_at: components["schemas"]["Timestamp"];
            readonly group_revalidation_required?: boolean;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.auth_session";
            readonly user: components["schemas"]["AuthSessionUserValue"];
        };
        readonly AuthSessionUserValue: {
            readonly display_name: string;
            readonly email?: string;
            readonly id: components["schemas"]["Uuid"];
        };
        readonly BindWorktreeReceipt: {
            /** Format: int64 */
            readonly driver_revision: number;
            readonly host_instance_id: components["schemas"]["Uuid"];
            readonly local_worktree_id: components["schemas"]["Sha256Hex"];
            readonly replayed: boolean;
            readonly task_id: components["schemas"]["Uuid"];
            readonly worktree_id: components["schemas"]["Uuid"];
        };
        readonly BindWorktreeRequest: {
            readonly client_command_id?: string;
            /** Format: int64 */
            readonly expected_driver_revision: number;
            readonly instance_id: components["schemas"]["Uuid"];
            readonly local_worktree_id: components["schemas"]["Sha256Hex"];
        };
        readonly ChannelContract: {
            readonly fleet: {
                /** @enum {number} */
                readonly body_cap_bytes: 1048576;
                readonly control_events: {
                    /** @enum {string} */
                    readonly disconnect: "disconnect";
                };
                /** @enum {string} */
                readonly credential: "user_session|instance_token";
                /** @enum {string} */
                readonly idempotency: "none";
                readonly inbound: Record<string, never>;
                readonly join: components["schemas"]["WorkroomJoinRequest"];
                readonly join_reply: components["schemas"]["FleetJoinReply"];
                readonly outbound: {
                    readonly presence_diff: components["schemas"]["FleetPresenceDiff"];
                    readonly presence_state: components["schemas"]["FleetPresenceState"];
                };
                /** @enum {string} */
                readonly producer: "browser|daemon";
                readonly replies: {
                    readonly error: components["schemas"]["WireError"];
                    readonly join_reply: components["schemas"]["FleetJoinReply"];
                };
                /** @enum {string} */
                readonly topic: "fleet:*";
                readonly "x-idempotency-key": {
                    /** @enum {string} */
                    readonly phx_join: "no-durable-key";
                };
                readonly "x-transition": {
                    /** @enum {string} */
                    readonly phx_join: "fleet-join";
                };
            };
            readonly session: {
                /** @enum {number} */
                readonly body_cap_bytes: 1048576;
                readonly control_events: {
                    /** @enum {string} */
                    readonly disconnect: "session_disconnect";
                };
                /** @enum {string} */
                readonly credential: "user_session|instance_token|recall_mcp_token|run_token";
                /** @enum {string} */
                readonly idempotency: "none";
                readonly inbound: {
                    readonly checkin: components["schemas"]["SessionCheckinRequest"];
                };
                readonly join: components["schemas"]["WorkroomJoinRequest"];
                readonly outbound: Record<string, never>;
                /** @enum {string} */
                readonly producer: "browser|daemon|mcp";
                readonly replies: {
                    readonly error: components["schemas"]["WireError"];
                    readonly ok: components["schemas"]["OperationAck"];
                };
                /** @enum {string} */
                readonly topic: "session:*";
                readonly "x-idempotency-key": {
                    /** @enum {string} */
                    readonly checkin: "no-durable-key";
                    /** @enum {string} */
                    readonly phx_join: "no-durable-key";
                };
                readonly "x-transition": {
                    /** @enum {string} */
                    readonly checkin: "session-checkin";
                    /** @enum {string} */
                    readonly phx_join: "session-join";
                };
            };
            readonly workroom: {
                /** @enum {number} */
                readonly body_cap_bytes: 1048576;
                readonly control_events: {
                    /** @enum {string} */
                    readonly disconnect: "disconnect";
                };
                /** @enum {string} */
                readonly credential: "user_session|instance_token|run_token";
                /** @enum {string} */
                readonly idempotency: "client_command_id";
                readonly inbound: {
                    readonly approve_tool: components["schemas"]["ApproveToolRequest"];
                    readonly post_message: components["schemas"]["PostMessageRequest"];
                    readonly pull_commands: components["schemas"]["WorkroomPullCommandsRequest"];
                    readonly pull_events: components["schemas"]["WorkroomPullEventsRequest"];
                    readonly "run:chunk": components["schemas"]["RunChunk"];
                    readonly "run:command_ack": components["schemas"]["RunCommandAck"];
                    readonly update_plan_item: components["schemas"]["UpdatePlanItemRequest"];
                };
                readonly inbound_credentials: {
                    /** @enum {string} */
                    readonly approve_tool: "user_session";
                    /** @enum {string} */
                    readonly post_message: "user_session";
                    /** @enum {string} */
                    readonly pull_commands: "instance_token|run_token";
                    /** @enum {string} */
                    readonly pull_events: "user_session|instance_token|run_token";
                    /** @enum {string} */
                    readonly "run:chunk": "instance_token|run_token";
                    /** @enum {string} */
                    readonly "run:command_ack": "instance_token|run_token";
                    /** @enum {string} */
                    readonly update_plan_item: "user_session";
                };
                readonly inbound_producers: {
                    /** @enum {string} */
                    readonly approve_tool: "browser";
                    /** @enum {string} */
                    readonly post_message: "browser";
                    /** @enum {string} */
                    readonly pull_commands: "daemon";
                    /** @enum {string} */
                    readonly pull_events: "daemon";
                    /** @enum {string} */
                    readonly "run:chunk": "daemon";
                    /** @enum {string} */
                    readonly "run:command_ack": "daemon";
                    /** @enum {string} */
                    readonly update_plan_item: "browser";
                };
                readonly inbound_replies: {
                    readonly approve_tool: components["schemas"]["WorkroomApprovalReply"];
                    readonly post_message: components["schemas"]["WorkroomMutationAck"];
                    readonly pull_commands: components["schemas"]["WorkroomCommandList"];
                    readonly pull_events: components["schemas"]["WorkroomJoinResponse"];
                    readonly "run:chunk": components["schemas"]["WorkroomChunkReply"];
                    readonly "run:command_ack": components["schemas"]["WorkroomCommandAckReply"];
                    readonly update_plan_item: components["schemas"]["WorkroomPlanReply"];
                };
                readonly join: components["schemas"]["WorkroomJoinRequest"];
                readonly join_reply: components["schemas"]["WorkroomJoinResponse"];
                readonly outbound: {
                    readonly "room:event": components["schemas"]["RoomEvent"];
                    readonly "room:state_updated": components["schemas"]["RoomStateUpdated"];
                    readonly "run:command": components["schemas"]["RunCommandFramePayload"];
                    readonly "run:token_delta": components["schemas"]["RunTokenDelta"];
                    readonly "run:turn_ended": components["schemas"]["RunTurnEnded"];
                    readonly "run:turn_started": components["schemas"]["RunTurnStartedBroadcast"];
                };
                /** @enum {string} */
                readonly producer: "browser|daemon";
                readonly replies: {
                    readonly error: components["schemas"]["WireError"];
                    readonly join_reply: components["schemas"]["WorkroomJoinResponse"];
                };
                /** @enum {string} */
                readonly topic: "workroom:*";
                readonly "x-idempotency-key": {
                    /** @enum {string} */
                    readonly phx_join: "no-durable-key";
                    /** @enum {string} */
                    readonly pull_commands: "read-only";
                    /** @enum {string} */
                    readonly pull_events: "read-only";
                    /** @enum {string} */
                    readonly "run:chunk": "no-durable-key";
                    /** @enum {string} */
                    readonly "run:command_ack": "run_id,command_id,command_seq";
                };
                readonly "x-transition": {
                    /** @enum {string} */
                    readonly phx_join: "workroom-join";
                    /** @enum {string} */
                    readonly pull_commands: "pull-commands";
                    /** @enum {string} */
                    readonly pull_events: "pull-events";
                    /** @enum {string} */
                    readonly "run:chunk": "forward-preview";
                    /** @enum {string} */
                    readonly "run:command_ack": "ack-command-delivery";
                };
            };
        };
        readonly CreateTaskRequest: {
            readonly contract?: string;
            readonly default_agent_profile?: string;
            readonly project_id?: components["schemas"]["Uuid"];
            readonly title: string;
        };
        readonly CutoverActiveRelayTransferResidual: {
            readonly source_instance_id: components["schemas"]["Uuid"];
            readonly source_worktree_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly state: "reserved" | "rolling_back";
            readonly target_instance_id: components["schemas"]["Uuid"];
            readonly task_id: components["schemas"]["Uuid"];
            readonly transfer_id: components["schemas"]["Uuid"];
            readonly verified_target_worktree_id?: components["schemas"]["Uuid"] | null;
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly CutoverActiveRunResidual: {
            /** @enum {string} */
            readonly access_mode: "writer" | "readonly";
            readonly execution_request_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            readonly instance_id: components["schemas"]["Uuid"];
            readonly run_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly state: "claimed" | "running" | "stopping";
        };
        readonly CutoverActiveSwitchResidual: {
            readonly from_run_id: components["schemas"]["Uuid"];
            readonly handoff_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly state: "pending" | "stop_proven";
            readonly switch_id: components["schemas"]["Uuid"];
            readonly task_id: components["schemas"]["Uuid"];
            readonly to_run_id?: components["schemas"]["Uuid"] | null;
            readonly worktree_id: components["schemas"]["Uuid"];
        };
        readonly CutoverAffectedFleetInventory: {
            readonly control_drained: boolean;
            readonly drain: components["schemas"]["CutoverDrainStatus"];
            /** Format: int64 */
            readonly drain_epoch: number;
            readonly drain_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly instance_count: number;
            readonly instances: readonly components["schemas"]["CutoverAffectedInstance"][];
            readonly residuals: components["schemas"]["CutoverResiduals"];
            readonly revision: string;
        };
        readonly CutoverAffectedInstance: {
            readonly hostname: string;
            readonly instance_id: components["schemas"]["Uuid"];
            readonly instance_kind: string;
            readonly reasons: readonly ("revoked" | "unrevoked" | "worktree" | "worktree_claim" | "active_run" | "active_switch_handoff" | "pausing_task" | "active_relay_transfer" | "unsettled_gdd_intent" | "unsettled_pr_review")[];
            readonly revoked: boolean;
            readonly revoked_at?: components["schemas"]["Timestamp"] | null;
            readonly team_id: components["schemas"]["Uuid"];
        };
        readonly CutoverDrainStatus: {
            /** Format: int64 */
            readonly drain_epoch: number;
            readonly drain_id?: components["schemas"]["Uuid"] | null;
            readonly entered_at?: components["schemas"]["Timestamp"] | null;
            readonly entered_by_user_id?: components["schemas"]["Uuid"] | null;
            readonly exited_at?: components["schemas"]["Timestamp"] | null;
            readonly exited_by_user_id?: components["schemas"]["Uuid"] | null;
            readonly reason?: string | null;
            /** @enum {string} */
            readonly state: "inactive" | "draining";
            /** Format: int64 */
            readonly state_version: number;
            readonly updated_at?: components["schemas"]["Timestamp"] | null;
        };
        readonly CutoverEnterDrainRequest: {
            readonly reason?: string;
        };
        readonly CutoverExitDrainRequest: {
            readonly drain_id: components["schemas"]["Uuid"];
        };
        readonly CutoverPausingTaskResidual: {
            readonly host_instance_id?: components["schemas"]["Uuid"] | null;
            readonly pausing_until_stop_of_run_id: components["schemas"]["Uuid"];
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly CutoverResiduals: {
            readonly active_relay_transfers: readonly components["schemas"]["CutoverActiveRelayTransferResidual"][];
            readonly active_runs: readonly components["schemas"]["CutoverActiveRunResidual"][];
            readonly active_switch_handoffs: readonly components["schemas"]["CutoverActiveSwitchResidual"][];
            readonly pausing_tasks: readonly components["schemas"]["CutoverPausingTaskResidual"][];
            readonly unsettled_gdd_intents: readonly components["schemas"]["CutoverUnsettledGddIntentResidual"][];
            readonly unsettled_pr_reviews: readonly components["schemas"]["CutoverUnsettledPrReviewResidual"][];
            readonly worktree_claims: readonly components["schemas"]["CutoverWorktreeClaimResidual"][];
        };
        readonly CutoverUnsettledGddIntentResidual: {
            readonly action_key: string;
            readonly admitted_instance_id?: components["schemas"]["Uuid"] | null;
            readonly admitted_run_id?: components["schemas"]["Uuid"] | null;
            readonly intent_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly stage: "implement" | "simplify" | "review" | "gates" | "publish";
            /** @enum {string} */
            readonly state: "dispatch_admitted" | "running" | "potentially_issued" | "unknown_needs_readback";
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly CutoverUnsettledPrReviewResidual: {
            readonly action_key: string;
            readonly admitted_instance_id?: components["schemas"]["Uuid"] | null;
            readonly assigned_poster_instance_id?: components["schemas"]["Uuid"] | null;
            readonly request_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly state: "dispatch_admitted" | "potentially_issued" | "unknown_needs_readback";
            readonly task_id?: components["schemas"]["Uuid"] | null;
        };
        readonly CutoverWorktreeClaimResidual: {
            readonly active_switch_id?: components["schemas"]["Uuid"] | null;
            readonly fenced_until_stop_of_run_id?: components["schemas"]["Uuid"] | null;
            readonly instance_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly lock_version: number;
            readonly owner_run_id?: components["schemas"]["Uuid"] | null;
            readonly reasons: readonly ("owner_run" | "fenced_until_stop_of_run" | "active_switch")[];
            readonly worktree_id: components["schemas"]["Uuid"];
        };
        readonly DiffProjectionRequest: {
            readonly branch?: string;
            /** Format: int64 */
            readonly changed_paths?: number;
            readonly claim_id: components["schemas"]["Uuid"];
            readonly diff_stat?: string;
            readonly dirty?: boolean;
            /** Format: int64 */
            readonly generation: number;
            readonly head?: components["schemas"]["LooseGitOid"];
            readonly launch_id: string;
            readonly local_worktree_id: string;
            readonly patch_preview?: string;
            readonly physical_worktree_id?: string;
            readonly receipt_id: string;
            readonly run_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly runtime_epoch: number;
            readonly worktree_id?: components["schemas"]["Uuid"];
        };
        readonly DriverCommand: {
            readonly client_command_id?: string;
            /** Format: int64 */
            readonly expected_driver_revision: number;
            readonly expected_driver_user_id?: components["schemas"]["Uuid"];
            readonly task_id?: components["schemas"]["Uuid"];
        };
        readonly EnrollRequest: {
            readonly access_token: string;
            /** @enum {string} */
            readonly arch: "amd64" | "arm64";
            readonly hostname: string;
            /** @enum {string} */
            readonly instance_kind: "member" | "automation";
            readonly machine_fingerprint: string;
            /** @enum {string} */
            readonly os: "windows" | "linux" | "darwin";
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.enroll_request";
        };
        readonly EnrollResponse: {
            readonly instance_id: components["schemas"]["Uuid"];
            readonly instance_token: string;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.enroll_response";
            readonly token_expires_at: components["schemas"]["Timestamp"];
        };
        readonly ErrorCatalog: {
            /** @enum {string} */
            readonly action_key_mismatch: "never";
            /** @enum {string} */
            readonly already_applied: "never";
            /** @enum {string} */
            readonly already_redacted: "never";
            /** @enum {string} */
            readonly approval_already_resolved: "never";
            /** @enum {string} */
            readonly approval_expired: "never";
            /** @enum {string} */
            readonly approval_not_found: "never";
            /** @enum {string} */
            readonly artifact_digest_mismatch: "never";
            /** @enum {string} */
            readonly artifact_not_in_bundle: "never";
            /** @enum {string} */
            readonly batch_id_conflict: "never";
            /** @enum {string} */
            readonly batch_id_required: "never";
            /** @enum {string} */
            readonly binding_exists: "after_refresh";
            /** @enum {string} */
            readonly binding_required: "never";
            /** @enum {string} */
            readonly browser_binding_mismatch: "never";
            /** @enum {string} */
            readonly bundle_revision_not_found: "never";
            /** @enum {string} */
            readonly chunk_seq_gap: "after_refresh";
            /** @enum {string} */
            readonly command_not_found: "never";
            /** @enum {string} */
            readonly compressed_body_too_large: "never";
            /** @enum {string} */
            readonly conflicting_disposition: "reconcile";
            /** @enum {string} */
            readonly consent_required: "never";
            /** @enum {string} */
            readonly content_sha256_mismatch: "never";
            /** @enum {string} */
            readonly content_too_large: "never";
            /** @enum {string} */
            readonly covered_seq_mismatch: "after_refresh";
            /** @enum {string} */
            readonly credential_expired: "after_refresh";
            /** @enum {string} */
            readonly credential_invalid: "never";
            /** @enum {string} */
            readonly credential_kind_unsupported: "never";
            /** @enum {string} */
            readonly credential_revoked: "never";
            /** @enum {string} */
            readonly credential_rotation_required: "never";
            /** @enum {string} */
            readonly cutover_drain_active: "after_refresh";
            /** @enum {string} */
            readonly cutover_drain_inactive: "after_refresh";
            /** @enum {string} */
            readonly cutover_drain_mismatch: "after_refresh";
            /** @enum {string} */
            readonly cutover_drain_state_missing: "never";
            /** @enum {string} */
            readonly decompressed_body_too_large: "never";
            /** @enum {string} */
            readonly destination_immutable: "never";
            /** @enum {string} */
            readonly dev_login_failed: "never";
            /** @enum {string} */
            readonly dispatch_required: "never";
            /** @enum {string} */
            readonly disposition_conflict: "reconcile";
            /** @enum {string} */
            readonly dream_enqueue_failed: "backoff";
            /** @enum {string} */
            readonly driver_mismatch: "never";
            /** @enum {string} */
            readonly driver_required: "never";
            /** @enum {string} */
            readonly driver_revision_mismatch: "after_refresh";
            /** @enum {string} */
            readonly duplicate_artifact_id: "never";
            /** @enum {string} */
            readonly empty_body: "never";
            /** @enum {string} */
            readonly enqueue_failed: "backoff";
            /** @enum {string} */
            readonly enrollment_proof_reused: "never";
            /** @enum {string} */
            readonly enrollment_proof_superseded: "never";
            /** @enum {string} */
            readonly enrollment_rate_limited: "backoff";
            /** @enum {string} */
            readonly entra_not_configured: "never";
            /** @enum {string} */
            readonly event_not_found: "never";
            /** @enum {string} */
            readonly executable_config_change_unacknowledged: "never";
            /** @enum {string} */
            readonly execution_mode_mismatch: "never";
            /** @enum {string} */
            readonly execution_mode_not_gdd: "never";
            /** @enum {string} */
            readonly forbidden: "never";
            /** @enum {string} */
            readonly fresh_stages_required: "never";
            /** @enum {string} */
            readonly group_claim_unresolved: "after_refresh";
            /** @enum {string} */
            readonly group_required: "after_refresh";
            /** @enum {string} */
            readonly group_revalidation_required: "never";
            /** @enum {string} */
            readonly harness_bundle_missing: "never";
            /** @enum {string} */
            readonly harness_status_missing: "never";
            /** @enum {string} */
            readonly head_advanced: "after_refresh";
            /** @enum {string} */
            readonly head_oid_mismatch: "after_refresh";
            /** @enum {string} */
            readonly held_steer_unknown: "never";
            /** @enum {string} */
            readonly host_instance_mismatch: "never";
            /** @enum {string} */
            readonly https_required: "never";
            /** @enum {string} */
            readonly idempotency_conflict: "reconcile";
            /** @enum {string} */
            readonly incarnation_overflow: "reconcile";
            /** @enum {string} */
            readonly ingest_rejected: "never";
            /** @enum {string} */
            readonly instance_identity_mismatch: "never";
            /** @enum {string} */
            readonly instance_kind_conflict: "never";
            /** @enum {string} */
            readonly instance_mismatch: "never";
            /** @enum {string} */
            readonly instance_not_found: "never";
            /** @enum {string} */
            readonly instance_not_revoked: "never";
            /** @enum {string} */
            readonly instance_revoked: "never";
            /** @enum {string} */
            readonly intent_not_found: "never";
            /** @enum {string} */
            readonly invalid_action: "never";
            /** @enum {string} */
            readonly invalid_agent_profile: "never";
            /** @enum {string} */
            readonly invalid_artifact_content: "never";
            /** @enum {string} */
            readonly invalid_artifacts: "never";
            /** @enum {string} */
            readonly invalid_branch: "never";
            /** @enum {string} */
            readonly invalid_chunk: "never";
            /** @enum {string} */
            readonly invalid_consented_paths: "never";
            /** @enum {string} */
            readonly invalid_cursor: "never";
            /** @enum {string} */
            readonly invalid_custody_attestation: "never";
            /** @enum {string} */
            readonly invalid_decision: "never";
            /** @enum {string} */
            readonly invalid_delivery: "never";
            /** @enum {string} */
            readonly invalid_digest: "never";
            /** @enum {string} */
            readonly invalid_driver_revision: "never";
            /** @enum {string} */
            readonly invalid_enrollment_token_class: "never";
            /** @enum {string} */
            readonly invalid_gzip: "never";
            /** @enum {string} */
            readonly invalid_pagination: "never";
            /** @enum {string} */
            readonly invalid_param: "never";
            /** @enum {string} */
            readonly invalid_plan_item: "never";
            /** @enum {string} */
            readonly invalid_plan_state: "never";
            /** @enum {string} */
            readonly invalid_poster_authorization: "never";
            /** @enum {string} */
            readonly invalid_progress: "never";
            /** @enum {string} */
            readonly invalid_receipt: "never";
            /** @enum {string} */
            readonly invalid_request: "never";
            /** @enum {string} */
            readonly invalid_revision: "never";
            /** @enum {string} */
            readonly invalid_run: "never";
            /** @enum {string} */
            readonly invalid_seed_receipt: "never";
            /** @enum {string} */
            readonly invalid_seed_room_seq: "never";
            /** @enum {string} */
            readonly invalid_seq: "never";
            /** @enum {string} */
            readonly invalid_signature: "never";
            /** @enum {string} */
            readonly invalid_state: "never";
            /** @enum {string} */
            readonly invalid_timestamp: "never";
            /** @enum {string} */
            readonly invalid_title: "never";
            /** @enum {string} */
            readonly invalid_turn: "never";
            /** @enum {string} */
            readonly invalid_version: "never";
            /** @enum {string} */
            readonly invalid_workroom: "never";
            /** @enum {string} */
            readonly lease_expired: "after_refresh";
            /** @enum {string} */
            readonly login_rejected: "never";
            /** @enum {string} */
            readonly login_transaction_consumed: "never";
            /** @enum {string} */
            readonly login_transaction_expired: "never";
            /** @enum {string} */
            readonly login_transaction_invalid: "never";
            /** @enum {string} */
            readonly malformed_wire_json: "never";
            /** @enum {string} */
            readonly manifest_digest_mismatch: "never";
            /** @enum {string} */
            readonly merge_proposal_already_decided: "never";
            /** @enum {string} */
            readonly merge_proposal_apply_attempt_required: "never";
            /** @enum {string} */
            readonly merge_proposal_apply_in_flight: "after_refresh";
            /** @enum {string} */
            readonly merge_proposal_apply_not_admitted: "never";
            /** @enum {string} */
            readonly merge_proposal_not_consented: "never";
            /** @enum {string} */
            readonly merge_proposal_not_found: "never";
            /** @enum {string} */
            readonly merge_proposal_preview_mismatch: "after_refresh";
            /** @enum {string} */
            readonly missing_bundle: "never";
            /** @enum {string} */
            readonly missing_credential: "never";
            /** @enum {string} */
            readonly missing_header: "never";
            /** @enum {string} */
            readonly mode_generation_mismatch: "after_refresh";
            /** @enum {string} */
            readonly no_runnable_request: "never";
            /** @enum {string} */
            readonly non_contiguous_covered_seq: "after_refresh";
            /** @enum {string} */
            readonly non_monotonic_covered_seq: "after_refresh";
            /** @enum {string} */
            readonly nonce_mismatch: "never";
            /** @enum {string} */
            readonly not_admitted: "never";
            /** @enum {string} */
            readonly not_found: "never";
            /** @enum {string} */
            readonly not_pending: "never";
            /** @enum {string} */
            readonly not_reconcilable: "never";
            /** @enum {string} */
            readonly not_steer_tracker: "never";
            /** @enum {string} */
            readonly origin_or_csrf_rejected: "never";
            /** @enum {string} */
            readonly ownership_lost: "reconcile";
            /** @enum {string} */
            readonly payload_too_large: "never";
            /** @enum {string} */
            readonly physical_attempts_exhausted: "backoff";
            /** @enum {string} */
            readonly plan_item_not_found: "never";
            /** @enum {string} */
            readonly policy_disabled: "never";
            /** @enum {string} */
            readonly portal_shell_not_built: "never";
            /** @enum {string} */
            readonly poster_principal_required: "never";
            /** @enum {string} */
            readonly pr_is_draft: "never";
            /** @enum {string} */
            readonly pr_not_open: "never";
            /** @enum {string} */
            readonly producer_mismatch: "never";
            /** @enum {string} */
            readonly project_mismatch: "never";
            /** @enum {string} */
            readonly project_not_found: "never";
            /** @enum {string} */
            readonly project_unresolved: "never";
            /** @enum {string} */
            readonly promotion_conflict: "after_refresh";
            /** @enum {string} */
            readonly proposal_already_decided: "never";
            /** @enum {string} */
            readonly proposal_apply_attempt_required: "never";
            /** @enum {string} */
            readonly proposal_apply_in_flight: "after_refresh";
            /** @enum {string} */
            readonly proposal_apply_not_admitted: "never";
            /** @enum {string} */
            readonly proposal_not_consented: "never";
            /** @enum {string} */
            readonly proposal_preview_mismatch: "after_refresh";
            /** @enum {string} */
            readonly protocol_retired: "never";
            /** @enum {string} */
            readonly protocol_version_mismatch: "never";
            /** @enum {string} */
            readonly provider_not_configured: "never";
            /** @enum {string} */
            readonly quarantine_rejected: "never";
            /** @enum {string} */
            readonly recall_token_rejected: "never";
            /** @enum {string} */
            readonly receipt_not_found: "never";
            /** @enum {string} */
            readonly redaction_version_conflict: "after_refresh";
            /** @enum {string} */
            readonly rejected: "never";
            /** @enum {string} */
            readonly relay_candidate_mismatch: "never";
            /** @enum {string} */
            readonly relay_consent_expired: "reconcile";
            /** @enum {string} */
            readonly relay_consent_required: "reconcile";
            /** @enum {string} */
            readonly relay_invalid_state: "reconcile";
            /** @enum {string} */
            readonly relay_not_found: "never";
            /** @enum {string} */
            readonly replacement_owner_present: "never";
            /** @enum {string} */
            readonly reply_not_stale: "never";
            /** @enum {string} */
            readonly repository_mismatch: "never";
            /** @enum {string} */
            readonly request_not_found: "never";
            /** @enum {string} */
            readonly review_not_ready: "never";
            /** @enum {string} */
            readonly review_stale: "after_refresh";
            /** @enum {string} */
            readonly revision_quarantined: "never";
            /** @enum {string} */
            readonly revision_rejected: "never";
            /** @enum {string} */
            readonly revision_superseded: "never";
            /** @enum {string} */
            readonly room_sequence_conflict: "after_refresh";
            /** @enum {string} */
            readonly run_already_active: "never";
            /** @enum {string} */
            readonly run_fence_stale: "after_refresh";
            /** @enum {string} */
            readonly run_not_active: "never";
            /** @enum {string} */
            readonly run_not_found: "never";
            /** @enum {string} */
            readonly run_not_writer: "never";
            /** @enum {string} */
            readonly run_project_mismatch: "never";
            /** @enum {string} */
            readonly scan_timeout: "backoff";
            /** @enum {string} */
            readonly search_failed: "backoff";
            /** @enum {string} */
            readonly search_timeout: "backoff";
            /** @enum {string} */
            readonly seed_cut_mismatch: "never";
            /** @enum {string} */
            readonly settlement_rejected: "never";
            /** @enum {string} */
            readonly stale_redaction_version: "after_refresh";
            /** @enum {string} */
            readonly stale_room_seq: "after_refresh";
            /** @enum {string} */
            readonly stop_not_proven: "never";
            /** @enum {string} */
            readonly stop_proof_mismatch: "reconcile";
            /** @enum {string} */
            readonly structured_payload_too_large: "never";
            /** @enum {string} */
            readonly subject_frozen: "never";
            /** @enum {string} */
            readonly superseded: "never";
            /** @enum {string} */
            readonly switch_already_active: "never";
            /** @enum {string} */
            readonly switch_fence_lost: "reconcile";
            /** @enum {string} */
            readonly switch_identity_mismatch: "never";
            /** @enum {string} */
            readonly switch_in_progress: "never";
            /** @enum {string} */
            readonly switch_not_found: "never";
            /** @enum {string} */
            readonly task_not_found: "never";
            /** @enum {string} */
            readonly task_required: "never";
            /** @enum {string} */
            readonly task_room_mismatch: "never";
            /** @enum {string} */
            readonly team_credential_not_found: "never";
            /** @enum {string} */
            readonly teammate_not_found: "never";
            /** @enum {string} */
            readonly terminal_already_settled: "never";
            /** @enum {string} */
            readonly terminal_grace_expired: "never";
            /** @enum {string} */
            readonly thread_not_found: "never";
            /** @enum {string} */
            readonly token_rejected: "never";
            /** @enum {string} */
            readonly too_many_turns: "after_refresh";
            /** @enum {string} */
            readonly transition_identity_mismatch: "never";
            /** @enum {string} */
            readonly tuple_mismatch: "never";
            /** @enum {string} */
            readonly turn_already_active: "never";
            /** @enum {string} */
            readonly turn_already_dispatched: "never";
            /** @enum {string} */
            readonly turn_closed: "never";
            /** @enum {string} */
            readonly turn_mismatch: "never";
            /** @enum {string} */
            readonly turn_not_active: "never";
            /** @enum {string} */
            readonly turn_quarantined: "never";
            /** @enum {string} */
            readonly unauthenticated: "never";
            /** @enum {string} */
            readonly unauthorized: "never";
            /** @enum {string} */
            readonly unauthorized_credential_class: "never";
            /** @enum {string} */
            readonly unimplemented: "never";
            /** @enum {string} */
            readonly unknown_event: "never";
            /** @enum {string} */
            readonly unknown_provider: "never";
            /** @enum {string} */
            readonly unknown_subscription: "never";
            /** @enum {string} */
            readonly unproven_stop: "reconcile";
            /** @enum {string} */
            readonly unresolved_intents: "never";
            /** @enum {string} */
            readonly unsafe_target_path: "never";
            /** @enum {string} */
            readonly unsupported_content_encoding: "never";
            /** @enum {string} */
            readonly unverified_readback: "reconcile";
            /** @enum {string} */
            readonly user_disabled: "never";
            /** @enum {string} */
            readonly version_conflict: "never";
            /** @enum {string} */
            readonly workroom_not_found: "never";
            /** @enum {string} */
            readonly worktree_claim_conflict: "after_refresh";
            /** @enum {string} */
            readonly worktree_claim_not_found: "never";
            /** @enum {string} */
            readonly worktree_claim_not_owned: "never";
            /** @enum {string} */
            readonly worktree_claimed: "never";
            /** @enum {string} */
            readonly worktree_identity_conflict: "never";
            /** @enum {string} */
            readonly worktree_not_found: "never";
            /** @enum {string} */
            readonly worktree_not_registered: "never";
            /** @enum {string} */
            readonly worktree_payload_path_mismatch: "never";
        };
        /** @enum {string} */
        readonly ErrorCode: "action_key_mismatch" | "already_applied" | "already_redacted" | "approval_already_resolved" | "approval_expired" | "approval_not_found" | "batch_id_conflict" | "binding_exists" | "binding_required" | "command_not_found" | "conflicting_disposition" | "covered_seq_mismatch" | "cutover_drain_active" | "cutover_drain_inactive" | "cutover_drain_mismatch" | "cutover_drain_state_missing" | "destination_immutable" | "dev_login_failed" | "dispatch_required" | "disposition_conflict" | "driver_mismatch" | "driver_required" | "driver_revision_mismatch" | "enrollment_rate_limited" | "entra_not_configured" | "event_not_found" | "execution_mode_mismatch" | "execution_mode_not_gdd" | "forbidden" | "fresh_stages_required" | "group_revalidation_required" | "head_advanced" | "held_steer_unknown" | "host_instance_mismatch" | "idempotency_conflict" | "incarnation_overflow" | "instance_mismatch" | "instance_not_found" | "intent_not_found" | "invalid_action" | "invalid_agent_profile" | "invalid_cursor" | "invalid_decision" | "invalid_driver_revision" | "invalid_enrollment_token_class" | "invalid_param" | "invalid_plan_item" | "invalid_plan_state" | "invalid_progress" | "invalid_receipt" | "invalid_request" | "invalid_revision" | "invalid_run" | "invalid_seed_receipt" | "invalid_seed_room_seq" | "invalid_state" | "invalid_title" | "invalid_version" | "lease_expired" | "login_rejected" | "malformed_wire_json" | "missing_bundle" | "mode_generation_mismatch" | "no_runnable_request" | "non_contiguous_covered_seq" | "non_monotonic_covered_seq" | "not_admitted" | "not_found" | "not_pending" | "not_reconcilable" | "not_steer_tracker" | "origin_or_csrf_rejected" | "ownership_lost" | "physical_attempts_exhausted" | "plan_item_not_found" | "policy_disabled" | "portal_shell_not_built" | "poster_principal_required" | "pr_is_draft" | "pr_not_open" | "producer_mismatch" | "project_mismatch" | "project_not_found" | "protocol_retired" | "protocol_version_mismatch" | "provider_not_configured" | "recall_token_rejected" | "redaction_version_conflict" | "rejected" | "relay_candidate_mismatch" | "relay_consent_expired" | "relay_consent_required" | "relay_invalid_state" | "relay_not_found" | "replacement_owner_present" | "reply_not_stale" | "request_not_found" | "review_not_ready" | "review_stale" | "revision_quarantined" | "revision_rejected" | "revision_superseded" | "room_sequence_conflict" | "run_already_active" | "run_not_active" | "run_not_found" | "search_failed" | "search_timeout" | "seed_cut_mismatch" | "stale_redaction_version" | "stale_room_seq" | "stop_not_proven" | "stop_proof_mismatch" | "subject_frozen" | "superseded" | "switch_already_active" | "switch_fence_lost" | "switch_identity_mismatch" | "switch_in_progress" | "switch_not_found" | "task_not_found" | "team_credential_not_found" | "task_room_mismatch" | "task_required" | "teammate_not_found" | "thread_not_found" | "token_rejected" | "transition_identity_mismatch" | "tuple_mismatch" | "turn_already_active" | "turn_already_dispatched" | "turn_closed" | "turn_mismatch" | "turn_not_active" | "unauthorized" | "unauthorized_credential_class" | "unimplemented" | "unknown_event" | "unproven_stop" | "unsupported_content_encoding" | "unresolved_intents" | "user_disabled" | "version_conflict" | "workroom_not_found" | "worktree_claim_not_found" | "worktree_claim_not_owned" | "worktree_claimed" | "worktree_not_found" | "worktree_payload_path_mismatch" | "artifact_digest_mismatch" | "artifact_not_in_bundle" | "batch_id_required" | "browser_binding_mismatch" | "bundle_revision_not_found" | "chunk_seq_gap" | "content_sha256_mismatch" | "content_too_large" | "compressed_body_too_large" | "consent_required" | "credential_expired" | "credential_invalid" | "credential_kind_unsupported" | "credential_revoked" | "credential_rotation_required" | "decompressed_body_too_large" | "dream_enqueue_failed" | "duplicate_artifact_id" | "empty_body" | "enqueue_failed" | "enrollment_proof_reused" | "enrollment_proof_superseded" | "executable_config_change_unacknowledged" | "group_claim_unresolved" | "group_required" | "harness_bundle_missing" | "harness_status_missing" | "head_oid_mismatch" | "https_required" | "ingest_rejected" | "instance_identity_mismatch" | "invalid_gzip" | "instance_kind_conflict" | "instance_not_revoked" | "instance_revoked" | "invalid_artifact_content" | "invalid_artifacts" | "invalid_branch" | "invalid_chunk" | "invalid_consented_paths" | "invalid_custody_attestation" | "invalid_delivery" | "invalid_digest" | "invalid_pagination" | "invalid_poster_authorization" | "invalid_seq" | "invalid_signature" | "invalid_timestamp" | "invalid_turn" | "invalid_workroom" | "login_transaction_consumed" | "login_transaction_expired" | "login_transaction_invalid" | "manifest_digest_mismatch" | "merge_proposal_already_decided" | "merge_proposal_apply_attempt_required" | "merge_proposal_apply_in_flight" | "merge_proposal_apply_not_admitted" | "merge_proposal_not_consented" | "merge_proposal_not_found" | "merge_proposal_preview_mismatch" | "missing_credential" | "missing_header" | "nonce_mismatch" | "payload_too_large" | "project_unresolved" | "promotion_conflict" | "proposal_already_decided" | "proposal_apply_attempt_required" | "proposal_apply_in_flight" | "proposal_apply_not_admitted" | "proposal_not_consented" | "proposal_preview_mismatch" | "quarantine_rejected" | "receipt_not_found" | "repository_mismatch" | "run_fence_stale" | "run_not_writer" | "run_project_mismatch" | "scan_timeout" | "settlement_rejected" | "structured_payload_too_large" | "terminal_already_settled" | "terminal_grace_expired" | "too_many_turns" | "turn_quarantined" | "unauthenticated" | "unknown_provider" | "unknown_subscription" | "unsafe_target_path" | "unverified_readback" | "worktree_claim_conflict" | "worktree_identity_conflict" | "worktree_not_registered";
        /** @enum {string} */
        readonly ExecutionMode: "interactive" | "gdd" | "trigger";
        readonly FleetJoinReply: {
            readonly presence_state: unknown;
            readonly team_id: components["schemas"]["Uuid"];
        };
        readonly FleetPresenceDiff: {
            readonly joins: unknown;
            readonly leaves: unknown;
        };
        readonly FleetPresenceEntry: {
            readonly key: string;
            readonly metas: unknown;
        };
        readonly FleetPresenceMeta: {
            readonly metas: readonly Record<string, never>[];
        };
        readonly FleetPresenceState: Record<string, never>;
        readonly GddAdmittedIntentView: {
            readonly action_key: string;
            /** @enum {string} */
            readonly admission_disposition: "fresh" | "replay_readback_only";
            readonly admitted_instance_id?: components["schemas"]["Uuid"] | null;
            readonly admitted_run_id?: components["schemas"]["Uuid"] | null;
            readonly bundle_revision_id: components["schemas"]["Uuid"];
            readonly check_policy_sha256: string;
            /** Format: int64 */
            readonly contract_rev: number;
            readonly destination?: Record<string, never> | null;
            readonly human_grant?: Record<string, never> | null;
            readonly id: string;
            readonly isolated_vcs_credential_fingerprint?: string | null;
            readonly isolated_vcs_custody_verified?: boolean;
            readonly isolated_vcs_principal?: string | null;
            readonly isolated_vcs_provider?: string | null;
            /** Format: int64 */
            readonly mode_generation: number;
            readonly remote_receipt?: Record<string, never> | null;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.gdd_stage_intent";
            /** @enum {string} */
            readonly stage: "implement" | "simplify" | "review" | "gates" | "publish";
            readonly state: string;
            readonly subject_commit_oid: components["schemas"]["GitOid"];
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly GddControlAction: {
            /** @enum {string} */
            readonly action: "pause_take_over" | "resume_gdd";
            readonly base_branch?: string;
            readonly client_command_id?: string;
            readonly consented_paths?: readonly string[];
            /** Format: int64 */
            readonly expected_driver_revision: number;
            /** Format: int64 */
            readonly expected_mode_generation: number;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.gdd_control_action";
        };
        readonly GddCreatedIntentView: {
            readonly action_key: string;
            readonly admitted_instance_id?: components["schemas"]["Uuid"] | null;
            readonly admitted_run_id?: components["schemas"]["Uuid"] | null;
            readonly bundle_revision_id: components["schemas"]["Uuid"];
            readonly check_policy_sha256: string;
            /** Format: int64 */
            readonly contract_rev: number;
            readonly destination?: Record<string, never> | null;
            readonly human_grant?: Record<string, never> | null;
            readonly id: string;
            readonly isolated_vcs_credential_fingerprint?: string | null;
            readonly isolated_vcs_custody_verified?: boolean;
            readonly isolated_vcs_principal?: string | null;
            readonly isolated_vcs_provider?: string | null;
            /** Format: int64 */
            readonly mode_generation: number;
            /** @enum {string} */
            readonly outcome: "created" | "replayed";
            readonly remote_receipt?: Record<string, never> | null;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.gdd_stage_intent";
            /** @enum {string} */
            readonly stage: "implement" | "simplify" | "review" | "gates" | "publish";
            readonly state: string;
            readonly subject_commit_oid: components["schemas"]["GitOid"];
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly GddEffectReceipt: components["schemas"]["GddPublicationResult"] | components["schemas"]["GddStageReceipt"];
        readonly GddFreezeSubjectRequest: {
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            /** Format: int64 */
            readonly runtime_epoch: number;
            readonly subject_commit_oid: components["schemas"]["GitOid"];
        };
        readonly GddFreezeSubjectView: {
            readonly run_id: components["schemas"]["Uuid"];
            readonly subject_commit_oid: components["schemas"]["GitOid"];
        };
        readonly GddHumanGrantRequest: {
            readonly action: string;
            readonly client_command_id?: string;
            readonly context?: unknown;
        };
        readonly GddHumanGrantView: {
            readonly action_key: string;
            readonly destination_repo: string;
            readonly grant_id: components["schemas"]["Uuid"];
            readonly granted_by: string;
            /** @enum {string} */
            readonly provider: "github" | "azure_devops";
            readonly target_branch: string;
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly GddPendingIntentsView: {
            readonly intents: readonly components["schemas"]["GddStageIntentView"][];
        };
        readonly GddPendingStageRequestsView: {
            readonly requests: readonly components["schemas"]["GddStageRequestView"][];
        };
        readonly GddPublicationDestination: components["schemas"]["GddPublicationDestinationGithub"] | components["schemas"]["GddPublicationDestinationAzure"];
        readonly GddPublicationDestinationAzure: {
            readonly expected_author: string;
            readonly organization: string;
            readonly project: string;
            /** @enum {string} */
            readonly provider: "azure_devops";
            readonly repository?: string | null;
            readonly repository_id: string;
            readonly source_branch: string;
            readonly target_branch: string;
        };
        readonly GddPublicationDestinationGithub: {
            readonly expected_author: string;
            readonly organization?: string | null;
            readonly project?: string | null;
            /** @enum {string} */
            readonly provider: "github";
            readonly repository: string;
            readonly repository_id?: string | null;
            readonly source_branch: string;
            readonly target_branch: string;
        };
        readonly GddPublicationResult: {
            readonly action_key: string;
            readonly remote_receipt: components["schemas"]["GddPublicationResultRemoteReceiptValue"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.gdd_publication_result";
            /** @enum {string} */
            readonly stage: "publish" | "review";
            /** @enum {string} */
            readonly state: "succeeded" | "already_issued" | "potentially_issued" | "aborted_before_send" | "failed" | "unknown_needs_readback";
            readonly subject_commit_oid: components["schemas"]["GitOid"];
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly GddPublicationResultRemoteReceiptValue: {
            /** @enum {string} */
            readonly aborted_phase?: "pre_push" | "pre_post" | "preflight" | "journal_error" | "auth_blocked" | "credential_error";
            readonly actor?: string | null;
            readonly base_ref?: string;
            readonly commit_oid?: components["schemas"]["GitOid"];
            readonly detail?: string;
            readonly fork_source_repository_id?: string | null;
            readonly head_oid?: components["schemas"]["GitOid"];
            readonly iteration_id?: number | null;
            /** @enum {string} */
            readonly outcome: "created" | "updated" | "found" | "posted" | "rejected" | "unverified" | "remote_head_mismatch" | "transport_failed" | "human_confirmation_required" | "aborted_before_send";
            /** Format: int64 */
            readonly pr_number?: number;
            /** @enum {string} */
            readonly pr_state?: "open" | "closed" | "merged" | "abandoned";
            /** @enum {string} */
            readonly provider: "github" | "azure_devops";
            /** Format: int64 */
            readonly review_id?: number;
            readonly source_ref?: string;
            /** @enum {string} */
            readonly verification?: "head_ref_oid" | "fork_source_ref" | "commit_bound" | "iteration_bound" | "none";
            readonly verified_head_oid?: boolean;
            readonly verified_source_ref?: boolean;
        };
        readonly GddReconciledIntentView: {
            readonly action_key: string;
            readonly admitted_instance_id?: components["schemas"]["Uuid"] | null;
            readonly admitted_run_id?: components["schemas"]["Uuid"] | null;
            readonly bundle_revision_id: components["schemas"]["Uuid"];
            readonly check_policy_sha256: string;
            /** Format: int64 */
            readonly contract_rev: number;
            readonly destination?: Record<string, never> | null;
            readonly human_grant?: Record<string, never> | null;
            readonly id: string;
            readonly isolated_vcs_credential_fingerprint?: string | null;
            readonly isolated_vcs_custody_verified?: boolean;
            readonly isolated_vcs_principal?: string | null;
            readonly isolated_vcs_provider?: string | null;
            /** Format: int64 */
            readonly mode_generation: number;
            /** @enum {string} */
            readonly outcome: "created" | "replayed" | "accepted";
            readonly remote_receipt?: Record<string, never> | null;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.gdd_stage_intent";
            /** @enum {string} */
            readonly stage: "implement" | "simplify" | "review" | "gates" | "publish";
            readonly state: string;
            readonly subject_commit_oid: components["schemas"]["GitOid"];
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly GddStageIntent: {
            readonly action_key: string;
            /** @enum {string} */
            readonly admission_disposition?: "fresh" | "replay_readback_only";
            readonly admitted_instance_id?: components["schemas"]["Uuid"] | null;
            readonly admitted_run_id?: components["schemas"]["Uuid"] | null;
            readonly bundle_revision_id?: components["schemas"]["Uuid"];
            readonly check_policy_sha256: components["schemas"]["Sha256Hex"];
            /** Format: int64 */
            readonly contract_rev: number;
            readonly destination?: components["schemas"]["GddStageIntentDestinationValue"] | null;
            readonly human_grant?: components["schemas"]["GddStageIntentHumanGrantValue"] | null;
            readonly id?: components["schemas"]["Uuid"];
            readonly isolated_vcs_credential_fingerprint?: string | null;
            readonly isolated_vcs_custody_verified?: boolean;
            readonly isolated_vcs_principal?: string | null;
            readonly isolated_vcs_provider?: ("github" | "azure_devops") | null;
            /** Format: int64 */
            readonly mode_generation: number;
            /** @enum {string} */
            readonly outcome?: "created" | "replayed" | "accepted";
            readonly remote_receipt?: unknown | null;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.gdd_stage_intent";
            /** @enum {string} */
            readonly stage: "implement" | "simplify" | "review" | "gates" | "publish";
            /** @enum {string} */
            readonly state: "pending" | "dispatch_admitted" | "running" | "succeeded" | "already_issued" | "potentially_issued" | "aborted_before_send" | "failed" | "unknown_needs_readback" | "superseded";
            readonly subject_commit_oid: components["schemas"]["GitOid"];
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly GddStageIntentAdmit: {
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            readonly run_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly runtime_epoch: number;
            /** @enum {string} */
            readonly schema_version?: "symmetry.v2.gdd_intent_admit";
        };
        readonly GddStageIntentCreate: components["schemas"]["GddStageIntentCreateNonPublish"] | components["schemas"]["GddStageIntentCreatePublish"];
        readonly GddStageIntentCreateCommon: {
            readonly action_key?: string;
            readonly bundle_revision_id: components["schemas"]["Uuid"];
            readonly check_policy_sha256: components["schemas"]["Sha256Hex"];
            /** Format: int64 */
            readonly contract_rev: number;
            /** Format: int64 */
            readonly mode_generation: number;
            /** @enum {string} */
            readonly schema_version?: "symmetry.v2.gdd_intent_create";
            readonly subject_commit_oid: components["schemas"]["GitOid"];
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly GddStageIntentCreateNonPublish: {
            readonly action_key?: string;
            readonly bundle_revision_id: components["schemas"]["Uuid"];
            readonly check_policy_sha256: components["schemas"]["Sha256Hex"];
            /** Format: int64 */
            readonly contract_rev: number;
            readonly destination?: components["schemas"]["GddPublicationDestination"] | null;
            /** Format: int64 */
            readonly mode_generation: number;
            /** @enum {string} */
            readonly schema_version?: "symmetry.v2.gdd_intent_create";
            /** @enum {string} */
            readonly stage: "implement" | "simplify" | "review" | "gates";
            readonly subject_commit_oid: components["schemas"]["GitOid"];
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly GddStageIntentCreatePublish: {
            readonly action_key?: string;
            readonly bundle_revision_id: components["schemas"]["Uuid"];
            readonly check_policy_sha256: components["schemas"]["Sha256Hex"];
            /** Format: int64 */
            readonly contract_rev: number;
            readonly destination: components["schemas"]["GddPublicationDestination"];
            /** Format: int64 */
            readonly mode_generation: number;
            /** @enum {string} */
            readonly schema_version?: "symmetry.v2.gdd_intent_create";
            /** @enum {string} */
            readonly stage: "publish";
            readonly subject_commit_oid: components["schemas"]["GitOid"];
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly GddStageIntentDestinationValue: {
            readonly expected_author?: string | null;
            readonly organization?: string | null;
            readonly project?: string | null;
            /** @enum {string} */
            readonly provider?: "github" | "azure_devops";
            readonly repository?: string | null;
            readonly repository_id?: string | null;
            readonly source_branch?: string | null;
            readonly target_branch?: string | null;
        };
        readonly GddStageIntentHumanGrantValue: {
            readonly action_key: string;
            readonly destination_repo: string;
            readonly grant_id: components["schemas"]["Uuid"];
            readonly granted_by: string;
            /** @enum {string} */
            readonly provider: "github" | "azure_devops";
            readonly target_branch: string;
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly GddStageIntentView: {
            readonly action_key: string;
            readonly admitted_instance_id?: components["schemas"]["Uuid"] | null;
            readonly admitted_run_id?: components["schemas"]["Uuid"] | null;
            readonly bundle_revision_id: components["schemas"]["Uuid"];
            readonly check_policy_sha256: string;
            /** Format: int64 */
            readonly contract_rev: number;
            readonly destination?: Record<string, never> | null;
            readonly human_grant?: Record<string, never> | null;
            readonly id: string;
            readonly isolated_vcs_credential_fingerprint?: string | null;
            readonly isolated_vcs_custody_verified?: boolean;
            readonly isolated_vcs_principal?: string | null;
            readonly isolated_vcs_provider?: string | null;
            /** Format: int64 */
            readonly mode_generation: number;
            readonly remote_receipt?: Record<string, never> | null;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.gdd_stage_intent";
            /** @enum {string} */
            readonly stage: "implement" | "simplify" | "review" | "gates" | "publish";
            readonly state: string;
            readonly subject_commit_oid: components["schemas"]["GitOid"];
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly GddStageReceipt: {
            readonly action_key: string;
            readonly remote_receipt?: unknown;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.gdd_stage_receipt";
            /** @enum {string} */
            readonly stage: "implement" | "simplify" | "review" | "gates" | "publish";
            /** @enum {string} */
            readonly state: "succeeded" | "already_issued" | "potentially_issued" | "aborted_before_send" | "failed" | "unknown_needs_readback";
            readonly subject_commit_oid: components["schemas"]["GitOid"];
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly GddStageRequestView: {
            readonly access_mode?: string | null;
            readonly bundle_revision_id?: components["schemas"]["Uuid"] | null;
            readonly check_policy_sha256?: string | null;
            readonly contract_rev?: number | null;
            readonly execution_request_id: components["schemas"]["Uuid"];
            readonly kind?: string | null;
            readonly mode_generation?: number | null;
            readonly seed_payload: Record<string, never>;
            readonly stage?: string | null;
            readonly task_id?: components["schemas"]["Uuid"] | null;
            readonly workroom_id?: components["schemas"]["Uuid"] | null;
            readonly worktree_path?: string | null;
        };
        readonly GitOid: string;
        readonly HarnessApproval: {
            readonly artifact_id: string;
            readonly content_sha256: components["schemas"]["Sha256Hex"];
            readonly executable_change_acknowledged: boolean;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.harness_approval";
        };
        readonly HarnessApprovals: {
            readonly approvals: readonly components["schemas"]["HarnessApprovalsApprovalsItemValue"][];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.harness_approvals";
        };
        readonly HarnessApprovalsApprovalsItemValue: {
            readonly approved_at: components["schemas"]["TimestampNano"];
            readonly approved_by_user_id: components["schemas"]["Uuid"];
            readonly artifact_id: string;
            readonly content_sha256: components["schemas"]["Sha256Hex"];
        };
        readonly HarnessBundle: {
            readonly bundle: null | components["schemas"]["HarnessBundleBundleRevision"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.harness_bundle";
        };
        readonly HarnessBundleArtifact: {
            readonly content_sha256: components["schemas"]["Sha256Hex"];
            readonly credential_references?: unknown;
            readonly files: readonly components["schemas"]["HarnessBundleArtifactFilesItemValue"][];
            readonly id: string;
            /** @enum {string} */
            readonly kind: "skill" | "rule" | "mcp_server" | "profile";
            readonly managed_keys?: readonly string[];
            readonly mixed_config: boolean;
            readonly scope: string;
            readonly target_path: string;
            readonly transport: string;
        };
        readonly HarnessBundleArtifactFilesItemValue: {
            readonly content_base64: string;
            /** Format: int64 */
            readonly mode: number;
            readonly path: string;
        };
        readonly HarnessBundleBundleRevision: {
            readonly approved_at?: components["schemas"]["TimestampNano"] | null;
            readonly approved_by_user_id?: components["schemas"]["Uuid"] | null;
            readonly artifacts: readonly components["schemas"]["HarnessBundleArtifact"][];
            readonly git_commit_oid: components["schemas"]["LooseGitOid"];
            readonly manifest_sha256: components["schemas"]["Sha256Hex"];
            /** Format: int64 */
            readonly revision: number;
            readonly revision_id: components["schemas"]["Uuid"];
        };
        readonly HarnessBundlePublish: {
            readonly executable_change_acknowledged: boolean;
            readonly note?: string;
            readonly revision: components["schemas"]["HarnessBundlePublishBundleRevision"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.harness_bundle_publish";
        };
        readonly HarnessBundlePublishArtifact: {
            readonly content_sha256: components["schemas"]["Sha256Hex"];
            readonly credential_references?: unknown;
            readonly files: readonly components["schemas"]["HarnessBundlePublishArtifactFilesItemValue"][];
            readonly id: string;
            /** @enum {string} */
            readonly kind: "skill" | "rule" | "mcp_server" | "profile";
            readonly managed_keys?: readonly string[];
            readonly mixed_config: boolean;
            readonly scope: string;
            readonly target_path: string;
            readonly transport: string;
        };
        readonly HarnessBundlePublishArtifactFilesItemValue: {
            readonly content_base64: string;
            /** Format: int64 */
            readonly mode: number;
            readonly path: string;
        };
        readonly HarnessBundlePublishBundleRevision: {
            readonly artifacts: readonly components["schemas"]["HarnessBundlePublishArtifact"][];
            readonly git_commit_oid: components["schemas"]["LooseGitOid"];
            readonly manifest_sha256: components["schemas"]["Sha256Hex"];
        };
        readonly HarnessDrift: {
            readonly bundle_revision_id?: components["schemas"]["Uuid"] | null;
            readonly clean: boolean;
            readonly drift: components["schemas"]["HarnessDriftDrift"];
            readonly instance_id: components["schemas"]["Uuid"];
            readonly manifest_sha256?: components["schemas"]["Sha256Hex"] | null;
            readonly merge_proposals: readonly components["schemas"]["HarnessDriftMergeProposalsItemValue"][];
            readonly provenance: readonly components["schemas"]["HarnessDriftProvenanceItemValue"][];
            readonly reported_at: components["schemas"]["TimestampNano"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.harness_drift";
        };
        readonly HarnessDriftDrift: {
            readonly merge_required: readonly string[];
            readonly missing: readonly string[];
            readonly modified: readonly string[];
            readonly pending_approval: readonly string[];
            readonly untracked: readonly string[];
        };
        readonly HarnessDriftMergeProposalsItemValue: {
            readonly artifact_id: string;
            readonly base_content_sha256: string;
            readonly created_at: components["schemas"]["TimestampNano"];
            readonly managed_patch: string;
            readonly preview_sha256: components["schemas"]["Sha256Hex"];
            readonly proposal_id: string;
            /** @enum {string} */
            readonly state: "pending" | "consented" | "applied" | "superseded";
            readonly target_path: string;
            readonly unified_diff: string;
        };
        readonly HarnessDriftProvenanceItemValue: {
            readonly artifact_id: string;
            readonly bundle_revision_id: components["schemas"]["Uuid"];
            readonly content_sha256: components["schemas"]["Sha256Hex"];
            /** @enum {string} */
            readonly kind: "skill" | "rule" | "mcp_server" | "profile";
            readonly received_at: components["schemas"]["TimestampNano"];
            readonly scope: string;
            readonly summary: string;
            readonly target_path: string;
        };
        /** @enum {string} */
        readonly HarnessKind: "claude_code" | "codex" | "omp" | "pi" | "omo" | "opencode" | "dsh" | "antigravity" | "copilot";
        readonly HarnessMergeProposal: {
            readonly artifact_id: string;
            readonly base_content_sha256?: string;
            readonly bundle_revision_id: components["schemas"]["Uuid"];
            readonly content_sha256: components["schemas"]["Sha256Hex"];
            readonly managed_keys: readonly string[];
            readonly managed_patch: string;
            readonly manifest_sha256: components["schemas"]["Sha256Hex"];
            readonly preview_sha256: components["schemas"]["Sha256Hex"];
            readonly proposal_id: string;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.harness_merge_proposal";
            readonly target_path: string;
            readonly unified_diff: string;
        };
        readonly HarnessMergeProposalAck: {
            readonly artifact_id: string;
            readonly preview_sha256?: components["schemas"]["Sha256Hex"];
            readonly proposal_id: string;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.harness_merge_proposal_ack";
            /** @enum {string} */
            readonly state: "pending" | "consented" | "applied" | "superseded";
            readonly updated_at: components["schemas"]["TimestampNano"];
        };
        readonly HarnessProposalConsent: {
            /** @enum {boolean} */
            readonly consent: true;
            readonly instance_id: components["schemas"]["Uuid"];
            readonly proposal_sha256: components["schemas"]["Sha256Hex"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.harness_proposal_consent";
        };
        readonly HarnessReport: {
            readonly capabilities: components["schemas"]["HarnessReportCapabilities"];
            readonly declared_capabilities: components["schemas"]["HarnessReportCapabilities"];
            readonly executable?: string;
            readonly installed: boolean;
            readonly kind: components["schemas"]["HarnessKind"];
            readonly limitations?: readonly string[];
            /** @enum {string} */
            readonly model_source: "listed" | "not_advertised" | "failed";
            readonly models: readonly components["schemas"]["HarnessReportModelsItemValue"][];
            readonly output_overflow: boolean;
            readonly probe_errors?: readonly components["schemas"]["HarnessReportProbeErrorsItemValue"][];
            readonly probe_timed_out: boolean;
            readonly probed_at: components["schemas"]["TimestampNano"];
            readonly verified: components["schemas"]["HarnessReportVerifiedValue"];
            readonly version?: string;
            /** @enum {string} */
            readonly version_source: "executable_probe" | "unparsed";
        };
        readonly HarnessReportCapabilities: {
            readonly approval_bridge: boolean;
            readonly cancel: boolean;
            readonly local_ccc_target: boolean;
            /** @enum {string} */
            readonly readonly_enforcement: "os_sandbox" | "tool_flag_only" | "none";
            readonly resume: boolean;
            readonly start: boolean;
            /** @enum {string} */
            readonly steer_mode: "native_mid_turn" | "next_turn" | "unsupported";
            readonly stream_events: boolean;
            /** @enum {string} */
            readonly usage_reporting: "exact" | "tokens_only" | "unknown";
        };
        readonly HarnessReportModelsItemValue: {
            readonly id: string;
            readonly source: string;
        };
        readonly HarnessReportProbeErrorsItemValue: {
            readonly code: string;
            readonly detail?: string;
            readonly stage: string;
        };
        readonly HarnessReportVerifiedValue: {
            readonly executable_resolved: boolean;
            readonly local_ccc_resolved: boolean;
            readonly version_responded: boolean;
        };
        readonly HarnessTeamCredential: {
            readonly name: string;
            readonly provider_key: string;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.harness_team_credential";
            readonly value: string;
        };
        readonly HealthStatus: {
            /** @enum {string} */
            readonly status: "ok" | "ready" | "unavailable";
            readonly version: string;
        };
        readonly InstancePosterAuthorizationView: {
            readonly dedicated_poster: boolean;
            readonly instance_id: components["schemas"]["Uuid"];
            readonly poster_actor?: string | null;
            readonly poster_provider?: string | null;
        };
        readonly InstanceRevokeRequest: {
            readonly reason?: string;
        };
        readonly InstanceVcsCustodyView: {
            readonly instance_id: components["schemas"]["Uuid"];
            readonly isolated_vcs_credential_fingerprint?: string | null;
            readonly isolated_vcs_custody_verified: boolean;
            readonly isolated_vcs_principal?: string | null;
            readonly isolated_vcs_provider?: string | null;
        };
        readonly LoginSessionRequest: {
            readonly id_token: string;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.login_session_request";
            readonly state: string;
        };
        readonly LoginStartRequest: {
            readonly code_challenge: string;
            /** @enum {string} */
            readonly code_challenge_method: "S256";
            readonly return_to?: string;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.login_start_request";
        };
        readonly LoginStartResponse: {
            readonly authorize_url: string;
            readonly expires_at: components["schemas"]["Timestamp"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.login_start_response";
            readonly state: string;
        };
        readonly LooseGitOid: string;
        readonly McpRequest: {
            readonly id?: string | number | null;
            /** @enum {string} */
            readonly jsonrpc: "2.0";
            readonly method: string;
            readonly params?: unknown;
        };
        readonly McpResponse: {
            readonly error?: unknown;
            readonly id?: string | number | null;
            /** @enum {string} */
            readonly jsonrpc: "2.0";
            readonly result?: unknown;
        };
        readonly OperationAck: {
            /** @enum {boolean} */
            readonly ok: true;
            readonly outcome?: string;
            readonly replayed?: boolean;
        };
        readonly PauseTakeoverRequest: {
            readonly client_command_id?: string;
            /** Format: int64 */
            readonly expected_driver_revision: number;
            /** Format: int64 */
            readonly expected_mode_generation: number;
            readonly task_id?: components["schemas"]["Uuid"];
        };
        readonly PhoenixFrameTuple: {
            readonly frame: readonly [
                string | null,
                string | null,
                string,
                string,
                unknown
            ];
        };
        readonly PinMemoryNoteRequest: {
            /** Format: int64 */
            readonly expected_lock_version?: number;
            readonly pinned: boolean;
        };
        readonly PortalActiveRun: {
            readonly access_mode: string;
            readonly active_turn_id?: string | null;
            readonly agent_profile?: string | null;
            readonly run_id: components["schemas"]["Uuid"];
            readonly state: string;
        };
        readonly PortalAllowedActions: {
            readonly can_cancel: boolean;
            readonly can_switch_agent: boolean;
            readonly can_takeover: boolean;
            readonly can_update_state: boolean;
            readonly disabled_reason: ("task_archived" | "task_done") | null;
            readonly is_driver: boolean;
        };
        readonly PortalArchiveSessionsView: {
            readonly has_more: boolean;
            readonly members: readonly unknown[];
            readonly mode: string | null;
            readonly next_cursor?: string | null;
            readonly projects: readonly unknown[];
            readonly query: string | null;
            readonly sessions: readonly unknown[];
            readonly turn_hits: readonly unknown[];
            readonly turns_has_more: boolean;
            readonly turns_next_cursor?: string | null;
        };
        readonly PortalBoardView: {
            readonly has_more: boolean;
            readonly next_cursor?: string | null;
            readonly projects: readonly components["schemas"]["PortalProjectRef"][];
            readonly tasks: readonly components["schemas"]["PortalTaskView"][];
            readonly workrooms: readonly components["schemas"]["PortalWorkroomSummary"][];
        };
        readonly PortalCreatedTaskView: {
            readonly allowed_actions: components["schemas"]["PortalAllowedActions"];
            readonly default_agent_profile: string;
            /** Format: int64 */
            readonly driver_revision: number;
            readonly driver_user_id: components["schemas"]["Uuid"];
            readonly execution_mode: components["schemas"]["ExecutionMode"];
            readonly id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly lock_version: number;
            /** Format: int64 */
            readonly number: number;
            readonly project_id: components["schemas"]["Uuid"];
            readonly project_slug: string;
            readonly reference: string;
            readonly state: string;
            /** Format: int64 */
            readonly state_version: number;
            readonly title: string;
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly PortalFleetView: {
            readonly current_bundle?: Record<string, never> | null;
            readonly instances: readonly unknown[];
            readonly merge_proposals: readonly unknown[];
            readonly pending_approvals: readonly unknown[];
            readonly revisions: readonly unknown[];
            readonly team_id: components["schemas"]["Uuid"];
        };
        readonly PortalInboxCounts: {
            /** Format: int64 */
            readonly approvals: number;
            /** Format: int64 */
            readonly attention: number;
            /** Format: int64 */
            readonly conflicts: number;
            /** Format: int64 */
            readonly relays: number;
            /** Format: int64 */
            readonly threads: number;
            /** Format: int64 */
            readonly total: number;
        };
        readonly PortalInboxView: {
            readonly counts: components["schemas"]["PortalInboxCounts"];
            readonly items: readonly unknown[];
            readonly user_id: components["schemas"]["Uuid"];
        };
        readonly PortalMemoryNoteRevisionsView: {
            readonly has_more: boolean;
            readonly next_cursor?: string | null;
            readonly note_id: components["schemas"]["Uuid"];
            readonly revisions: readonly unknown[];
        };
        readonly PortalMemoryNotesView: {
            readonly has_more: boolean;
            readonly next_cursor?: string | null;
            readonly notes: readonly unknown[];
        };
        readonly PortalMemoryPinView: {
            /** Format: int64 */
            readonly lock_version: number;
            readonly note_id: components["schemas"]["Uuid"];
            readonly pinned: boolean;
            readonly pinned_by_user_id?: components["schemas"]["Uuid"] | null;
        };
        readonly PortalOwnedInstance: {
            readonly arch?: string | null;
            readonly hostname?: string | null;
            readonly instance_id: components["schemas"]["Uuid"];
            readonly os?: string | null;
            readonly worktrees: readonly components["schemas"]["PortalRegisteredWorktree"][];
        };
        readonly PortalPendingApproval: {
            readonly approval_id: components["schemas"]["Uuid"];
            readonly payload: Record<string, never>;
            readonly requested_at?: components["schemas"]["Timestamp"] | null;
            readonly run_id: components["schemas"]["Uuid"];
            readonly status: string;
            readonly turn_id: string;
        };
        readonly PortalProjectRef: {
            readonly id: components["schemas"]["Uuid"];
            readonly name?: string | null;
            readonly slug?: string | null;
        };
        readonly PortalRegisteredWorktree: {
            readonly display_path?: string | null;
            readonly local_worktree_id: components["schemas"]["Sha256Hex"];
            readonly reported_at?: components["schemas"]["Timestamp"] | null;
            readonly worktree_id: components["schemas"]["Uuid"];
        };
        readonly PortalRelayInviteReceipt: {
            readonly driver_transferred: boolean;
            /** Format: int64 */
            readonly event_seq: number;
            readonly invited_display_name: string;
            readonly invited_user_id: components["schemas"]["Uuid"];
            readonly replayed: boolean;
            /** @enum {string} */
            readonly state: "invited";
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly PortalRelayTransferSummary: {
            readonly candidate_oid: components["schemas"]["LooseGitOid"];
            readonly excluded_paths: readonly string[];
            readonly expires_at?: components["schemas"]["Timestamp"] | null;
            readonly file_manifest_sha256: string;
            readonly manifest: Record<string, never>;
            readonly state: string;
            readonly target_hostname?: string | null;
            readonly target_instance_id: components["schemas"]["Uuid"];
            readonly target_owner_name: string;
            readonly target_owner_user_id?: components["schemas"]["Uuid"] | null;
            readonly transfer_id: components["schemas"]["Uuid"];
        };
        readonly PortalSessionTurnsView: {
            readonly has_newer: boolean;
            readonly has_older: boolean;
            readonly session: Record<string, never>;
            readonly turns: readonly unknown[];
            /** Format: int64 */
            readonly window_end_seq: number;
            /** Format: int64 */
            readonly window_start_seq: number;
        };
        readonly PortalTaskStateView: {
            readonly id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly lock_version: number;
            readonly state: string;
        };
        readonly PortalTaskView: {
            readonly allowed_actions: components["schemas"]["PortalAllowedActions"];
            readonly default_agent_profile: string;
            readonly driver_name?: string | null;
            readonly driver_revision?: number | null;
            readonly driver_user_id?: components["schemas"]["Uuid"] | null;
            readonly execution_mode: components["schemas"]["ExecutionMode"];
            readonly host_instance_id?: components["schemas"]["Uuid"] | null;
            readonly id: components["schemas"]["Uuid"];
            readonly inserted_at?: components["schemas"]["Timestamp"] | null;
            /** Format: int64 */
            readonly lock_version: number;
            readonly mode_generation?: number | null;
            /** Format: int64 */
            readonly number: number;
            readonly project_id: components["schemas"]["Uuid"];
            readonly project_name?: string | null;
            readonly project_slug?: string | null;
            readonly reference: string;
            /** Format: int64 */
            readonly room_seq: number;
            readonly state: string;
            /** Format: int64 */
            readonly state_version: number;
            readonly title: string;
            readonly updated_at?: components["schemas"]["Timestamp"] | null;
            readonly workroom_id?: components["schemas"]["Uuid"] | null;
        };
        readonly PortalTeammate: {
            readonly display_name: string;
            readonly email?: string | null;
            readonly id: components["schemas"]["Uuid"];
        };
        readonly PortalWorkroomOverviewView: {
            readonly active_runs: readonly components["schemas"]["PortalActiveRun"][];
            readonly allowed_actions: components["schemas"]["PortalAllowedActions"];
            readonly default_agent_profile: string;
            readonly driver_name?: string | null;
            /** Format: int64 */
            readonly driver_revision: number;
            readonly driver_user_id?: components["schemas"]["Uuid"] | null;
            readonly execution_mode: components["schemas"]["ExecutionMode"];
            readonly gdd_stage_subject_oid?: components["schemas"]["LooseGitOid"] | null;
            readonly host_hostname?: string | null;
            readonly host_instance_id?: components["schemas"]["Uuid"] | null;
            /** Format: int64 */
            readonly mode_generation: number;
            readonly owned_instances: readonly components["schemas"]["PortalOwnedInstance"][];
            readonly pending_approvals: readonly components["schemas"]["PortalPendingApproval"][];
            readonly project_id: components["schemas"]["Uuid"];
            readonly project_slug?: string | null;
            readonly reference: string;
            readonly relay_transfers: readonly components["schemas"]["PortalRelayTransferSummary"][];
            readonly state: string;
            /** Format: int64 */
            readonly state_version: number;
            readonly task_id?: components["schemas"]["Uuid"] | null;
            readonly teammates: readonly components["schemas"]["PortalTeammate"][];
            readonly title: string;
            readonly workroom_id: components["schemas"]["Uuid"];
            readonly worktree_id?: components["schemas"]["Uuid"] | null;
            readonly worktree_path?: string | null;
        };
        readonly PortalWorkroomSummary: {
            readonly execution_mode: components["schemas"]["ExecutionMode"];
            readonly harness: string;
            readonly id: components["schemas"]["Uuid"];
            readonly reference: string;
            /** Format: int64 */
            readonly room_seq: number;
            readonly state: string;
            readonly task_id?: components["schemas"]["Uuid"] | null;
            readonly title: string;
            readonly updated_at?: components["schemas"]["Timestamp"] | null;
        };
        readonly PosterAuthorizationRequest: {
            readonly actor: string;
            /** @enum {string} */
            readonly provider: "github" | "azure_devops";
        };
        readonly PostMessageRequest: {
            readonly body: string;
            readonly client_msg_id: string;
            readonly readonly_targets?: readonly string[];
            readonly thread_id?: components["schemas"]["Uuid"];
        };
        readonly ProtocolVersion: string;
        readonly PrReviewAdmitReceipt: {
            readonly action_key: string;
            /** @enum {string} */
            readonly admission_disposition: "fresh" | "replay_readback_only";
            readonly body_markdown: string;
            readonly commit_oid: components["schemas"]["LooseGitOid"];
            readonly event?: string | null;
            readonly expected_actor?: string | null;
            readonly iteration_id: string | null;
            readonly organization: string | null;
            /** Format: int64 */
            readonly pr_number: number;
            readonly project: string | null;
            readonly provider: string;
            readonly repository: string;
            readonly repository_id?: string | null;
            readonly request_id: components["schemas"]["Uuid"];
            readonly schema_version: string;
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly PrReviewAdmitRequest: {
            readonly attempt_id?: string;
        };
        readonly PrReviewPacket: {
            readonly base_oid: components["schemas"]["GitOid"];
            readonly diff: string;
            readonly docs: readonly components["schemas"]["PrReviewPacketDocsItemValue"][];
            readonly files: readonly components["schemas"]["PrReviewPacketFilesItemValue"][];
            readonly files_truncated?: boolean;
            readonly head_oid: components["schemas"]["GitOid"];
            /** Format: int64 */
            readonly included_files?: number;
            readonly is_draft: boolean;
            readonly packet_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly pr_number: number;
            /** @enum {string} */
            readonly provider: "github" | "azure_devops";
            readonly repository: string;
            /** Format: int64 */
            readonly scanned_files?: number;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.pr_review_packet";
            /** Format: int64 */
            readonly total_changed_files?: number;
            readonly total_changed_files_unknown?: boolean;
            /** Format: int64 */
            readonly trigger_policy_rev: number;
            readonly untrusted_metadata: string;
        };
        readonly PrReviewPacketDocsItemValue: {
            readonly content: string;
            readonly path: string;
        };
        readonly PrReviewPacketFilesItemValue: {
            readonly blob_sha256: components["schemas"]["Sha256Hex"];
            readonly content: string;
            readonly path: string;
            /** Format: int64 */
            readonly size: number;
        };
        readonly PrReviewPendingRequest: {
            readonly action_key: string;
            readonly head_oid?: components["schemas"]["LooseGitOid"] | null;
            readonly id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly pr_number: number;
            readonly provider: string;
            readonly repository: string;
            readonly state: string;
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly PrReviewPendingView: {
            readonly requests: readonly components["schemas"]["PrReviewPendingRequest"][];
        };
        readonly PrReviewReceiptAck: {
            readonly id: string;
            /** @enum {string} */
            readonly kind: "pr_review_poster";
            /** @enum {string} */
            readonly outcome: "accepted" | "replayed";
            readonly state: string;
        };
        readonly PrReviewResult: {
            readonly findings: readonly components["schemas"]["PrReviewResultFindingsItemValue"][];
            readonly packet_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.pr_review_result";
            readonly summary_markdown: string;
        };
        readonly PrReviewResultFindingsItemValue: {
            readonly body: string;
            /** Format: int64 */
            readonly line: number;
            readonly path: string;
            /** @enum {string} */
            readonly severity: "info" | "low" | "medium" | "high" | "critical";
        };
        readonly PrReviewSubmission: components["schemas"]["PrReviewSubmissionGithub"] | components["schemas"]["PrReviewSubmissionAzure"];
        readonly PrReviewSubmissionAzure: {
            readonly action_key: string;
            /** @enum {string} */
            readonly admission_disposition: "fresh" | "replay_readback_only";
            readonly body_markdown: string;
            readonly commit_oid: components["schemas"]["GitOid"];
            /** @enum {string} */
            readonly event: "COMMENT";
            readonly expected_actor?: string | null;
            /** Format: int64 */
            readonly iteration_id: number;
            readonly organization: string;
            /** Format: int64 */
            readonly pr_number: number;
            readonly project: string;
            /** @enum {string} */
            readonly provider: "azure_devops";
            readonly repository: string;
            readonly repository_id: string;
            readonly request_id?: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.pr_review_submission";
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly PrReviewSubmissionCommon: {
            readonly action_key: string;
            /** @enum {string} */
            readonly admission_disposition: "fresh" | "replay_readback_only";
            readonly body_markdown: string;
            readonly commit_oid: components["schemas"]["GitOid"];
            /** @enum {string} */
            readonly event: "COMMENT";
            readonly expected_actor?: string | null;
            /** Format: int64 */
            readonly pr_number: number;
            readonly repository: string;
            readonly request_id?: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.pr_review_submission";
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly PrReviewSubmissionGithub: {
            readonly action_key: string;
            /** @enum {string} */
            readonly admission_disposition: "fresh" | "replay_readback_only";
            readonly body_markdown: string;
            readonly commit_oid: components["schemas"]["GitOid"];
            /** @enum {string} */
            readonly event: "COMMENT";
            readonly expected_actor?: string | null;
            readonly iteration_id?: number | null;
            readonly organization?: string | null;
            /** Format: int64 */
            readonly pr_number: number;
            readonly project?: string | null;
            /** @enum {string} */
            readonly provider: "github";
            readonly repository: string;
            readonly repository_id?: string | null;
            readonly request_id?: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.pr_review_submission";
            readonly task_id: components["schemas"]["Uuid"];
        };
        readonly QuarantinedTombstone: {
            readonly id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly kind: "quarantined_tombstone";
            readonly occurred_at: components["schemas"]["Timestamp"];
            readonly redacted_event_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly seq: number;
        };
        readonly RecallTokenRequest: {
            /** Format: int64 */
            readonly expires_in_seconds?: number;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.recall_token_request";
        };
        readonly ReceiptAck: {
            readonly id: string;
            /** @enum {string} */
            readonly kind: "stop_proof" | "external_effect";
            /** @enum {string} */
            readonly outcome: "accepted" | "replayed";
            readonly replayed: boolean;
        };
        readonly ReceiptLossNote: string;
        readonly Receipts: components["schemas"]["SwitchReceipt"] | components["schemas"]["GddStageReceipt"];
        readonly RedactEventRequest: {
            readonly client_command_id?: string;
            readonly reason?: string;
            /** Format: int64 */
            readonly seq?: number;
        };
        readonly RelayCompleteRequest: {
            readonly target_worktree_id: components["schemas"]["Uuid"];
            readonly verified_candidate_oid: components["schemas"]["GitOid"];
            readonly verified_manifest_sha256: components["schemas"]["Sha256Hex"];
        };
        readonly RelayConsentRequest: {
            readonly candidate_oid: components["schemas"]["GitOid"];
            readonly file_manifest_sha256: components["schemas"]["Sha256Hex"];
            readonly target_instance_id: components["schemas"]["Uuid"];
        };
        readonly RelayEnvelope: {
            readonly candidate_oid: components["schemas"]["GitOid"];
            readonly consent: components["schemas"]["RelayEnvelopeConsentValue"];
            /** @enum {string} */
            readonly destination: "github" | "azure_devops";
            readonly expires_at: components["schemas"]["Timestamp"];
            /** Format: int64 */
            readonly file_count: number;
            readonly relay_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.relay_envelope";
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly RelayEnvelopeConsentValue: {
            readonly approved_at: components["schemas"]["Timestamp"];
            readonly approved_by: components["schemas"]["Uuid"];
        };
        readonly RelayInviteRequest: {
            readonly client_command_id?: string;
            readonly note?: string;
            readonly target_user_id: components["schemas"]["Uuid"];
        };
        readonly RelayReconcileRequest: {
            readonly rollback_completed?: boolean;
        };
        readonly RelayReserveRequest: {
            readonly target_worktree_id: components["schemas"]["Uuid"];
        };
        readonly RelayStageRequest: {
            readonly candidate_oid: components["schemas"]["GitOid"];
            readonly excluded_paths?: readonly string[];
            readonly file_manifest_sha256: components["schemas"]["Sha256Hex"];
            readonly manifest?: unknown;
            readonly target_instance_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly ttl_seconds?: number;
        };
        /** @enum {string} */
        readonly RetryDisposition: "never" | "after_refresh" | "backoff" | "reconcile";
        readonly RoomActiveRunProjection: {
            /** @enum {string} */
            readonly access_mode: "writer" | "readonly";
            readonly active_turn_id?: string | null;
            readonly agent_profile?: string | null;
            readonly run_id: components["schemas"]["Uuid"];
            readonly state: string;
        };
        readonly RoomActiveTurn: {
            readonly run_id: components["schemas"]["Uuid"];
            readonly turn_id: string;
        };
        readonly RoomArtifactProjection: {
            readonly artifact_key: string;
            readonly kind: string;
            readonly sha256?: string | null;
            readonly title: string;
            readonly uri?: string | null;
        };
        readonly RoomContractRevisionProjection: {
            readonly body: string;
            /** Format: int64 */
            readonly revision: number;
        };
        readonly RoomDiffProjection: {
            readonly branch?: string;
            /** Format: int64 */
            readonly changed_paths: number;
            readonly diff_stat?: string;
            readonly dirty: boolean;
            readonly head: components["schemas"]["LooseGitOid"];
            readonly patch_preview?: string;
            readonly reported_at?: components["schemas"]["Timestamp"] | null;
            readonly run_id?: components["schemas"]["Uuid"] | null;
        };
        readonly RoomDriverProjection: {
            readonly execution_mode: components["schemas"]["ExecutionMode"];
            /** Format: int64 */
            readonly mode_generation: number;
            /** Format: int64 */
            readonly revision: number;
            readonly user_id: components["schemas"]["Uuid"];
        };
        readonly RoomEvent: components["schemas"]["RoomEventMessage"] | components["schemas"]["RoomEventHeldDraft"] | components["schemas"]["RoomEventRedactionApplied"] | components["schemas"]["RoomEventThreadSummary"] | components["schemas"]["RoomEventPlanUpdated"] | components["schemas"]["RoomEventContractUpdated"] | components["schemas"]["RoomEventDriverChanged"] | components["schemas"]["RoomEventRelayState"] | components["schemas"]["RoomEventSwitchReceipt"] | components["schemas"]["RoomEventApprovalState"] | components["schemas"]["RoomEventSystemNotice"];
        readonly RoomEventApprovalState: {
            /** Format: int64 */
            readonly archive_incarnation_seq?: number;
            readonly archive_session_id?: components["schemas"]["Uuid"];
            readonly archive_turn_id?: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly archive_turn_seq?: number;
            readonly author_agent_profile?: string;
            /** @enum {string} */
            readonly author_kind: "user" | "agent" | "system";
            readonly author_user_id?: components["schemas"]["Uuid"];
            readonly client_msg_id?: string;
            readonly id: components["schemas"]["Uuid"];
            readonly is_quarantined?: boolean;
            /** @enum {string} */
            readonly kind: "approval_state";
            readonly occurred_at: components["schemas"]["Timestamp"];
            readonly payload: components["schemas"]["RoomEventApprovalStatePayload"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.room_event";
            /** Format: int64 */
            readonly seq: number;
            readonly source_run_id?: components["schemas"]["Uuid"];
            readonly source_turn_id?: string;
            readonly thread_id?: components["schemas"]["Uuid"];
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly RoomEventApprovalStatePayload: {
            readonly approval_request_id: components["schemas"]["Uuid"];
            readonly command?: string;
            readonly command_id?: components["schemas"]["Uuid"];
            readonly run_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly status: "pending" | "approved" | "rejected" | "expired";
            readonly summary?: string;
            readonly tool?: string;
            readonly tool_name?: string;
            readonly turn_id: string;
        };
        readonly RoomEventCommon: {
            /** Format: int64 */
            readonly archive_incarnation_seq?: number;
            readonly archive_session_id?: components["schemas"]["Uuid"];
            readonly archive_turn_id?: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly archive_turn_seq?: number;
            readonly author_agent_profile?: string;
            /** @enum {string} */
            readonly author_kind: "user" | "agent" | "system";
            readonly author_user_id?: components["schemas"]["Uuid"];
            readonly client_msg_id?: string;
            readonly id: components["schemas"]["Uuid"];
            readonly is_quarantined?: boolean;
            readonly occurred_at: components["schemas"]["Timestamp"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.room_event";
            /** Format: int64 */
            readonly seq: number;
            readonly source_run_id?: components["schemas"]["Uuid"];
            readonly source_turn_id?: string;
            readonly thread_id?: components["schemas"]["Uuid"];
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly RoomEventContractUpdated: {
            /** Format: int64 */
            readonly archive_incarnation_seq?: number;
            readonly archive_session_id?: components["schemas"]["Uuid"];
            readonly archive_turn_id?: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly archive_turn_seq?: number;
            readonly author_agent_profile?: string;
            /** @enum {string} */
            readonly author_kind: "user" | "agent" | "system";
            readonly author_user_id?: components["schemas"]["Uuid"];
            readonly client_msg_id?: string;
            readonly id: components["schemas"]["Uuid"];
            readonly is_quarantined?: boolean;
            /** @enum {string} */
            readonly kind: "contract_updated";
            readonly occurred_at: components["schemas"]["Timestamp"];
            readonly payload: components["schemas"]["RoomEventContractUpdatedPayload"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.room_event";
            /** Format: int64 */
            readonly seq: number;
            readonly source_run_id?: components["schemas"]["Uuid"];
            readonly source_turn_id?: string;
            readonly thread_id?: components["schemas"]["Uuid"];
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly RoomEventContractUpdatedPayload: {
            readonly body?: string;
            /** Format: int64 */
            readonly revision?: number;
            readonly summary?: string;
        };
        readonly RoomEventDriverChanged: {
            /** Format: int64 */
            readonly archive_incarnation_seq?: number;
            readonly archive_session_id?: components["schemas"]["Uuid"];
            readonly archive_turn_id?: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly archive_turn_seq?: number;
            readonly author_agent_profile?: string;
            /** @enum {string} */
            readonly author_kind: "user" | "agent" | "system";
            readonly author_user_id?: components["schemas"]["Uuid"];
            readonly client_msg_id?: string;
            readonly id: components["schemas"]["Uuid"];
            readonly is_quarantined?: boolean;
            /** @enum {string} */
            readonly kind: "driver_changed";
            readonly occurred_at: components["schemas"]["Timestamp"];
            readonly payload: components["schemas"]["RoomEventDriverChangedPayload"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.room_event";
            /** Format: int64 */
            readonly seq: number;
            readonly source_run_id?: components["schemas"]["Uuid"];
            readonly source_turn_id?: string;
            readonly thread_id?: components["schemas"]["Uuid"];
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly RoomEventDriverChangedPayload: {
            readonly base_branch?: string;
            /** Format: int64 */
            readonly driver_revision: number;
            readonly driver_user_id: components["schemas"]["Uuid"];
            readonly execution_mode?: components["schemas"]["ExecutionMode"];
            /** Format: int64 */
            readonly mode_generation: number;
            readonly previous_driver_user_id: components["schemas"]["Uuid"] | null;
            readonly reason: string;
        };
        readonly RoomEventFrame: {
            /** @enum {string} */
            readonly event: "room:event";
            readonly payload: components["schemas"]["RoomEventFramePayload"];
        };
        readonly RoomEventFramePayload: components["schemas"]["RoomEvent"] | components["schemas"]["QuarantinedTombstone"];
        readonly RoomEventHeldDraft: {
            /** Format: int64 */
            readonly archive_incarnation_seq?: number;
            readonly archive_session_id?: components["schemas"]["Uuid"];
            readonly archive_turn_id?: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly archive_turn_seq?: number;
            readonly author_agent_profile?: string;
            /** @enum {string} */
            readonly author_kind: "user" | "agent" | "system";
            readonly author_user_id?: components["schemas"]["Uuid"];
            readonly client_msg_id?: string;
            readonly id: components["schemas"]["Uuid"];
            readonly is_quarantined?: boolean;
            /** @enum {string} */
            readonly kind: "held_draft";
            readonly occurred_at: components["schemas"]["Timestamp"];
            readonly payload: components["schemas"]["RoomEventHeldDraftPayload"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.room_event";
            /** Format: int64 */
            readonly seq: number;
            readonly source_run_id?: components["schemas"]["Uuid"];
            readonly source_turn_id?: string;
            readonly thread_id?: components["schemas"]["Uuid"];
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly RoomEventHeldDraftPayload: {
            readonly body: string;
            /** Format: int64 */
            readonly observed_room_seq: number;
            /** Format: int64 */
            readonly room_seq: number;
            readonly turn_id: string;
        };
        readonly RoomEventMessage: {
            /** Format: int64 */
            readonly archive_incarnation_seq?: number;
            readonly archive_session_id?: components["schemas"]["Uuid"];
            readonly archive_turn_id?: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly archive_turn_seq?: number;
            readonly author_agent_profile?: string;
            /** @enum {string} */
            readonly author_kind: "user" | "agent" | "system";
            readonly author_user_id?: components["schemas"]["Uuid"];
            readonly client_msg_id?: string;
            readonly id: components["schemas"]["Uuid"];
            readonly is_quarantined?: boolean;
            /** @enum {string} */
            readonly kind: "message";
            readonly occurred_at: components["schemas"]["Timestamp"];
            readonly payload: components["schemas"]["RoomEventMessagePayload"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.room_event";
            /** Format: int64 */
            readonly seq: number;
            readonly source_run_id?: components["schemas"]["Uuid"];
            readonly source_turn_id?: string;
            readonly thread_id?: components["schemas"]["Uuid"];
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly RoomEventMessagePayload: {
            readonly body: string;
            readonly dispositions?: Record<string, never>;
            readonly mentions?: readonly string[];
            /** @enum {string} */
            readonly mode?: "writer" | "readonly";
            readonly notified_user_ids?: readonly components["schemas"]["Uuid"][];
            /** @enum {string} */
            readonly origin?: "human" | "automation";
        };
        readonly RoomEventPlanUpdated: {
            /** Format: int64 */
            readonly archive_incarnation_seq?: number;
            readonly archive_session_id?: components["schemas"]["Uuid"];
            readonly archive_turn_id?: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly archive_turn_seq?: number;
            readonly author_agent_profile?: string;
            /** @enum {string} */
            readonly author_kind: "user" | "agent" | "system";
            readonly author_user_id?: components["schemas"]["Uuid"];
            readonly client_msg_id?: string;
            readonly id: components["schemas"]["Uuid"];
            readonly is_quarantined?: boolean;
            /** @enum {string} */
            readonly kind: "plan_updated";
            readonly occurred_at: components["schemas"]["Timestamp"];
            readonly payload: components["schemas"]["RoomEventPlanUpdatedPayload"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.room_event";
            /** Format: int64 */
            readonly seq: number;
            readonly source_run_id?: components["schemas"]["Uuid"];
            readonly source_turn_id?: string;
            readonly thread_id?: components["schemas"]["Uuid"];
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly RoomEventPlanUpdatedPayload: {
            readonly items: readonly components["schemas"]["RoomPlanItem"][];
            /** @enum {string} */
            readonly state: "pending" | "in_progress" | "done" | "blocked";
            readonly updated_item_key: string;
        };
        readonly RoomEventRedactionApplied: {
            /** Format: int64 */
            readonly archive_incarnation_seq?: number;
            readonly archive_session_id?: components["schemas"]["Uuid"];
            readonly archive_turn_id?: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly archive_turn_seq?: number;
            readonly author_agent_profile?: string;
            /** @enum {string} */
            readonly author_kind: "user" | "agent" | "system";
            readonly author_user_id?: components["schemas"]["Uuid"];
            readonly client_msg_id?: string;
            readonly id: components["schemas"]["Uuid"];
            readonly is_quarantined?: boolean;
            /** @enum {string} */
            readonly kind: "redaction_applied";
            readonly occurred_at: components["schemas"]["Timestamp"];
            readonly payload: components["schemas"]["RoomEventRedactionAppliedPayload"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.room_event";
            /** Format: int64 */
            readonly seq: number;
            readonly source_run_id?: components["schemas"]["Uuid"];
            readonly source_turn_id?: string;
            readonly thread_id?: components["schemas"]["Uuid"];
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly RoomEventRedactionAppliedPayload: {
            readonly reason?: string | null;
            /** Format: int64 */
            readonly redaction_version: number;
            readonly target_event_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly target_seq: number;
        };
        readonly RoomEventRelayState: {
            /** Format: int64 */
            readonly archive_incarnation_seq?: number;
            readonly archive_session_id?: components["schemas"]["Uuid"];
            readonly archive_turn_id?: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly archive_turn_seq?: number;
            readonly author_agent_profile?: string;
            /** @enum {string} */
            readonly author_kind: "user" | "agent" | "system";
            readonly author_user_id?: components["schemas"]["Uuid"];
            readonly client_msg_id?: string;
            readonly id: components["schemas"]["Uuid"];
            readonly is_quarantined?: boolean;
            /** @enum {string} */
            readonly kind: "relay_state";
            readonly occurred_at: components["schemas"]["Timestamp"];
            readonly payload: components["schemas"]["RoomEventRelayStatePayload"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.room_event";
            /** Format: int64 */
            readonly seq: number;
            readonly source_run_id?: components["schemas"]["Uuid"];
            readonly source_turn_id?: string;
            readonly thread_id?: components["schemas"]["Uuid"];
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly RoomEventRelayStatePayload: {
            readonly body?: string;
            readonly candidate_oid?: components["schemas"]["LooseGitOid"];
            readonly file_manifest_sha256?: components["schemas"]["Sha256Hex"];
            readonly from_run_id?: components["schemas"]["Uuid"];
            readonly invited_display_name?: string;
            readonly invited_user_id?: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly relay_kind: "snapshot_transfer" | "agent_switch" | "in_place_invite";
            readonly relayed_from_user_id?: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly room_seq_cut?: number;
            readonly source_instance_id?: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly state: "consented" | "transferred" | "stopping" | "invited" | "staged" | "reserved" | "reconciled" | "completed" | "aborted";
            readonly switch_id?: components["schemas"]["Uuid"];
            readonly target_instance_id?: components["schemas"]["Uuid"];
            readonly target_worktree_id?: components["schemas"]["Uuid"];
            readonly to_agent_profile?: string;
            readonly transfer_id?: components["schemas"]["Uuid"];
        };
        readonly RoomEventSwitchReceipt: {
            /** Format: int64 */
            readonly archive_incarnation_seq?: number;
            readonly archive_session_id?: components["schemas"]["Uuid"];
            readonly archive_turn_id?: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly archive_turn_seq?: number;
            readonly author_agent_profile?: string;
            /** @enum {string} */
            readonly author_kind: "user" | "agent" | "system";
            readonly author_user_id?: components["schemas"]["Uuid"];
            readonly client_msg_id?: string;
            readonly id: components["schemas"]["Uuid"];
            readonly is_quarantined?: boolean;
            /** @enum {string} */
            readonly kind: "switch_receipt";
            readonly occurred_at: components["schemas"]["Timestamp"];
            readonly payload: components["schemas"]["RoomEventSwitchReceiptPayload"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.room_event";
            /** Format: int64 */
            readonly seq: number;
            readonly source_run_id?: components["schemas"]["Uuid"];
            readonly source_turn_id?: string;
            readonly thread_id?: components["schemas"]["Uuid"];
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly RoomEventSwitchReceiptPayload: {
            readonly fidelity: components["schemas"]["SwitchFidelity"];
            readonly from_run_id: components["schemas"]["Uuid"];
            readonly observed_native_session_id?: string;
            readonly resumed_run_id?: components["schemas"]["Uuid"];
            readonly resumed_turn_id?: string;
            readonly stop_proof: components["schemas"]["SwitchStopProof"];
            readonly switch_id: components["schemas"]["Uuid"];
            readonly to_agent_profile: string;
            readonly worktree_id: components["schemas"]["Uuid"];
        };
        readonly RoomEventSystemNotice: {
            /** Format: int64 */
            readonly archive_incarnation_seq?: number;
            readonly archive_session_id?: components["schemas"]["Uuid"];
            readonly archive_turn_id?: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly archive_turn_seq?: number;
            readonly author_agent_profile?: string;
            /** @enum {string} */
            readonly author_kind: "user" | "agent" | "system";
            readonly author_user_id?: components["schemas"]["Uuid"];
            readonly client_msg_id?: string;
            readonly id: components["schemas"]["Uuid"];
            readonly is_quarantined?: boolean;
            /** @enum {string} */
            readonly kind: "system_notice";
            readonly occurred_at: components["schemas"]["Timestamp"];
            readonly payload: components["schemas"]["RoomEventSystemNoticePayload"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.room_event";
            /** Format: int64 */
            readonly seq: number;
            readonly source_run_id?: components["schemas"]["Uuid"];
            readonly source_turn_id?: string;
            readonly thread_id?: components["schemas"]["Uuid"];
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly RoomEventSystemNoticePayload: {
            readonly agent_profile?: string;
            readonly base_branch?: string;
            readonly body?: string;
            /** Format: int64 */
            readonly contract_revision?: number;
            readonly error?: string | null;
            readonly evidence_verified?: boolean;
            readonly failure_outcome?: string;
            readonly head_changed?: boolean;
            /** Format: int64 */
            readonly mode_generation?: number;
            /** Format: int64 */
            readonly mutated_files?: number;
            readonly mutating_tools?: readonly string[];
            /** @enum {string} */
            readonly notice?: "promoted_to_task" | "writer_no_reply_mutation_receipt" | "readonly_no_reply_unverified_evidence" | "agent_hop_budget_exhausted" | "agent_switch_aborted" | "gdd_stage_enqueued";
            readonly previous_stage?: string;
            readonly request_id?: string;
            readonly skipped_targets?: readonly string[];
            readonly stage?: string;
            readonly state?: string;
            readonly subject_commit_oid?: components["schemas"]["GitOid"];
            readonly switch_id?: components["schemas"]["Uuid"];
            readonly task_id?: components["schemas"]["Uuid"];
            readonly to_agent_profile?: string;
            readonly untrusted?: boolean;
        };
        readonly RoomEventThreadSummary: {
            /** Format: int64 */
            readonly archive_incarnation_seq?: number;
            readonly archive_session_id?: components["schemas"]["Uuid"];
            readonly archive_turn_id?: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly archive_turn_seq?: number;
            readonly author_agent_profile?: string;
            /** @enum {string} */
            readonly author_kind: "user" | "agent" | "system";
            readonly author_user_id?: components["schemas"]["Uuid"];
            readonly client_msg_id?: string;
            readonly id: components["schemas"]["Uuid"];
            readonly is_quarantined?: boolean;
            /** @enum {string} */
            readonly kind: "thread_summary";
            readonly occurred_at: components["schemas"]["Timestamp"];
            readonly payload: components["schemas"]["RoomEventThreadSummaryPayload"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.room_event";
            /** Format: int64 */
            readonly seq: number;
            readonly source_run_id?: components["schemas"]["Uuid"];
            readonly source_turn_id?: string;
            readonly thread_id?: components["schemas"]["Uuid"];
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly RoomEventThreadSummaryPayload: {
            readonly body: string;
            readonly thread_id: components["schemas"]["Uuid"];
        };
        readonly RoomGddStageProjection: {
            /** Format: int64 */
            readonly mode_generation: number;
            readonly stage: string;
            readonly state: string;
            readonly subject_commit_oid?: components["schemas"]["LooseGitOid"] | null;
        };
        readonly RoomHeldDraftRequest: {
            readonly body: string;
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            readonly observed_native_session_id?: string;
            /** Format: int64 */
            readonly observed_room_seq?: number;
            /** Format: int64 */
            readonly runtime_epoch: number;
            readonly turn_id: string;
            readonly workroom_id: components["schemas"]["Uuid"];
            readonly workspace_display?: string;
        };
        readonly RoomLatestSwitchProjection: {
            readonly error?: string | null;
            readonly fidelity?: components["schemas"]["SwitchFidelity"] | null;
            readonly from_run_id?: components["schemas"]["Uuid"] | null;
            /** @enum {string} */
            readonly state: "pending" | "stop_proven" | "completed" | "aborted" | "superseded";
            readonly switch_id: components["schemas"]["Uuid"];
            readonly to_agent_profile?: string | null;
            readonly updated_at?: components["schemas"]["Timestamp"] | null;
        };
        readonly RoomMessageRequest: {
            readonly after_content_sha256?: components["schemas"]["Sha256Hex"];
            readonly after_head?: components["schemas"]["LooseGitOid"];
            readonly after_status_sha256?: components["schemas"]["Sha256Hex"];
            readonly before_content_sha256?: components["schemas"]["Sha256Hex"];
            readonly before_head?: components["schemas"]["LooseGitOid"];
            readonly before_status_sha256?: components["schemas"]["Sha256Hex"];
            readonly body: string;
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            readonly head?: components["schemas"]["LooseGitOid"];
            /** Format: int64 */
            readonly mutated_files?: number;
            readonly mutated_paths?: readonly string[];
            readonly mutating_tools?: readonly string[];
            readonly mutation_evidence_status?: string;
            readonly observed_native_session_id?: string;
            /** Format: int64 */
            readonly runtime_epoch: number;
            readonly silence_intent?: boolean;
            readonly thread_id?: components["schemas"]["Uuid"];
            readonly turn_id: string;
            readonly workroom_id: components["schemas"]["Uuid"];
            readonly workspace_display?: string;
        };
        readonly RoomPendingApprovalProjection: {
            readonly approval_id: components["schemas"]["Uuid"];
            readonly payload: components["schemas"]["ApprovalPayload"];
            readonly requested_at?: components["schemas"]["Timestamp"] | null;
            readonly run_id: components["schemas"]["Uuid"];
            readonly status: string;
            readonly turn_id: string;
        };
        readonly RoomPlanItem: {
            readonly item_key: string;
            /** Format: int64 */
            readonly ordinal: number;
            /** @enum {string} */
            readonly state: "pending" | "in_progress" | "done" | "blocked";
            readonly title: string;
        };
        readonly RoomProjection: {
            readonly active_runs: readonly components["schemas"]["RoomActiveRunProjection"][];
            readonly diff: components["schemas"]["RoomDiffProjection"] | null;
            readonly driver: components["schemas"]["RoomDriverProjection"] | null;
            readonly gdd_stage: components["schemas"]["RoomGddStageProjection"] | null;
            readonly latest_switch: components["schemas"]["RoomLatestSwitchProjection"] | null;
            readonly pending_approvals: readonly components["schemas"]["RoomPendingApprovalProjection"][];
            readonly plan: readonly components["schemas"]["RoomPlanItem"][];
            /** Format: int64 */
            readonly state_version: number;
            readonly worktree_claim: components["schemas"]["RoomWorktreeClaimProjection"] | null;
        };
        readonly RoomStateUpdated: {
            readonly active_runs: readonly components["schemas"]["RoomActiveRunProjection"][];
            readonly active_turns: readonly components["schemas"]["RoomActiveTurn"][];
            readonly diff: components["schemas"]["RoomDiffProjection"] | null;
            readonly driver: components["schemas"]["RoomDriverProjection"] | null;
            readonly gdd_stage: components["schemas"]["RoomGddStageProjection"] | null;
            readonly latest_switch: components["schemas"]["RoomLatestSwitchProjection"] | null;
            readonly pending_approvals: readonly components["schemas"]["RoomPendingApprovalProjection"][];
            readonly plan: readonly components["schemas"]["RoomPlanItem"][];
            /** Format: int64 */
            readonly redaction_version: number;
            /** Format: int64 */
            readonly room_seq: number;
            /** Format: int64 */
            readonly state_version: number;
            readonly workroom_id: components["schemas"]["Uuid"];
            readonly worktree_claim: components["schemas"]["RoomWorktreeClaimProjection"] | null;
        };
        readonly RoomStateUpdatedFrame: {
            /** @enum {string} */
            readonly event: "room:state_updated";
            readonly payload: components["schemas"]["RoomStateUpdated"];
        };
        readonly RoomWorktreeClaimProjection: {
            readonly active_switch_id: components["schemas"]["Uuid"] | null;
            readonly fenced_until_stop_of_run_id: components["schemas"]["Uuid"] | null;
            readonly instance_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly lock_version: number;
            readonly owner_run_id: components["schemas"]["Uuid"] | null;
            readonly worktree_id: components["schemas"]["Uuid"];
        };
        readonly RunApprovalReceipt: {
            readonly approval_id: components["schemas"]["Uuid"];
            readonly decision?: ("approved" | "rejected") | null;
            readonly event?: components["schemas"]["RoomEvent"] | null;
            readonly replayed: boolean;
            /** Format: int64 */
            readonly seq?: number;
            readonly state: string;
            readonly status: string;
        };
        readonly RunChunk: {
            /** Format: int64 */
            readonly chunk_seq: number;
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            readonly run_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly runtime_epoch: number;
            readonly text: string;
            readonly turn_id: string;
        };
        readonly RunCommand: components["schemas"]["RunCommandSteer"] | components["schemas"]["RunCommandAbort"] | components["schemas"]["RunCommandApproveTool"];
        readonly RunCommandAbort: {
            /** Format: int64 */
            readonly command_seq: number;
            readonly covered_room_seq?: number | null;
            /** @enum {string} */
            readonly kind: "abort";
            readonly payload: components["schemas"]["RunCommandAbortPayload"];
            readonly run_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.run_command";
        };
        readonly RunCommandAbortPayload: {
            readonly reason: string;
            readonly switch_id?: components["schemas"]["Uuid"];
        };
        readonly RunCommandAck: {
            readonly claim_id: components["schemas"]["Uuid"];
            readonly command_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly command_seq: number;
            /** Format: int64 */
            readonly generation: number;
            /** @enum {string} */
            readonly outcome?: "applied" | "rejected" | "unknown";
            readonly run_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly runtime_epoch: number;
        };
        readonly RunCommandApproveTool: {
            /** Format: int64 */
            readonly command_seq: number;
            readonly covered_room_seq?: number | null;
            /** @enum {string} */
            readonly kind: "approve_tool";
            readonly payload: components["schemas"]["RunCommandApproveToolPayload"];
            readonly run_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.run_command";
        };
        readonly RunCommandApproveToolPayload: {
            readonly approval_request_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly decision: "approved" | "rejected";
            readonly resolved_by_user_id: components["schemas"]["Uuid"];
            readonly run_id: components["schemas"]["Uuid"];
            readonly turn_id: string;
        };
        readonly RunCommandFrame: {
            /** @enum {string} */
            readonly event: "run:command";
            readonly payload: components["schemas"]["RunCommandFramePayload"];
        };
        readonly RunCommandFrameAbort: {
            /** Format: int64 */
            readonly command_seq: number;
            readonly covered_room_seq?: number | null;
            readonly id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly kind: "abort";
            readonly payload: components["schemas"]["RunCommandAbortPayload"];
            readonly run_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly schema_version?: "symmetry.v2.run_command";
        };
        readonly RunCommandFrameApproveTool: {
            /** Format: int64 */
            readonly command_seq: number;
            readonly covered_room_seq?: number | null;
            readonly id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly kind: "approve_tool";
            readonly payload: components["schemas"]["RunCommandApproveToolPayload"];
            readonly run_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly schema_version?: "symmetry.v2.run_command";
        };
        readonly RunCommandFramePayload: components["schemas"]["RunCommandFrameSteer"] | components["schemas"]["RunCommandFrameAbort"] | components["schemas"]["RunCommandFrameApproveTool"];
        readonly RunCommandFrameSteer: {
            /** Format: int64 */
            readonly command_seq: number;
            /** Format: int64 */
            readonly covered_room_seq: number;
            readonly id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly kind: "steer";
            readonly payload: components["schemas"]["RunCommandSteerPayload"];
            readonly run_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly schema_version?: "symmetry.v2.run_command";
        };
        readonly RunCommandSteer: {
            /** Format: int64 */
            readonly command_seq: number;
            /** Format: int64 */
            readonly covered_room_seq: number;
            /** @enum {string} */
            readonly kind: "steer";
            readonly payload: components["schemas"]["RunCommandSteerPayload"];
            readonly run_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.run_command";
        };
        readonly RunCommandSteerPayload: {
            readonly body: string;
            readonly relayed_by_user_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly source_event_seq: number;
            readonly target_agent_profile: string;
            readonly target_turn_id: string;
        };
        readonly RunDriverReceipt: {
            readonly abort_commands: readonly unknown[];
            /** Format: int64 */
            readonly driver_revision: number;
            readonly event: unknown;
            /** Format: int64 */
            readonly event_seq: number;
            readonly fenced_effects: readonly unknown[];
            readonly mode_generation?: number | null;
            readonly pausing: boolean;
            readonly replayed: boolean;
        };
        readonly RunFence: {
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            readonly instance_id: components["schemas"]["Uuid"];
            readonly lease_token: string;
            readonly run_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly runtime_epoch: number;
        };
        readonly RunFenceFields: {
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            /** Format: int64 */
            readonly runtime_epoch: number;
        };
        readonly RunFenceTuple: {
            readonly authority: readonly [
                string,
                number,
                string,
                number,
                string,
                string
            ];
        };
        readonly RunGddControlReceipt: {
            readonly base_branch: string;
            readonly bundle_revision_id: components["schemas"]["Uuid"];
            readonly check_policy_sha256: string;
            /** Format: int64 */
            readonly contract_rev: number;
            /** Format: int64 */
            readonly driver_revision: number;
            readonly event: unknown;
            /** Format: int64 */
            readonly event_seq: number;
            readonly execution_request_id: components["schemas"]["Uuid"];
            readonly first_stage: string;
            /** Format: int64 */
            readonly mode_generation: number;
            readonly replayed: boolean;
            readonly required_stages: readonly string[];
        };
        readonly RunHeldDraftReceipt: {
            /** Format: int64 */
            readonly attempt?: number;
            readonly event?: components["schemas"]["RoomEvent"] | null;
            readonly reconcile_request_id?: components["schemas"]["Uuid"] | null;
            readonly replayed?: boolean;
            /** Format: int64 */
            readonly seq: number;
            readonly state: string;
        };
        readonly RunProgressReceipt: {
            readonly lease_expires_at: components["schemas"]["Timestamp"];
            /** Format: int64 */
            readonly observed_room_seq: number;
            readonly run_id: components["schemas"]["Uuid"];
        };
        readonly RunProgressRequest: {
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            /** Format: int64 */
            readonly observed_room_seq: number;
            /** Format: int64 */
            readonly runtime_epoch: number;
        };
        readonly RunRoomMessageReceipt: {
            readonly event: components["schemas"]["RoomEvent"] | null;
            /** Format: int64 */
            readonly room_seq: number;
            readonly seq: number | null;
            readonly silent: boolean;
            readonly wakeups: readonly unknown[];
        };
        readonly RunStartTurnReceipt: {
            readonly canonical_seed_json: string;
            /** Format: int64 */
            readonly observed_room_seq: number;
            /** Format: int64 */
            readonly redaction_version: number;
            readonly replayed: boolean;
            /** Format: int64 */
            readonly room_seq: number;
            readonly run_id: components["schemas"]["Uuid"];
            readonly seed_sha256: string;
            /** Format: int64 */
            readonly state_version: number;
            readonly turn_id: string;
        };
        readonly RunSteerAppliedReceipt: {
            readonly advanced?: boolean;
            readonly command_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly outcome: "applied";
            readonly replayed: boolean;
            /** Format: int64 */
            readonly seq: number;
        };
        readonly RunSteerUnappliedReceipt: {
            readonly command_state: string;
            /** @enum {string} */
            readonly disposition: "wake" | "steer_unknown";
            readonly outcome: "not_applied_proven" | "unknown";
            readonly replayed: boolean;
        };
        readonly RunTokenDelta: {
            /** Format: int64 */
            readonly chunk_seq: number;
            readonly run_id: components["schemas"]["Uuid"];
            readonly tentative?: boolean;
            readonly text: string;
            readonly turn_id: string;
        };
        readonly RunTokenDeltaFrame: {
            /** @enum {string} */
            readonly event: "run:token_delta";
            readonly payload: components["schemas"]["RunTokenDelta"];
        };
        readonly RunTurnEnded: {
            /** @enum {string} */
            readonly outcome: "completed" | "no_reply" | "aborted" | "failed";
            readonly run_id: components["schemas"]["Uuid"];
            readonly turn_id: string;
        };
        readonly RunTurnEndedFrame: {
            /** @enum {string} */
            readonly event: "run:turn_ended";
            readonly payload: components["schemas"]["RunTurnEnded"];
        };
        readonly RunTurnStartedBroadcast: {
            /** Format: int64 */
            readonly redaction_version: number;
            /** Format: int64 */
            readonly room_seq: number;
            readonly run_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly state_version: number;
            readonly turn_id: string;
        };
        readonly RunTurnStartedFrame: {
            /** @enum {string} */
            readonly event: "run:turn_started";
            readonly payload: components["schemas"]["RunTurnStartedBroadcast"];
        };
        readonly SessionCheckinRequest: {
            readonly note?: string;
        };
        readonly Sha256Hex: string;
        readonly StartTurnRequest: {
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            /** Format: int64 */
            readonly redaction_version: number;
            /** Format: int64 */
            readonly runtime_epoch: number;
            /** Format: int64 */
            readonly seed_room_seq?: number;
            /** @enum {string} */
            readonly steer_mode?: "native_mid_turn" | "next_turn" | "unsupported";
            readonly turn_id: string;
        };
        readonly SteerAppliedRequest: {
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly covered_room_seq: number;
            /** Format: int64 */
            readonly generation: number;
            /** Format: int64 */
            readonly runtime_epoch: number;
            readonly turn_id: string;
        };
        /** @enum {string} */
        readonly SteerOutcome: "applied" | "not_applied_proven" | "unknown";
        readonly SteerUnappliedRequest: {
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            /** Format: int64 */
            readonly runtime_epoch: number;
            readonly status: "not_applied_proven" | "unknown";
            readonly turn_id: string;
        };
        readonly SwitchAgentRequest: {
            readonly client_command_id?: string;
            /** Format: int64 */
            readonly expected_driver_revision: number;
            readonly from_run_id: components["schemas"]["Uuid"];
            readonly source_session_id?: string;
            readonly task_id?: components["schemas"]["Uuid"];
            readonly to_agent_profile: string;
        };
        readonly SwitchCompletion: {
            readonly error?: string;
            readonly fidelity: components["schemas"]["SwitchCompletionFidelityValue"];
            readonly from_run_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly outcome: "completed" | "aborted";
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.switch_completion";
            readonly stop_proof: components["schemas"]["SwitchCompletionStopProofValue"];
            readonly switch_id: components["schemas"]["Uuid"];
            readonly worktree_id: components["schemas"]["Uuid"];
        };
        readonly SwitchCompletionFidelityValue: {
            readonly converted: boolean;
            readonly installed: boolean;
            readonly loaded: boolean;
            readonly losses: components["schemas"]["SwitchCompletionFidelityValueLossesValue"];
            readonly resumed: boolean | null;
            readonly seeded_target_session_id: string | null;
        };
        readonly SwitchCompletionFidelityValueLossesValue: {
            /** Format: int64 */
            readonly aborted_partial_tool: number;
            /** Format: int64 */
            readonly encrypted_thinking_stripped: number;
            /** Format: int64 */
            readonly fallback_constructed_context: number;
            /** Format: int64 */
            readonly role_flattened: number;
            /** Format: int64 */
            readonly truncated_tool_output: number;
        };
        readonly SwitchCompletionStopProofValue: {
            readonly claim_id?: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation?: number;
            readonly launch_id?: string;
            /** @enum {string} */
            readonly os_mechanism: "windows_job_object" | "linux_process_group" | "systemd_scope";
            readonly owner_session_id?: string;
            readonly receipt_id?: string;
            /** Format: int64 */
            readonly runtime_epoch?: number;
            /** @enum {boolean} */
            readonly wait_stopped: true;
        };
        readonly SwitchFidelity: {
            readonly converted: boolean;
            readonly installed: boolean;
            readonly loaded: boolean;
            readonly losses: components["schemas"]["SwitchFidelityLosses"];
            readonly observed_native_session_id?: string;
            readonly resumed: boolean | null;
            readonly resumed_run_id?: components["schemas"]["Uuid"];
            readonly resumed_turn_id?: string;
            readonly seeded_target_session_id: string | null;
        };
        readonly SwitchFidelityLosses: {
            /** Format: int64 */
            readonly aborted_partial_tool: number;
            /** Format: int64 */
            readonly encrypted_thinking_stripped: number;
            /** Format: int64 */
            readonly fallback_constructed_context: number;
            /** Format: int64 */
            readonly role_flattened: number;
            /** Format: int64 */
            readonly truncated_tool_output: number;
        };
        readonly SwitchReceipt: {
            readonly fidelity: components["schemas"]["SwitchReceiptFidelity"];
            readonly from_run_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.switch_receipt";
            readonly stop_proof: components["schemas"]["SwitchReceiptStopProof"];
            readonly switch_id: components["schemas"]["Uuid"];
            readonly worktree_id: components["schemas"]["Uuid"];
        };
        readonly SwitchReceiptFidelity: {
            readonly converted: boolean;
            readonly installed: boolean;
            readonly loaded: boolean;
            readonly losses: readonly components["schemas"]["ReceiptLossNote"][];
            readonly resumed?: boolean | null;
            readonly seeded_target_session_id?: string;
        };
        readonly SwitchReceiptStopProof: {
            readonly claim_id?: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation?: number;
            readonly launch_id?: string;
            /** @enum {string} */
            readonly os_mechanism: "windows_job_object" | "linux_process_group" | "systemd_scope";
            readonly owner_session_id?: string;
            readonly receipt_id?: string;
            /** Format: int64 */
            readonly runtime_epoch?: number;
            /** @enum {boolean} */
            readonly wait_stopped: true;
        };
        readonly SwitchResumedRequest: {
            readonly native_session_id: string;
            readonly resumed: boolean;
            readonly run_id: components["schemas"]["Uuid"];
            readonly turn_id: string;
        };
        readonly SwitchStopProof: {
            readonly claim_id?: components["schemas"]["Uuid"] | null;
            readonly generation?: number | null;
            readonly launch_id?: string | null;
            /** @enum {string} */
            readonly os_mechanism: "windows_job_object" | "linux_process_group" | "systemd_scope";
            readonly owner_session_id?: string | null;
            readonly receipt_id?: string | null;
            readonly runtime_epoch?: number | null;
            /** @enum {boolean} */
            readonly wait_stopped: true;
        };
        /** Format: uuid */
        readonly "Symmetry.Protocol.Uuid": string;
        readonly TaskArtifactPinReceipt: {
            readonly artifact_key: string;
            readonly kind: string;
            readonly sha256?: string | null;
            readonly task_id: components["schemas"]["Uuid"];
            readonly title: string;
            readonly uri?: string | null;
        };
        readonly TaskRelayStageReceipt: {
            readonly candidate_oid: components["schemas"]["LooseGitOid"];
            readonly expires_at?: components["schemas"]["Timestamp"] | null;
            readonly file_manifest_sha256: string;
            readonly state: string;
            readonly target_instance_id: components["schemas"]["Uuid"];
            readonly task_id: components["schemas"]["Uuid"];
            readonly transfer_id: components["schemas"]["Uuid"];
        };
        readonly TaskSwitchReceipt: {
            readonly abort_command?: unknown;
            readonly approval_events: readonly unknown[];
            readonly event: unknown;
            readonly replayed: boolean;
            readonly state: string;
            readonly switch_id: components["schemas"]["Uuid"];
        };
        readonly TerminalReceipt: {
            /** @enum {string} */
            readonly outcome: "accepted" | "replayed";
            readonly replayed: boolean;
            readonly run_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly state: "succeeded" | "failed" | "stopped";
            readonly transition_id: string;
        };
        readonly TerminalTransition: {
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            readonly outcome?: components["schemas"]["TerminalTransitionOutcomeValue"];
            /** Format: int64 */
            readonly runtime_epoch: number;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.terminal_transition";
            /** @enum {string} */
            readonly state: "succeeded" | "failed" | "stopped";
            readonly transition_id: string;
        };
        readonly TerminalTransitionOutcomeValue: {
            /** Format: int64 */
            readonly exit_code?: number;
            readonly stopped_at?: components["schemas"]["Timestamp"];
            readonly summary?: string;
        };
        readonly ThreadSummarizeRequest: {
            readonly body?: string;
            readonly summary?: string;
        };
        readonly Timestamp: string;
        readonly TimestampNano: string;
        readonly TokenGrant: {
            readonly expires_at: components["schemas"]["Timestamp"];
            readonly token: string;
        };
        readonly UpdatePlanItemRequest: {
            readonly client_command_id: string;
            readonly item_key: string;
            /** @enum {string} */
            readonly state: "pending" | "in_progress" | "done" | "blocked";
        };
        readonly UpdateTaskStateRequest: {
            /** Format: int64 */
            readonly expected_lock_version?: number;
            /** @enum {string} */
            readonly state: "open" | "in_progress" | "in_review" | "blocked" | "done" | "archived";
        };
        /** Format: uuid */
        readonly Uuid: string;
        readonly VcsCustodyAttestationRequest: {
            readonly credential_fingerprint: string;
            readonly isolated_vcs_credential_fingerprint?: string | null;
            readonly isolated_vcs_custody_verified?: boolean;
            readonly isolated_vcs_principal?: string | null;
            readonly isolated_vcs_provider: ("github" | "azure_devops") | null;
            readonly principal: string;
            /** @enum {string} */
            readonly provider: "github" | "azure_devops";
        };
        readonly WebhookAck: {
            readonly delivery_id: string;
            readonly duplicate?: boolean;
            readonly provider?: string;
            readonly request_id?: string | null;
            /** @enum {string} */
            readonly status: "accepted" | "duplicate" | "ignored";
        };
        readonly WebhookEnvelope: {
            readonly event?: string;
            readonly payload: unknown;
        };
        readonly WireError: {
            readonly context?: components["schemas"]["WireErrorContext"];
            readonly detail?: string;
            readonly error: components["schemas"]["ErrorCode"];
            readonly retry: components["schemas"]["RetryDisposition"];
        };
        readonly WireErrorContext: {
            readonly class?: string;
            readonly code?: string;
            /** Format: int64 */
            readonly current_room_seq?: number;
            readonly expected?: string;
            /** Format: int64 */
            readonly expected_chunk_seq?: number;
            readonly field_errors?: Record<string, never>;
            readonly parameter?: string;
            readonly received?: string;
            readonly run_id?: components["schemas"]["Uuid"];
        };
        readonly WorkroomAdmitReceipt: {
            readonly access_mode: string;
            readonly canonical_seed_json: string;
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly epoch_id: number;
            readonly execution_request_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            readonly kind: string;
            readonly launch_id?: string | null;
            readonly lease_expires_at?: components["schemas"]["Timestamp"] | null;
            readonly local_worktree_id?: string | null;
            /** Format: int64 */
            readonly observed_room_seq: number;
            readonly owner_session_id?: string | null;
            readonly receipt_id?: string | null;
            /** Format: int64 */
            readonly redaction_version: number;
            readonly run_id: components["schemas"]["Uuid"];
            readonly run_token: string;
            /** Format: int64 */
            readonly runtime_epoch: number;
            readonly seed_payload: Record<string, never>;
            /** Format: int64 */
            readonly seed_room_seq: number;
            readonly seed_sha256: string;
            readonly stage?: string | null;
            readonly target_agent_profile: string;
            readonly task_id?: components["schemas"]["Uuid"] | null;
            readonly workroom_id: components["schemas"]["Uuid"];
            readonly worktree_id?: components["schemas"]["Uuid"] | null;
        };
        readonly WorkroomAdmitRequest: {
            readonly launch_id?: string;
            readonly receipt_id?: string;
            readonly request_id?: string;
            readonly target_agent_profile?: string;
        };
        readonly WorkroomApprovalReply: {
            readonly approval_id: components["schemas"]["Uuid"];
            readonly command?: components["schemas"]["RunCommandFramePayload"] | null;
            readonly event?: components["schemas"]["RoomEvent"] | null;
            readonly replayed: boolean;
            /** @enum {string} */
            readonly status: "approved" | "rejected";
        };
        readonly WorkroomChunkReply: {
            /** @enum {boolean} */
            readonly accepted: true;
            /** Format: int64 */
            readonly chunk_seq: number;
            readonly run_id: components["schemas"]["Uuid"];
            readonly turn_id: string;
        };
        readonly WorkroomCommandAckReply: {
            /** @enum {boolean} */
            readonly accepted: true;
            readonly command_id: components["schemas"]["Uuid"];
        };
        readonly WorkroomCommandList: {
            readonly commands: readonly components["schemas"]["RunCommandFramePayload"][];
        };
        readonly WorkroomDiffProjectionReceipt: {
            readonly diff: components["schemas"]["RoomDiffProjection"];
            readonly task_id: components["schemas"]["Uuid"];
            readonly workroom_id?: components["schemas"]["Uuid"] | null;
            readonly worktree_id?: components["schemas"]["Uuid"] | null;
        };
        readonly WorkroomEventsPage: {
            /** Format: int64 */
            readonly cut_seq: number;
            readonly events: readonly components["schemas"]["RoomEventFramePayload"][];
            /** Format: int64 */
            readonly redaction_version: number;
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly WorkroomInboxItem: {
            /** Format: int64 */
            readonly event_seq: number;
            readonly id: components["schemas"]["Uuid"];
            readonly inserted_at?: components["schemas"]["Timestamp"] | null;
            readonly kind: string;
            readonly read_at?: components["schemas"]["Timestamp"] | null;
            readonly thread_id?: components["schemas"]["Uuid"] | null;
            readonly workroom_id?: components["schemas"]["Uuid"] | null;
        };
        readonly WorkroomInboxItems: readonly components["schemas"]["WorkroomInboxItem"][];
        readonly WorkroomJoinDeltaEnvelope: {
            readonly active_turns: readonly components["schemas"]["RoomActiveTurn"][];
            readonly events: readonly components["schemas"]["RoomEventFramePayload"][];
            /** @enum {string} */
            readonly mode: "delta";
            readonly projection: components["schemas"]["RoomProjection"];
            /** Format: int64 */
            readonly redaction_version: number;
            /** Format: int64 */
            readonly room_seq: number;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.workroom_join";
            /** Format: int64 */
            readonly state_version: number;
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly WorkroomJoinRequest: {
            /** Format: int64 */
            readonly after_seq?: number;
            readonly protocol_version: components["schemas"]["ProtocolVersion"];
            /** Format: int64 */
            readonly redaction_version?: number;
        };
        readonly WorkroomJoinResponse: components["schemas"]["WorkroomJoinSnapshotEnvelope"] | components["schemas"]["WorkroomJoinDeltaEnvelope"];
        readonly WorkroomJoinSnapshotEnvelope: {
            readonly active_turns: readonly components["schemas"]["RoomActiveTurn"][];
            /** @enum {string} */
            readonly mode: "snapshot";
            /** Format: int64 */
            readonly redaction_version: number;
            /** Format: int64 */
            readonly room_seq: number;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.workroom_join";
            readonly snapshot: components["schemas"]["WorkroomSnapshot"];
            /** Format: int64 */
            readonly state_version: number;
            readonly workroom_id: components["schemas"]["Uuid"];
        };
        readonly WorkroomLiveFrame: components["schemas"]["RoomEventFrame"] | components["schemas"]["RunCommandFrame"] | components["schemas"]["RunTokenDeltaFrame"] | components["schemas"]["RunTurnStartedFrame"] | components["schemas"]["RunTurnEndedFrame"] | components["schemas"]["RoomStateUpdatedFrame"];
        readonly WorkroomMutationAck: {
            readonly client_msg_id?: string | null;
            readonly dispositions?: Record<string, never>;
            readonly epoch_id?: number | null;
            readonly event_id?: components["schemas"]["Uuid"] | null;
            readonly replayed: boolean;
            readonly room_seq?: number | null;
            /** Format: int64 */
            readonly seq: number;
        };
        readonly WorkroomPlanReply: {
            readonly event?: components["schemas"]["RoomEvent"] | null;
            /** Format: int64 */
            readonly event_seq: number;
            readonly plan: readonly components["schemas"]["RoomPlanItem"][];
            readonly replayed: boolean;
        };
        readonly WorkroomPullCommandsRequest: Record<string, never>;
        readonly WorkroomPullEventsRequest: {
            /** Format: int64 */
            readonly after_seq?: number;
            /** Format: int64 */
            readonly redaction_version?: number;
        };
        readonly WorkroomRedactReceipt: {
            readonly event?: components["schemas"]["RoomEvent"] | null;
            /** Format: int64 */
            readonly redaction_version: number;
            readonly replayed: boolean;
        };
        readonly WorkroomRelayCompleteReceipt: {
            readonly candidate_oid: components["schemas"]["LooseGitOid"];
            readonly event?: unknown;
            readonly replayed?: boolean;
            readonly state: string;
            readonly target_instance_id?: components["schemas"]["Uuid"] | null;
            readonly target_worktree_id?: components["schemas"]["Uuid"] | null;
            readonly transfer_id: components["schemas"]["Uuid"];
        };
        readonly WorkroomRelayConsentReceipt: {
            readonly event?: unknown;
            readonly replayed: boolean;
            readonly state: string;
            readonly transfer_id: components["schemas"]["Uuid"];
        };
        readonly WorkroomRelayReconcileReceipt: {
            readonly candidate_oid: components["schemas"]["LooseGitOid"];
            readonly state: string;
            readonly transfer_id: components["schemas"]["Uuid"];
            readonly verified_target_worktree_id?: components["schemas"]["Uuid"] | null;
        };
        readonly WorkroomRelayReserveReceipt: {
            readonly replayed: boolean;
            readonly state: string;
            readonly target_worktree_id?: components["schemas"]["Uuid"] | null;
            readonly transfer_id: components["schemas"]["Uuid"];
        };
        readonly WorkroomRelayTransferView: {
            readonly candidate_oid: components["schemas"]["LooseGitOid"];
            readonly completed_at?: components["schemas"]["Timestamp"] | null;
            readonly consented: boolean;
            readonly consented_at?: components["schemas"]["Timestamp"] | null;
            readonly consented_by_user_id?: components["schemas"]["Uuid"] | null;
            readonly excluded_paths: readonly string[];
            readonly expires_at?: components["schemas"]["Timestamp"] | null;
            readonly file_manifest_sha256: string;
            readonly manifest: Record<string, never>;
            readonly source_instance_id: components["schemas"]["Uuid"];
            readonly source_local_worktree_id: string;
            readonly source_worktree_id: components["schemas"]["Uuid"];
            readonly state: string;
            readonly target_instance_id: components["schemas"]["Uuid"];
            readonly task_id?: components["schemas"]["Uuid"] | null;
            readonly transfer_id: components["schemas"]["Uuid"];
            readonly verified_target_worktree_id?: components["schemas"]["Uuid"] | null;
            readonly workroom_id?: components["schemas"]["Uuid"] | null;
        };
        readonly WorkroomSnapshot: {
            readonly active_runs: readonly components["schemas"]["RoomActiveRunProjection"][];
            readonly artifacts: readonly components["schemas"]["RoomArtifactProjection"][];
            readonly contract_revision: components["schemas"]["RoomContractRevisionProjection"] | null;
            readonly diff: components["schemas"]["RoomDiffProjection"] | null;
            readonly driver: components["schemas"]["RoomDriverProjection"] | null;
            readonly finalized_turns: readonly components["schemas"]["RoomActiveTurn"][];
            readonly gdd_stage: components["schemas"]["RoomGddStageProjection"] | null;
            readonly latest_switch: components["schemas"]["RoomLatestSwitchProjection"] | null;
            readonly pending_approvals: readonly components["schemas"]["RoomPendingApprovalProjection"][];
            readonly plan: readonly components["schemas"]["RoomPlanItem"][];
            readonly recent_events: readonly components["schemas"]["RoomEventFramePayload"][];
            readonly worktree_claim: components["schemas"]["RoomWorktreeClaimProjection"] | null;
        };
        readonly WorkroomSwitchCompletionReceipt: {
            readonly error?: string | null;
            readonly event?: components["schemas"]["RoomEvent"] | null;
            readonly fidelity: components["schemas"]["SwitchFidelity"];
            readonly replayed: boolean;
            readonly state: string;
            readonly switch_id: components["schemas"]["Uuid"];
            readonly wake_request_id?: components["schemas"]["Uuid"] | null;
        };
        readonly WorkroomSwitchHandoff: {
            readonly contract?: string | null;
            readonly from_fence: Record<string, never>;
            readonly from_run_id?: components["schemas"]["Uuid"] | null;
            readonly local_worktree_id?: string | null;
            readonly plan: readonly string[];
            readonly room_seq_cut?: number | null;
            readonly source_end_offset?: number | null;
            readonly source_session_id?: string | null;
            readonly state: string;
            readonly switch_id: components["schemas"]["Uuid"];
            readonly tail_turns: readonly string[];
            readonly task_id: components["schemas"]["Uuid"];
            readonly to_agent_profile?: string | null;
            readonly workroom_id?: components["schemas"]["Uuid"] | null;
            readonly worktree_id: components["schemas"]["Uuid"];
        };
        readonly WorkroomSwitchResumedReceipt: {
            readonly fidelity: components["schemas"]["SwitchFidelity"];
            readonly observed_native_session_id: string;
            readonly replayed: boolean;
            readonly resumed: boolean;
            readonly run_id: components["schemas"]["Uuid"];
            readonly switch_id: components["schemas"]["Uuid"];
            readonly turn_id: string;
        };
        readonly WorkroomThreadSubscription: {
            /** @enum {boolean} */
            readonly subscribed: true;
            readonly thread_id: components["schemas"]["Uuid"];
            readonly user_id: components["schemas"]["Uuid"];
        };
        readonly WorkroomThreadSummary: {
            readonly event: components["schemas"]["RoomEvent"];
            /** Format: int64 */
            readonly seq: number;
            readonly thread_id: components["schemas"]["Uuid"];
        };
        readonly WorktreeAck: {
            readonly instance_id: components["schemas"]["Uuid"];
            readonly local_worktree_id: components["schemas"]["Sha256Hex"];
            /** Format: int64 */
            readonly lock_version: number;
            /** @enum {string} */
            readonly outcome: "created" | "updated" | "retained" | "released";
            readonly owner_run_id?: components["schemas"]["Uuid"] | null;
            readonly owner_session_id?: string | null;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.worktree_ack";
            /** @enum {string} */
            readonly state: "unclaimed" | "writer";
            readonly worktree_id?: components["schemas"]["Uuid"];
        };
        readonly WorktreeClaim: {
            /** @enum {string} */
            readonly access_mode: "writer";
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            readonly launch_id: string;
            readonly local_worktree_id: components["schemas"]["Sha256Hex"];
            /** Format: int64 */
            readonly lock_version?: number;
            readonly owner_run_id: components["schemas"]["Uuid"];
            readonly owner_session_id: string;
            readonly receipt_id?: string;
            /** Format: int64 */
            readonly runtime_epoch: number;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.worktree_claim";
        };
        readonly WorktreeHeartbeat: {
            readonly generated_at: components["schemas"]["TimestampNano"];
            readonly harness: components["schemas"]["WorktreeHeartbeatHarnessProjection"];
            readonly harnesses: readonly components["schemas"]["WorktreeHeartbeatHarnessReport"][];
            readonly instance_id: components["schemas"]["Uuid"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.worktree_heartbeat";
            readonly worktrees: readonly components["schemas"]["WorktreeHeartbeatWorktreeState"][];
        };
        readonly WorktreeHeartbeatAck: {
            readonly accepted_at: components["schemas"]["TimestampNano"];
            readonly bundle: components["schemas"]["WorktreeHeartbeatAckBundleValue"] | null;
            readonly instance_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly registered_worktrees: number;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.worktree_heartbeat_ack";
            readonly team_id?: components["schemas"]["Uuid"];
        };
        readonly WorktreeHeartbeatAckBundleValue: {
            readonly manifest_sha256: components["schemas"]["Sha256Hex"];
            /** Format: int64 */
            readonly revision: number;
            readonly revision_id: components["schemas"]["Uuid"];
        };
        readonly WorktreeHeartbeatCapabilities: {
            readonly approval_bridge: boolean;
            readonly cancel: boolean;
            readonly local_ccc_target: boolean;
            /** @enum {string} */
            readonly readonly_enforcement: "os_sandbox" | "tool_flag_only" | "none";
            readonly resume: boolean;
            readonly start: boolean;
            /** @enum {string} */
            readonly steer_mode: "native_mid_turn" | "next_turn" | "unsupported";
            readonly stream_events: boolean;
            /** @enum {string} */
            readonly usage_reporting: "exact" | "tokens_only" | "unknown";
        };
        readonly WorktreeHeartbeatDrift: {
            readonly merge_required: readonly string[];
            readonly missing: readonly string[];
            readonly modified: readonly string[];
            readonly pending_approval: readonly string[];
            readonly untracked: readonly string[];
        };
        readonly WorktreeHeartbeatHarnessProjection: {
            readonly bundle_revision_id?: components["schemas"]["Uuid"] | null;
            readonly drift: components["schemas"]["WorktreeHeartbeatDrift"];
            readonly manifest_sha256?: components["schemas"]["Sha256Hex"] | null;
            /** Format: int64 */
            readonly pending_merge_proposals: number;
            readonly provenance?: readonly components["schemas"]["WorktreeHeartbeatProvenance"][];
        };
        readonly WorktreeHeartbeatHarnessReport: {
            readonly capabilities: components["schemas"]["WorktreeHeartbeatCapabilities"];
            readonly declared_capabilities: components["schemas"]["WorktreeHeartbeatCapabilities"];
            readonly executable?: string;
            readonly installed: boolean;
            readonly kind: components["schemas"]["HarnessKind"];
            readonly limitations?: readonly string[];
            /** @enum {string} */
            readonly model_source: "listed" | "not_advertised" | "failed";
            readonly models: readonly components["schemas"]["WorktreeHeartbeatHarnessReportModelsItemValue"][];
            readonly output_overflow: boolean;
            readonly probe_errors?: readonly components["schemas"]["WorktreeHeartbeatHarnessReportProbeErrorsItemValue"][];
            readonly probe_timed_out: boolean;
            readonly probed_at: components["schemas"]["TimestampNano"];
            readonly verified: components["schemas"]["WorktreeHeartbeatHarnessReportVerifiedValue"];
            readonly version?: string;
            /** @enum {string} */
            readonly version_source: "executable_probe" | "unparsed";
        };
        readonly WorktreeHeartbeatHarnessReportModelsItemValue: {
            readonly id: string;
            readonly source: string;
        };
        readonly WorktreeHeartbeatHarnessReportProbeErrorsItemValue: {
            readonly code: string;
            readonly detail?: string;
            readonly stage: string;
        };
        readonly WorktreeHeartbeatHarnessReportVerifiedValue: {
            readonly executable_resolved: boolean;
            readonly local_ccc_resolved: boolean;
            readonly version_responded: boolean;
        };
        readonly WorktreeHeartbeatProvenance: {
            readonly artifact_id: string;
            readonly bundle_revision_id: components["schemas"]["Uuid"];
            readonly content_sha256: components["schemas"]["Sha256Hex"];
            /** @enum {string} */
            readonly kind: "skill" | "rule" | "mcp_server" | "profile";
            readonly received_at: components["schemas"]["TimestampNano"];
            readonly scope: string;
            readonly summary: string;
            readonly target_path: string;
        };
        readonly WorktreeHeartbeatReadOnly: {
            readonly branch?: string;
            /** Format: int64 */
            readonly changed_paths: number;
            readonly dirty: boolean;
            readonly head: components["schemas"]["LooseGitOid"];
        };
        readonly WorktreeHeartbeatWorktreeState: {
            readonly claim: components["schemas"]["WorktreeHeartbeatWorktreeStateClaimValue"];
            readonly local_worktree_id: components["schemas"]["Sha256Hex"];
            readonly read_only: components["schemas"]["WorktreeHeartbeatReadOnly"];
            readonly reported_at?: components["schemas"]["TimestampNano"];
        };
        readonly WorktreeHeartbeatWorktreeStateClaimValue: {
            readonly owner_run_id?: components["schemas"]["Uuid"] | null;
            readonly owner_session_id?: string | null;
            /** @enum {string} */
            readonly state: "unclaimed" | "writer";
        };
        readonly WorktreeRegistration: {
            readonly display_path?: string;
            readonly git_common_dir_fs_id?: string;
            readonly git_dir: string;
            readonly git_dir_fs_id: string;
            readonly instance_id: components["schemas"]["Uuid"];
            readonly read_only?: components["schemas"]["WorktreeRegistrationReadOnly"];
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.worktree_registration";
            readonly toplevel: string;
            readonly toplevel_fs_id: string;
            readonly worktree_id: components["schemas"]["Sha256Hex"];
        };
        readonly WorktreeRegistrationReadOnly: {
            readonly branch?: string;
            /** Format: int64 */
            readonly changed_paths: number;
            readonly dirty: boolean;
            readonly head: components["schemas"]["LooseGitOid"];
        };
        readonly WorktreeRelease: {
            readonly claim_id: components["schemas"]["Uuid"];
            /** Format: int64 */
            readonly generation: number;
            readonly launch_id: string;
            readonly local_worktree_id: components["schemas"]["Sha256Hex"];
            readonly owner_run_id: components["schemas"]["Uuid"];
            readonly owner_session_id: string;
            /** Format: int64 */
            readonly runtime_epoch: number;
            /** @enum {string} */
            readonly schema_version: "symmetry.v2.worktree_release";
            readonly stop_proof: components["schemas"]["WorktreeReleaseStopProofValue"];
        };
        readonly WorktreeReleaseStopProofValue: {
            readonly launch_id: string;
            /** @enum {string} */
            readonly os_mechanism: "windows_job_object" | "linux_process_group" | "systemd_scope";
            readonly receipt_id: string;
            /** @enum {boolean} */
            readonly wait_stopped: true;
        };
    };
    responses: never;
    parameters: {
        readonly OptionalIdempotencyHeader: string;
        readonly OptionalProtocolHeaders: components["schemas"]["ProtocolVersion"];
        readonly ProtocolHeaders: components["schemas"]["ProtocolVersion"];
    };
    requestBodies: never;
    headers: never;
    pathItems: never;
};
export type $defs = Record<string, never>;
export interface operations {
    readonly Archive_dreamArchive: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly project_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["ArchiveDreamRequest"];
            };
        };
        readonly responses: {
            /** @description The request has been accepted for processing, but processing has not yet completed. */
            readonly 202: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["ArchiveDreamReceipt"];
                };
            };
        };
    };
    readonly Archive_ingestArchive: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "Content-Encoding"?: string;
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["ArchiveIngestRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["ArchiveIngestResponse"];
                };
            };
        };
    };
    readonly Archive_listArchiveMemoryNotes: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["ArchiveMemoryNoteList"];
                };
            };
        };
    };
    readonly Archive_editMemoryNote: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly note_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["ArchiveMutationRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["ArchiveMemoryNoteRevisionView"];
                };
            };
        };
    };
    readonly Archive_supersedeMemoryNote: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly note_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["ArchiveMutationRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["ArchiveSupersedeNoteView"];
                };
            };
        };
    };
    readonly Archive_approveMemoryRevision: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly revision_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["ArchiveMutationRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["ArchiveMemoryNoteRevisionView"];
                };
            };
        };
    };
    readonly Archive_rejectMemoryRevision: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly revision_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["ArchiveMutationRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["ArchiveMemoryNoteRevisionView"];
                };
            };
        };
    };
    readonly Archive_quarantineArchive: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["ArchiveQuarantineRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["ArchiveQuarantineReceipt"];
                };
            };
        };
    };
    readonly Archive_searchArchive: {
        readonly parameters: {
            readonly query?: {
                readonly run_id?: components["schemas"]["Uuid"];
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["ArchiveSearchRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["ArchiveSearchReceipt"];
                };
            };
        };
    };
    readonly Auth_authConfig: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["AuthConfig"];
                };
            };
        };
    };
    readonly Cutover_showCutoverDrain: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["CutoverDrainStatus"];
                };
            };
        };
    };
    readonly Cutover_enterCutoverDrain: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: {
            readonly content: {
                readonly "application/json": components["schemas"]["CutoverEnterDrainRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["CutoverDrainStatus"];
                };
            };
        };
    };
    readonly Cutover_exitCutoverDrain: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["CutoverExitDrainRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["CutoverDrainStatus"];
                };
            };
        };
    };
    readonly Cutover_getCutoverFleetInventory: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["CutoverAffectedFleetInventory"];
                };
            };
        };
    };
    readonly Gdd_createGddIntent: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["GddStageIntentCreate"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["GddCreatedIntentView"];
                };
            };
            /** @description The request has succeeded and a new resource has been created as a result. */
            readonly 201: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["GddCreatedIntentView"];
                };
            };
        };
    };
    readonly Gdd_admitGddIntent: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly intent_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["GddStageIntentAdmit"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["GddAdmittedIntentView"];
                };
            };
        };
    };
    readonly Gdd_reconcileGddIntent: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly intent_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["GddPublicationResult"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["GddReconciledIntentView"];
                };
            };
        };
    };
    readonly Gdd_pendingGddIntents: {
        readonly parameters: {
            readonly query?: {
                readonly all?: boolean;
                readonly limit?: number;
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["GddPendingIntentsView"];
                };
            };
        };
    };
    readonly Gdd_freezeGddSubject: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly run_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["GddFreezeSubjectRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["GddFreezeSubjectView"];
                };
            };
        };
    };
    readonly Gdd_pendingGddStageRequests: {
        readonly parameters: {
            readonly query?: {
                readonly limit?: number;
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["GddPendingStageRequestsView"];
                };
            };
        };
    };
    readonly Harness_publishHarnessBundle: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["HarnessBundlePublish"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HarnessBundle"];
                };
            };
            /** @description The request has succeeded and a new resource has been created as a result. */
            readonly 201: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HarnessBundle"];
                };
            };
        };
    };
    readonly Harness_consentHarnessProposal: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly proposal_id: string;
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["HarnessProposalConsent"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HarnessMergeProposalAck"];
                };
            };
        };
    };
    readonly Workrooms_listInbox: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorkroomInboxItems"];
                };
            };
        };
    };
    readonly Instances_showCredential: {
        readonly parameters: {
            readonly query?: {
                readonly claim_id?: components["schemas"]["Uuid"];
                readonly generation?: number;
                readonly run_id?: components["schemas"]["Uuid"];
                readonly runtime_epoch?: number;
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
                readonly name: string;
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HarnessTeamCredential"];
                };
            };
        };
    };
    readonly Harness_harnessApprovals: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HarnessApprovals"];
                };
            };
        };
    };
    readonly Harness_approveHarnessArtifact: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["HarnessApproval"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HarnessApprovals"];
                };
            };
        };
    };
    readonly Harness_currentHarnessBundle: {
        readonly parameters: {
            readonly query?: {
                readonly revision_id?: components["schemas"]["Uuid"];
                readonly run_id?: components["schemas"]["Uuid"];
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HarnessBundle"];
                };
            };
        };
    };
    readonly Harness_harnessDrift: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HarnessDrift"];
                };
            };
        };
    };
    readonly Harness_submitHarnessProposal: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["HarnessMergeProposal"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded and a new resource has been created as a result. */
            readonly 201: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HarnessMergeProposalAck"];
                };
            };
        };
    };
    readonly Harness_harnessProposalStatus: {
        readonly parameters: {
            readonly query?: {
                readonly admit?: boolean;
                readonly attempt_id?: string;
                readonly proposal_sha256?: components["schemas"]["Sha256Hex"];
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
                readonly proposal_id: string;
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HarnessMergeProposalAck"];
                };
            };
        };
    };
    readonly Harness_harnessProposalApplied: {
        readonly parameters: {
            readonly query?: {
                readonly attempt_id?: string;
                readonly proposal_sha256?: components["schemas"]["Sha256Hex"];
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
                readonly proposal_id: string;
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HarnessMergeProposalAck"];
                };
            };
        };
    };
    readonly Harness_harnessProposalReleaseAdmission: {
        readonly parameters: {
            readonly query?: {
                readonly attempt_id?: string;
                readonly proposal_sha256?: components["schemas"]["Sha256Hex"];
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
                readonly proposal_id: string;
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HarnessMergeProposalAck"];
                };
            };
        };
    };
    readonly Instances_worktreeHeartbeat: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["WorktreeHeartbeat"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorktreeHeartbeatAck"];
                };
            };
        };
    };
    readonly Instances_authorizePoster: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["PosterAuthorizationRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["InstancePosterAuthorizationView"];
                };
            };
        };
    };
    readonly Auth_reEnrollInstance: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["EnrollRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["EnrollResponse"];
                };
            };
            /** @description The request has succeeded and a new resource has been created as a result. */
            readonly 201: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["EnrollResponse"];
                };
            };
        };
    };
    readonly Instances_revokeInstance: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["InstanceRevokeRequest"];
            };
        };
        readonly responses: {
            /** @description There is no content to send for this request, but the headers may be useful. */
            readonly 204: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content?: never;
            };
        };
    };
    readonly Instances_attestVcsCustody: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["VcsCustodyAttestationRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["InstanceVcsCustodyView"];
                };
            };
        };
    };
    readonly Instances_claimWorktree: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["WorktreeClaim"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorktreeAck"];
                };
            };
        };
    };
    readonly Instances_releaseWorktree: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["WorktreeRelease"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorktreeAck"];
                };
            };
        };
    };
    readonly Instances_registerWorktree: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
                readonly local_worktree_id: components["schemas"]["Sha256Hex"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["WorktreeRegistration"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorktreeAck"];
                };
            };
            /** @description The request has succeeded and a new resource has been created as a result. */
            readonly 201: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorktreeAck"];
                };
            };
        };
    };
    readonly Auth_enrollInstance: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["EnrollRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["EnrollResponse"];
                };
            };
            /** @description The request has succeeded and a new resource has been created as a result. */
            readonly 201: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["EnrollResponse"];
                };
            };
        };
    };
    readonly Gdd_admitPrReview: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly request_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["PrReviewAdmitRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["PrReviewAdmitReceipt"];
                };
            };
        };
    };
    readonly Gdd_pendingPrReviews: {
        readonly parameters: {
            readonly query?: {
                readonly limit?: number;
                readonly prefer?: "fresh" | "readback";
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["PrReviewPendingView"];
                };
            };
        };
    };
    readonly Auth_createRecallToken: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["RecallTokenRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded and a new resource has been created as a result. */
            readonly 201: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["TokenGrant"];
                };
            };
        };
    };
    readonly Gdd_recordEffectReceipt: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "Idempotency-Key"?: components["parameters"]["OptionalIdempotencyHeader"];
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly action_key: string;
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["GddEffectReceipt"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["ReceiptAck"];
                };
            };
        };
    };
    readonly Gdd_recordPrReviewReceipt: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly action_key: string;
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["GddPublicationResult"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["PrReviewReceiptAck"];
                };
            };
        };
    };
    readonly Gdd_recordStopProof: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "Idempotency-Key"?: components["parameters"]["OptionalIdempotencyHeader"];
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly switch_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["Receipts"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["ReceiptAck"];
                };
            };
        };
    };
    readonly Workrooms_completeSwitch: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "Idempotency-Key"?: components["parameters"]["OptionalIdempotencyHeader"];
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly switch_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["SwitchCompletion"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorkroomSwitchCompletionReceipt"];
                };
            };
        };
    };
    readonly Workrooms_showRelayTransfer: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly transfer_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorkroomRelayTransferView"];
                };
            };
        };
    };
    readonly Workrooms_completeRelayTransfer: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly transfer_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["RelayCompleteRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorkroomRelayCompleteReceipt"];
                };
            };
        };
    };
    readonly Workrooms_consentRelayTransfer: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly transfer_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["RelayConsentRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorkroomRelayConsentReceipt"];
                };
            };
        };
    };
    readonly Workrooms_reconcileRelayTransfer: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly transfer_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["RelayReconcileRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorkroomRelayReconcileReceipt"];
                };
            };
        };
    };
    readonly Workrooms_reserveRelayTransfer: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly transfer_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["RelayReserveRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorkroomRelayReserveReceipt"];
                };
            };
        };
    };
    readonly Runs_requestApproval: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly run_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["ApprovalRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["RunApprovalReceipt"];
                };
            };
        };
    };
    readonly Runs_recordProgress: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly run_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["RunProgressRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["RunProgressReceipt"];
                };
            };
        };
    };
    readonly Runs_holdRoomDraft: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly run_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["RoomHeldDraftRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["RunHeldDraftReceipt"];
                };
            };
        };
    };
    readonly Runs_publishRoomMessage: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly run_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["RoomMessageRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["RunRoomMessageReceipt"];
                };
            };
        };
    };
    readonly Runs_steerApplied: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly command_id: components["schemas"]["Uuid"];
                readonly run_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["SteerAppliedRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["RunSteerAppliedReceipt"];
                };
            };
        };
    };
    readonly Runs_steerUnapplied: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly command_id: components["schemas"]["Uuid"];
                readonly run_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["SteerUnappliedRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["RunSteerUnappliedReceipt"];
                };
            };
        };
    };
    readonly Runs_settleTerminal: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "Idempotency-Key"?: components["parameters"]["OptionalIdempotencyHeader"];
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly run_id: components["schemas"]["Uuid"];
                readonly transition_id: string;
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["TerminalTransition"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["TerminalReceipt"];
                };
            };
        };
    };
    readonly Runs_startTurn: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly run_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["StartTurnRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["RunStartTurnReceipt"];
                };
            };
        };
    };
    readonly Workrooms_showSwitchHandoff: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly switch_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorkroomSwitchHandoff"];
                };
            };
        };
    };
    readonly Workrooms_recordSwitchResumed: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly switch_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["SwitchResumedRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorkroomSwitchResumedReceipt"];
                };
            };
        };
    };
    readonly Tasks_pinArtifact: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly task_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["ArtifactPinRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["TaskArtifactPinReceipt"];
                };
            };
        };
    };
    readonly Tasks_bindTaskWorktree: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly task_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["BindWorktreeRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["BindWorktreeReceipt"];
                };
            };
        };
    };
    readonly Tasks_updateDiffProjection: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly task_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["DiffProjectionRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorkroomDiffProjectionReceipt"];
                };
            };
        };
    };
    readonly Tasks_takeDriver: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly task_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["DriverCommand"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["RunDriverReceipt"];
                };
            };
        };
    };
    readonly Tasks_gddControl: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly task_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["GddControlAction"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["RunGddControlReceipt"];
                };
            };
        };
    };
    readonly Tasks_gddHumanGrant: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly task_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["GddHumanGrantRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded and a new resource has been created as a result. */
            readonly 201: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["GddHumanGrantView"];
                };
            };
        };
    };
    readonly Tasks_pauseTakeover: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly task_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["PauseTakeoverRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["RunDriverReceipt"];
                };
            };
        };
    };
    readonly Tasks_stageRelayTransfer: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly task_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["RelayStageRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["TaskRelayStageReceipt"];
                };
            };
        };
    };
    readonly Tasks_switchAgent: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly task_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["SwitchAgentRequest"];
            };
        };
        readonly responses: {
            /** @description The request has been accepted for processing, but processing has not yet completed. */
            readonly 202: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["TaskSwitchReceipt"];
                };
            };
        };
    };
    readonly Webhooks_azureDevOpsWebhook: {
        readonly parameters: {
            readonly query?: never;
            readonly header?: {
                readonly "X-Symmetry-Protocol-Version"?: components["parameters"]["OptionalProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["WebhookEnvelope"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WebhookAck"];
                };
            };
            /** @description The request has been accepted for processing, but processing has not yet completed. */
            readonly 202: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WebhookAck"];
                };
            };
        };
    };
    readonly Webhooks_githubWebhook: {
        readonly parameters: {
            readonly query?: never;
            readonly header?: {
                readonly "X-GitHub-Delivery"?: string;
                readonly "X-GitHub-Event"?: string;
                readonly "X-GitHub-Hook-ID"?: string;
                readonly "X-Hub-Signature-256"?: string;
                readonly "X-Symmetry-Protocol-Version"?: components["parameters"]["OptionalProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["WebhookEnvelope"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WebhookAck"];
                };
            };
            /** @description The request has been accepted for processing, but processing has not yet completed. */
            readonly 202: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WebhookAck"];
                };
            };
        };
    };
    readonly Workrooms_admitNextRun: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly workroom_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["WorkroomAdmitRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorkroomAdmitReceipt"];
                };
            };
        };
    };
    readonly Workrooms_listWorkroomEvents: {
        readonly parameters: {
            readonly query?: {
                readonly after_seq?: number;
                readonly before_seq?: number;
                readonly limit?: number;
                readonly to_seq?: number;
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly workroom_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorkroomEventsPage"];
                };
            };
        };
    };
    readonly Workrooms_redactRoomEvent: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly seq: number;
                readonly workroom_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["RedactEventRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorkroomRedactReceipt"];
                };
            };
        };
    };
    readonly Workrooms_subscribeThread: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly thread_id: components["schemas"]["Uuid"];
                readonly workroom_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorkroomThreadSubscription"];
                };
            };
        };
    };
    readonly Workrooms_summarizeThread: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly thread_id: components["schemas"]["Uuid"];
                readonly workroom_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["ThreadSummarizeRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["WorkroomThreadSummary"];
                };
            };
        };
    };
    readonly Health_healthz: {
        readonly parameters: {
            readonly query?: never;
            readonly header?: {
                readonly "X-Symmetry-Protocol-Version"?: components["parameters"]["OptionalProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HealthStatus"];
                };
            };
        };
    };
    readonly Health_livez: {
        readonly parameters: {
            readonly query?: never;
            readonly header?: {
                readonly "X-Symmetry-Protocol-Version"?: components["parameters"]["OptionalProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HealthStatus"];
                };
            };
        };
    };
    readonly Health_readyz: {
        readonly parameters: {
            readonly query?: never;
            readonly header?: {
                readonly "X-Symmetry-Protocol-Version"?: components["parameters"]["OptionalProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HealthStatus"];
                };
            };
            /** @description Service unavailable. */
            readonly 503: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HealthStatus"];
                };
            };
        };
    };
    readonly Mcp_mcpSymmetry: {
        readonly parameters: {
            readonly query?: {
                readonly run_id?: components["schemas"]["Uuid"];
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["McpRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["McpResponse"];
                };
            };
            /** @description The request has been accepted for processing, but processing has not yet completed. */
            readonly 202: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content?: never;
            };
        };
    };
    readonly Shell_portalShell: {
        readonly parameters: {
            readonly query?: never;
            readonly header?: {
                readonly "X-Symmetry-Protocol-Version"?: components["parameters"]["OptionalProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "text/html; charset=utf-8": string;
                };
            };
        };
    };
    readonly Shell_portalCatchAll: {
        readonly parameters: {
            readonly query?: never;
            readonly header?: {
                readonly "X-Symmetry-Protocol-Version"?: components["parameters"]["OptionalProtocolHeaders"];
            };
            readonly path: {
                readonly path: string;
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "text/html; charset=utf-8": string;
                };
            };
        };
    };
    readonly Portal_portalMemoryNotes: {
        readonly parameters: {
            readonly query?: {
                readonly cursor?: number;
                readonly limit?: number;
                readonly project_id?: components["schemas"]["Uuid"];
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["PortalMemoryNotesView"];
                };
            };
        };
    };
    readonly Portal_portalPinMemoryNote: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly note_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["PinMemoryNoteRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["PortalMemoryPinView"];
                };
            };
        };
    };
    readonly Portal_portalMemoryNoteRevisions: {
        readonly parameters: {
            readonly query?: {
                readonly cursor?: number;
                readonly limit?: number;
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly note_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["PortalMemoryNoteRevisionsView"];
                };
            };
        };
    };
    readonly Portal_portalArchiveSessions: {
        readonly parameters: {
            readonly query?: {
                readonly author?: components["schemas"]["Uuid"];
                readonly branch?: string;
                readonly cursor?: number;
                readonly harness?: components["schemas"]["HarnessKind"];
                readonly limit?: number;
                readonly outcome?: "active" | "succeeded" | "failed" | "aborted" | "unknown";
                readonly project_id?: components["schemas"]["Uuid"];
                readonly query?: string;
                readonly scope?: "both" | "sessions" | "turns";
                readonly turns_cursor?: number;
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["PortalArchiveSessionsView"];
                };
            };
        };
    };
    readonly Portal_portalSessionTurns: {
        readonly parameters: {
            readonly query?: {
                readonly after_turn?: number;
                readonly around_turn?: number;
                readonly before_turn?: number;
                readonly cursor?: number;
                readonly incarnation?: number;
                readonly limit?: number;
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly session_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["PortalSessionTurnsView"];
                };
            };
        };
    };
    readonly Auth_devLogin: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded and a new resource has been created as a result. */
            readonly 201: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["AuthSession"];
                };
            };
        };
    };
    readonly Auth_loginStart: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["LoginStartRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded and a new resource has been created as a result. */
            readonly 201: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["LoginStartResponse"];
                };
            };
        };
    };
    readonly Auth_loginSession: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["LoginSessionRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded and a new resource has been created as a result. */
            readonly 201: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["AuthSession"];
                };
            };
        };
    };
    readonly Portal_portalBoard: {
        readonly parameters: {
            readonly query?: {
                readonly cursor?: number;
                readonly limit?: number;
                readonly mode?: components["schemas"]["ExecutionMode"];
                readonly project_id?: components["schemas"]["Uuid"];
                readonly q?: string;
                readonly state?: "open" | "in_progress" | "in_review" | "blocked" | "done" | "archived";
            };
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["PortalBoardView"];
                };
            };
        };
    };
    readonly Portal_portalFleet: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["PortalFleetView"];
                };
            };
        };
    };
    readonly Portal_portalInbox: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["PortalInboxView"];
                };
            };
        };
    };
    readonly Harness_userHarnessDrift: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly instance_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["HarnessDrift"];
                };
            };
        };
    };
    readonly Auth_logout: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description There is no content to send for this request, but the headers may be useful. */
            readonly 204: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content?: never;
            };
        };
    };
    readonly Auth_showSession: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["AuthSession"];
                };
            };
        };
    };
    readonly Tasks_createTask: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["CreateTaskRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded and a new resource has been created as a result. */
            readonly 201: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["PortalCreatedTaskView"];
                };
            };
        };
    };
    readonly Tasks_updateTaskState: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly task_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["UpdateTaskStateRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["PortalTaskStateView"];
                };
            };
        };
    };
    readonly Portal_workroomOverview: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly workroom_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["PortalWorkroomOverviewView"];
                };
            };
        };
    };
    readonly Portal_relayInvite: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path: {
                readonly workroom_id: components["schemas"]["Uuid"];
            };
            readonly cookie?: never;
        };
        readonly requestBody: {
            readonly content: {
                readonly "application/json": components["schemas"]["RelayInviteRequest"];
            };
        };
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["PortalRelayInviteReceipt"];
                };
            };
        };
    };
    readonly Auth_createWsGrant: {
        readonly parameters: {
            readonly query?: never;
            readonly header: {
                readonly "X-Symmetry-Protocol-Version": components["parameters"]["ProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded and a new resource has been created as a result. */
            readonly 201: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "application/json": components["schemas"]["TokenGrant"];
                };
            };
        };
    };
    readonly Shell_portalAuthCallback: {
        readonly parameters: {
            readonly query?: never;
            readonly header?: {
                readonly "X-Symmetry-Protocol-Version"?: components["parameters"]["OptionalProtocolHeaders"];
            };
            readonly path?: never;
            readonly cookie?: never;
        };
        readonly requestBody?: never;
        readonly responses: {
            /** @description The request has succeeded. */
            readonly 200: {
                headers: {
                    readonly [name: string]: unknown;
                };
                content: {
                    readonly "text/html; charset=utf-8": string;
                };
            };
        };
    };
}
