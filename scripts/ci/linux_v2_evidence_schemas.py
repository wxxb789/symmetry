"""Schemas, allowlists, and shared validation primitives for Linux v2 redacted evidence."""

from __future__ import annotations

import json
import pathlib
import re

MANUAL_WITNESSES = (
    ("pi_provider_action/TestProductionLinuxV2PiNativeProviderAction.json", "pi-native-provider-action.json"),
    ("opencode_native_health/TestProductionLinuxV2OpenCodeNativeHealth.json", "opencode-native-health.json"),
    (
        "helper_sigkill_detached_child/TestProductionLinuxV2HelperSIGKILLAnchorReapsDetachedChild.json",
        "pi-helper-sigkill-detached-child.json",
    ),
    (
        "daemon_sigkill_helper_survives_detached_child/TestProductionLinuxV2DaemonSIGKILLHelperSurvivesDetachedChild.json",
        "pi-daemon-sigkill-helper-survives.json",
    ),
    (
        "stale-owner-request-denials/TestProductionLinuxV2StaleOwnerRequestDenials_stale_journal_run_key.json",
        "stale-run-key-denial.json",
    ),
    (
        "stale-owner-request-denials/TestProductionLinuxV2StaleOwnerRequestDenials_stale_journal_fence.json",
        "stale-fence-denial.json",
    ),
    (
        "stale-owner-request-denials/TestProductionLinuxV2StaleOwnerRequestDenials_stale_journal_subject.json",
        "stale-subject-denial.json",
    ),
    ("migration-denial/TestProductionLinuxV2MigrationDenialRetainsJournal.json", "migration-denial.json"),
    (
        "receipt-persist-failure/TestProductionLinuxV2StopReceiptPersistenceFailureRetainsJournal.json",
        "receipt-persistence-failure.json",
    ),
    ("stale-leaf/TestProductionLinuxV2StaleLeafIdentityRetainsJournal.json", "stale-leaf-identity.json"),
    ("alternate-mount/TestProductionLinuxV2AlternateCgroupMountRefusal.json", "alternate-mount-refusal.json"),
    ("literal-pid-reuse/TestProductionLinuxV2LiteralPIDReuseAfterStopReceipt.json", "literal-pid-reuse.json"),
    (
        "helper-response-loss-stop/TestProductionLinuxV2HelperResponseLossReplayMatrix_stop.json",
        "helper-stop-response-loss.json",
    ),
    (
        "helper-response-loss-ack_stop_receipt/TestProductionLinuxV2HelperResponseLossReplayMatrix_ack_stop_receipt.json",
        "helper-ack-response-loss.json",
    ),
    (
        "helper-response-loss-launcher_ready/TestProductionLinuxV2HelperResponseLossReplayMatrix_launcher_ready.json",
        "helper-launcher-response-loss.json",
    ),
    (
        "helper-exit-after-release-before-register/TestProductionLinuxV2HelperExitAfterReleaseBeforeNativeRegister.json",
        "helper-exit-after-release-before-register.json",
    ),
    (
        "synthetic-goal-cleanup/TestProductionLinuxV2CloneCleanupAuthenticatedScratch.json",
        "synthetic-goal-cleanup.json",
    ),
    (
        "unresolved-journal-guard/TestProductionLinuxV2UnresolvedJournalBlocksFreshRun.json",
        "unresolved-journal-guard.json",
    ),
    ("unprovisioned/TestProductionLinuxV2UnprovisionedHostRefusal.json", "unprovisioned-owner-refusal.json"),
    ("codex_containment/TestProductionLinuxV2CodexNativeContainment.json", "codex-native-containment.json"),
    ("claude_containment/TestProductionLinuxV2ClaudeNativeContainment.json", "claude-native-containment.json"),
    (
        "stage-replay/TestProductionLinuxV2StageCrashReplayMatrix_native_release_codex.json",
        "codex-stage-crash-replay-native-release.json",
    ),
    (
        "stage-replay/TestProductionLinuxV2StageCrashReplayMatrix_native_release_claude.json",
        "claude-stage-crash-replay-native-release.json",
    ),
)
MANUAL_STAGE_HOLDS = (
    "reservation_durable",
    "create_started",
    "leaf_bound",
    "helper_bound",
    "launcher_bound",
    "gate_bound",
    "handoff_prepared",
    "handoff_committed",
    "lease_armed",
    "checkout_ready",
    "native_release",
    "stop_receipt_durable",
    "leaf_removed",
    "journal_cleared",
)
MANUAL_ACK_LOSS_STAGES = (
    "helper_bound",
    "launcher_bound",
    "gate_bound",
    "handoff_prepared",
    "handoff_committed",
    "lease_armed",
    "checkout_ready",
    "stop_receipt_durable",
    "native_release",
    "journal_cleared",
)
MANUAL_RECEIPTS = (
    ("control-provider-action-pi_provider_action.json", "control-provider-action-pi.json"),
    ("control-provider-action-helper_sigkill_detached_child.json", "control-provider-action-helper-crash.json"),
    (
        "control-provider-action-daemon_sigkill_helper_survives_detached_child.json",
        "control-provider-action-daemon-crash.json",
    ),
)
COMPOSE_WITNESSES = (
    "rootless-compose-pi.json",
    "rootless-compose-opencode.json",
    "TestProductionLinuxV2UnprovisionedHostRefusal.json",
)
COMPOSE_DIAGNOSTICS = {
    f"rootless-compose-{case}-diagnostic.json": case for case in ("shared", "pi", "opencode", "unprovisioned")
}
COMPOSE_NATIVE_STAGES = {
    "case_inputs",
    "pinned_version",
    "probe",
    "probe_projection",
    "runtime_registration",
    "arm",
    "early_release",
    "work_item",
    "launch",
    "failed_run",
    "held_response",
    "held_binding",
    "journal_read",
    "claim_binding",
    "no_effects",
    "wrong_releases",
    "exact_release",
    "evidence_write",
    "complete",
}
COMPOSE_DIAGNOSTIC_STAGES = {
    "shared": {"rootless_guards", "portal", "transition_proxy", "native_cases", "complete"},
    "pi": COMPOSE_NATIVE_STAGES,
    "opencode": COMPOSE_NATIVE_STAGES,
    "unprovisioned": {
        "rootless_guards",
        "fixture_files",
        "config",
        "empty_store",
        "request_contract",
        "fresh_barrier",
        "binary_access",
        "command",
        "owner_refusal",
        "empty_response",
        "store_unchanged",
        "barrier_unchanged",
        "evidence_write",
        "complete",
    },
}
COMPOSE_DIAGNOSTIC_OBSERVATIONS = {
    "probe": {"native_unverified", "unsupported_version", "unavailable", "cancelled", "deadline", "other"},
    "probe_projection": {"transport_verified", "transport_unverified"},
    "runtime_registration": {
        "portal_unavailable",
        "not_observed",
        "offline",
        "native_version_mismatch",
        "other_projection",
    },
    "failed_run": {
        "queued",
        "assigned",
        "claimed",
        "running",
        "paused",
        "waiting_for_input",
        "cancelling",
        "failed",
        "completed",
        "cancelled",
        "expired",
        "other",
        "runtime_mismatch",
        "assignment_missing",
        "refusal_mismatch",
    },
    "command": {"command_failed", "command_succeeded", "response_close_failed"},
    "owner_refusal": {"other_refusal"},
}
LEGACY_WITNESSES = (
    "bind-before-commit",
    "prepare-before-bind",
    "commit-before-resume",
    "lease-arm-before-resume",
    "daemon-after-resume",
    "daemon-after-resume-clean-seal-boundary",
    "helper-mirror",
    "wrong-hello-session",
    "setsid-escape",
    "scan-failure",
    "helper-scan-failure-crash",
    "helper-scan-pending-crash",
    "literal-pid-reuse",
    "stop-response-lost",
    "release-response-lost",
    "helper-dead-mirror",
)
LEGACY_HELPER_SCAN_CRASH_STAGES = {
    "helper_scan_failure_sigkill_before_cancel": {
        "daemon_task_setup",
        "running_journal",
        "descendant_marker",
        "trigger_fired_marker",
        "scan_failure_journal",
        "helper_exit",
        "cancel_request",
        "mirror_takeover",
        "cancel_api_409_state_conflict",
        "cancel_api_409_failed_run",
        "cancel_api_409_other",
        "cancel_api_other",
        "cancel_invalid_response",
        "cancel_timeout",
        "cancel_transport",
        "cancel_other_error",
        "mirror_authority",
        "mirror_stop_receipt_absent",
        "mirror_process_details",
        "mirror_scan_ledger",
        "mirror_unproven_scan",
        "post_takeover",
        "complete",
    },
    "helper_pending_scan_sigkill": {
        "daemon_task_setup",
        "running_journal",
        "descendant_marker",
        "trigger_fired_marker",
        "pending_scan_journal",
        "helper_exit",
        "cancel_request",
        "mirror_takeover",
        "cancel_api_409_state_conflict",
        "cancel_api_409_failed_run",
        "cancel_api_409_other",
        "cancel_api_other",
        "cancel_invalid_response",
        "cancel_timeout",
        "cancel_transport",
        "cancel_other_error",
        "mirror_authority",
        "mirror_stop_receipt_absent",
        "mirror_process_details",
        "mirror_scan_ledger",
        "mirror_pending_scan",
        "post_takeover",
        "complete",
    },
}
SAFE_STAGE_HOLDS = (
    "reservation_durable",
    "helper_bound",
    "gate_bound",
    "handoff_prepared",
    "handoff_committed",
    "lease_armed",
    "checkout_ready",
    "native_release",
    "stop_receipt_durable",
    "leaf_removed",
    "journal_cleared",
)
SAFE_ACK_LOSS_STAGES = (
    "helper_bound",
    "gate_bound",
    "handoff_prepared",
    "handoff_committed",
    "lease_armed",
    "checkout_ready",
    "stop_receipt_durable",
    "native_release",
    "journal_cleared",
)
MANUAL_CASE_SET_FILES = {
    "shared": {
        "pi-native-provider-action.json",
        "opencode-native-health.json",
        "pi-helper-sigkill-detached-child.json",
        "pi-daemon-sigkill-helper-survives.json",
        "receipt-persistence-failure.json",
        "literal-pid-reuse.json",
        "helper-stop-response-loss.json",
        "helper-ack-response-loss.json",
        "helper-launcher-response-loss.json",
        "helper-exit-after-release-before-register.json",
        "unprovisioned-owner-refusal.json",
        "control-provider-action-pi.json",
        "control-provider-action-helper-crash.json",
        "control-provider-action-daemon-crash.json",
        *(f"stage-crash-replay-{stage}.json" for stage in SAFE_STAGE_HOLDS),
        *(f"ack-loss-replay-{stage}.json" for stage in SAFE_ACK_LOSS_STAGES),
    },
    "stage_replay_create_started": {"stage-crash-replay-create_started.json"},
    "stage_replay_leaf_bound": {"stage-crash-replay-leaf_bound.json"},
    "stage_replay_launcher_bound": {"stage-crash-replay-launcher_bound.json"},
    "ack_loss_launcher_bound": {"ack-loss-replay-launcher_bound.json"},
    "stale_leaf": {"stale-leaf-identity.json"},
    "migration": {"migration-denial.json"},
    "alternate_mount_refusal": {"alternate-mount-refusal.json"},
    "stale_journal_run_key": {"unresolved-journal-guard.json"},
    "stale_journal_run_key_legacy": {"stale-run-key-denial.json"},
    "stale_journal_fence": {"stale-fence-denial.json"},
    "stale_journal_subject": {"stale-subject-denial.json"},
    "synthetic_goal_cleanup": {"synthetic-goal-cleanup.json"},
    "codex_containment": {"codex-native-containment.json", "codex-stage-crash-replay-native-release.json"},
    "claude_containment": {"claude-native-containment.json", "claude-stage-crash-replay-native-release.json"},
}
CONTAINMENT_KINDS = {
    "codex": ("codex_containment", "codex-native-containment.json"),
    "claude_code": ("claude_containment", "claude-native-containment.json"),
}
# The retargeted durability sets accept --native-kind pi; the cleanup case records the vehicle
# (fixture.runtime_kind) because no harness turn ever launches.
PI_DURABILITY_CASE_SETS = (
    "shared",
    "stage_replay_create_started",
    "stage_replay_leaf_bound",
    "stage_replay_launcher_bound",
    "ack_loss_launcher_bound",
    "stale_leaf",
    "migration",
    "alternate_mount_refusal",
    "stale_journal_run_key",
    "stale_journal_run_key_legacy",
    "stale_journal_fence",
    "stale_journal_subject",
    "synthetic_goal_cleanup",
)
# Five names in `shared`'s allowlist stay outside the pi durability binding: the three pi
# provider-action receipts and the two OpenCode-vehicle witnesses.
PI_VEHICLE_INDEPENDENT_WITNESSES = {
    "control-provider-action-pi.json",
    "control-provider-action-helper-crash.json",
    "control-provider-action-daemon-crash.json",
    "opencode-native-health.json",
    "unprovisioned-owner-refusal.json",
}
CREDENTIAL_GATED_DECLARATION_TARGET = "credential-gated-legs.json"
CREDENTIAL_GATED_MODE = "placeholder_provider_credential"
CREDENTIAL_GATED_CREDENTIAL_ENVIRONMENT_VARIABLE = "SYMMETRY_OPENAI_API_KEY"
CREDENTIAL_GATED_LEGS = (
    (
        "daemon_sigkill_helper_survives_detached_child",
        "TestProductionLinuxV2DaemonSIGKILLHelperSurvivesDetachedChild",
        "credential_gated_daemon_sigkill_helper_survives_detached_child",
        "pi-daemon-sigkill-helper-survives.json",
    ),
    (
        "helper_sigkill_detached_child",
        "TestProductionLinuxV2HelperSIGKILLAnchorReapsDetachedChild",
        "credential_gated_helper_sigkill_detached_child",
        "pi-helper-sigkill-detached-child.json",
    ),
    (
        "pi_provider_action",
        "TestProductionLinuxV2PiNativeProviderAction",
        "credential_gated_pi_provider_action",
        "pi-native-provider-action.json",
    ),
)
CLEANUP_VEHICLE_WITNESS = "synthetic-goal-cleanup.json"
FORBIDDEN_KEYS = (
    "lease_token",
    "machine_token",
    "provider_token",
    "authorization",
    "api_key",
    "password",
    "secret",
    "raw_journal",
    "request_json",
)
# The owner-witness harness keeps the App's bounded stderr beside its A-private artifacts; it is
# never evidence, so an input root that carries it refuses instead of risking publication.
EXCLUDED_WITNESS_NAMES = ("owner-witness.stderr",)
MAX_EVIDENCE_SIZE = 2 << 20
SAFE_TEXT = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_.:/+@ -]{0,255}$")
SAFE_HASH = re.compile(r"^(?:[a-fA-F0-9]{40}|[a-fA-F0-9]{64})$")

METADATA_KEYS = {
    "subject",
    "tree",
    "tree_sha256",
    "go_version",
    "kernel_release",
    "goos",
    "goarch",
    "source_path",
    "source_sha256",
    "binary_path",
    "binary_sha256",
    "tree_digest",
    "dirty_status_sha256",
}
EXIT_KEYS = {"requested_signal", "signaled", "signal", "exit_code", "error"}
PROCESS_KEYS = {"at", "role", "pid", "identity", "state", "pgrp", "session", "start_time", "exists", "error"}
RECEIPT_KEYS = {
    "version",
    "legacy_v1_no_v2_proof",
    "status",
    "owner_kind",
    "owner_context_sha256",
    "target_pid",
    "target_identity",
    "pipe_token_sha256",
    "job_id_sha256",
    "supervisor_pid",
    "supervisor_identity",
    "active_processes",
}
OWNER_KEYS = {
    "owner_kind",
    "owner_context_sha256",
    "target_pid",
    "target_identity",
    "supervisor_pid",
    "supervisor_identity",
    "job_id_sha256",
    "has_stop_receipt",
}
SCAN_PROGRESS_KEYS = {
    "pending_sequence",
    "clean_result_sequence",
    "completed_sequence",
    "sealed_sequence",
    "unproven_sequence",
    "failure_kind",
}
SCAN_KEYS = {"target_pid", "target_identity", "supervisor_pid", "supervisor_identity", "helper", "mirror"}
JOURNAL_KEYS = {
    "at",
    "path",
    "raw_sha256",
    "run_id",
    "generation",
    "local_state",
    "terminal_state",
    "terminal_verdict",
    "pid",
    "process_identity",
    "started_at",
    "lease_expires_at",
    "has_process_details",
    "containment_unproven",
    "retain_workspace",
    "pending_events",
    "pending_transitions",
    "containment_scans",
    "stop_receipt",
    "handoff",
    "authority",
}
BARRIER_KEYS = {"run_id", "generation", "pid", "identity", "receipt"}
HELLO_ANCHOR_KEYS = {"target_pid", "target_identity", "target_pgrp", "target_session", "target_start_time"}
HELLO_KEYS = {"actual", "transmitted", "supervisor_pid", "supervisor_identity"}
PID_IDENTITY_KEYS = {"pid", "identity", "pgrp", "session", "start_time"}
PID_REUSE_CRASH_KEYS = {"stage", "status"}
PID_REUSE_KEYS = {
    "task_id",
    "parent_pid_namespace_inode",
    "private_pid_namespace_inode",
    "parent_network_namespace_inode",
    "private_network_namespace_inode",
    "control_url_sha256",
    "namespace_creation_flags",
    "namespace_allocator_path",
    "namespace_allocator_before",
    "namespace_allocator_reset_to",
    "namespace_allocator_readback",
    "pidfd_group_signal_supported",
    "original_target",
    "helper",
    "replacement",
    "owner_stop_before_proof_reached_path",
    "owner_stop_before_proof_release_path",
    "owner_stop_proof_result_path",
    "recovery_authenticated_marker_path",
    "owner_stop_before_proof_reached",
    "owner_stop_before_proof_reached_sha256",
    "owner_stop_before_proof_release",
    "owner_stop_proof_result",
    "recovery_helper_scan_seal_eligible",
    "recovery_helper_scan_seal_eligible_after_proof",
    "recovery_stop_failure_observed",
    "recovery_stop_failure_event",
    "recovery_runtime_registered",
    "crash_statuses",
    "recovery_daemon_shutdown",
    "assertions",
    "output_digests",
    "notes",
}
LEGACY_COMMON_KEYS = {
    "version",
    "case",
    "metadata",
    "case_root",
    "crash",
    "journal_snapshots",
    "process_snapshots",
    "raw_output",
    "notes",
}
LEGACY_SPINE_KEYS = LEGACY_COMMON_KEYS | {
    "stage",
    "task_id",
    "run_id",
    "generation",
    "journal_key",
    "barrier_reached_path",
    "barrier_release_path",
    "barrier_reached_contents",
    "barrier_release_contents",
    "scan_trigger_path",
    "scan_reached_path",
    "scan_helper_reached",
    "scan_mirror_reached",
    "scan_release_path",
    "scan_release_contents",
    "stop_receipt_reached_path",
    "stop_receipt_reached",
    "stop_receipt_release_path",
    "stop_receipt_release",
    "crash_after_stop_receipt",
    "stop_receipt_before_release",
}
LEGACY_NEGATIVE_KEYS = LEGACY_COMMON_KEYS | {"status", "helper_hello", "pid_reuse", "assertions"}
LEGACY_REPLAY_KEYS = LEGACY_COMMON_KEYS | {
    "stage",
    "task_id",
    "run_id",
    "generation",
    "journal_key",
    "crash_statuses",
    "raw_journal_snapshots",
    "receipt_before_clear",
    "replay_count",
    "exact_receipt_replay",
    "clear_observed",
    "response_drop_operation",
    "response_drop_marker",
    "response_drop_fired",
    "barrier_reached_path",
    "barrier_release_path",
    "barrier_reached",
    "barrier_release",
    "stop_receipt_barrier_reached_path",
    "stop_receipt_barrier_release_path",
    "stop_receipt_barrier_reached",
    "stop_receipt_barrier_release",
    "replay_receipt_barrier_reached_path",
    "replay_receipt_barrier_release_path",
    "replay_receipt_barrier_reached",
    "replay_receipt_barrier_release",
    "scan_trigger_path",
    "scan_reached_path",
    "scan_release_path",
    "scan_helper_reached",
    "scan_mirror_reached",
    "scan_release",
    "duplicate_stop_marker",
    "duplicate_stop_seen",
}

# The restarted daemon's stdout/stderr logs, written into each case root beside
# witness-evidence.json by every restarted-daemon start at
# daemon/e2e/production_linux_containment_witness_test.go:1723-1754
# (startLinuxResumeBarrierDaemonWitness),
# daemon/e2e/production_daemon_crash_witness_test.go:386-394
# (startProductionDaemonWitness) and
# daemon/e2e/production_linux_containment_replay_witness_test.go:754-762
# (startLinuxReplayDaemonWitness); the case exports a tail exactly when such a
# log exists, so a case that never restarted the daemon publishes nothing. Only
# the tail of a failed run is exported, as a sanitized projection of the
# daemon's own slog JSON records; the sources are never copied.
LEGACY_DAEMON_LOG_TAIL_BYTES = 64 << 10
LEGACY_DAEMON_LOG_LABEL = "second"
LEGACY_DAEMON_LOG_STREAMS = ("stdout", "stderr")
# The daemon's own slog.NewJSONHandler writer (daemon/internal/app/app.go:310)
# emits its JSON on stdout (daemon/cmd/symmetry-daemon/main.go:89). The
# projection publishes a text value only when it is one of the exact literals
# the daemon code can write into that field, so a credential-shaped value in
# one of these generic keys is dropped before publication, not masked:
#   msg   -- every daemon.log.<Level>("...") message literal under
#           daemon/internal/app (the files that carry daemon.log call sites).
#   state -- the terminal transition states (daemon/internal/state/state.go
#           isTerminalTransitionState) logged as stateName by
#           queueTerminalTransitionWithRetry / queueTerminalTransitionAndAcknowledgement
#           (outbox.go:166, 246); nativeTerminalPayload (goal_delivery.go:357) returns the
#           same three.
# Maintenance rule: a change that adds a producer or literal for one of these
# fields must extend the set in the same change; test-linux-v2-evidence.py
# scans the log call sites and the known producer call sites and fails when a
# literal is missing from its set. Values reaching these fields through a
# variable (for example a stateName passed down a helper, or the outcome values
# assigned from a literal at native_run.go:1584-1620, 2180-2210; commands.go:721
# and supervisory.go:140) are covered by this rule, not by that scan.
DAEMON_LOG_TIME = re.compile(
    r"^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,9})?(?:Z|[+-][0-9]{2}:[0-9]{2})$"
)
DAEMON_LOG_LEVELS = ("DEBUG", "INFO", "WARN", "ERROR")
DAEMON_LOG_MESSAGES = frozenset(
    {
        "advance_lease_expiry_failed",
        "claim_failed",
        "cleanup_recovered_workspace_failed",
        "cleanup_terminal_workspace_failed",
        "clear_native_usage_recovery_failed",
        "complete_provide_input_failed",
        "control_clock_skew_cleared",
        "control_clock_skew_detected",
        "delete_enrollment_intent_failed",
        "delete_stale_enrollment_intent_failed",
        "delete_terminal_journal_failed",
        "discard_unready_goal_session_attach_failed",
        "generate_cancelled_receipt_id_failed",
        "generate_claim_id_failed",
        "generate_command_acknowledgement_id_failed",
        "input_write_timeout",
        "linux_v2_native_assignment_blocked_by_owner_recovery",
        "list_cleanup_journals_failed",
        "list_journals_failed",
        "load_claim_intent_failed",
        "load_recovered_goal_session_failed",
        "load_unready_pi_resume_barrier_failed",
        "machine_enrolled",
        "mark_lease_expired_stale_failed",
        "mark_native_start_lease_expired_stale_failed",
        "mark_recovered_journal_stale_failed",
        "mark_workspace_recovery_required_failed",
        "native_goal_usage_retry_exhausted",
        "notification_client_stopped",
        "output_dropped_pending_budget",
        "persist_native_goal_usage_recovery_failed",
        "persist_native_terminal_stale_failed",
        "persist_prepared_startup_stale_failed",
        "persist_stale_process_exit_failed",
        "persist_startup_stale_failed",
        "queue_cancelled_transition_failed",
        "queue_command_acknowledgement_failed",
        "queue_completed_transition_failed",
        "queue_failed_transition_failed",
        "queue_native_goal_usage_before_cancel_failed",
        "queue_native_goal_usage_before_terminal_cancel_failed",
        "queue_native_goal_usage_failed",
        "queue_native_terminal_transition_failed",
        "queue_recovered_cancel_transition_failed",
        "queue_running_failed",
        "queue_terminal_transition_and_acknowledgement_failed",
        "queue_terminal_transition_failed",
        "record_recovered_cancel_process_stop_failed",
        "record_recovered_process_stop_failed",
        "record_workspace_failed",
        "recover_goal_session_attachment_failed",
        "recover_input_command_intents_failed",
        "recover_unclosed_goal_sessions_failed",
        "recover_unclosed_goal_sessions_pending",
        "recovered_cancel_process_stop_blocked_by_terminal",
        "recovered_input_process_stop_pending",
        "recovered_journal_stopped",
        "recovered_process_stop_blocked_by_terminal",
        "resolve_recovered_goal_session_stop_failed",
        "retain_recovered_cancel_workspace_failed",
        "retain_supervised_workspace_failed",
        "retain_unknown_goal_workspace_failed",
        "retry_native_goal_session_close_failed",
        "retry_native_goal_usage_failed",
        "runtime_heartbeat_failed",
        "runtime_poll_failed",
        "runtime_reconcile_failed",
        "runtime_registered",
        "save_claim_grant_failed",
        "save_claim_intent_failed",
        "schedule_process_exit_cleanup_failed",
        "stop_recovered_cancel_goal_session_unproven",
        "stop_recovered_cancel_process_failed",
        "stop_recovered_cancel_process_unavailable",
        "stop_recovered_goal_session_unproven",
        "stop_recovered_process_failed",
        "stop_recovered_process_unavailable",
    }
)
DAEMON_LOG_TEXT_VALUES = {
    "state": frozenset({"cancelled", "completed", "failed"}),
    "stage": frozenset(
        {
            "build_environment",
            "encode_input",
            "goal_admission",
            "goal_admission_required",
            "harness_capability",
            "initial_lease_deadline",
            "invalid_admission",
            "linux_v2_required",
            "mark_workspace_recovery_required",
            "prepare_workspace",
            "process_exit",
            "queue_running",
            "read_process_identity",
            "record_process",
            "start_agent",
        }
    ),
    "reason": frozenset(
        {
            "ack ownership lost",
            "cancel",
            "claim ownership lost",
            "continue",
            "event ownership lost",
            "lease expired",
            "lease expired during renewal",
            "lease fence is incomplete",
            "lease renewal failed",
            "local lease watchdog renewal failed",
            "not eligible for reconcile",
            "relative lease deadline elapsed",
            "relative lease deadline elapsed during renewal",
            "renewed lease has no safe local deadline",
            "renewed lease is already unsafe",
            "stale_stop",
            "terminal",
            "transition ownership lost",
            "unknown_stop",
        }
    ),
    "outcome": frozenset({"applied", "failed", "rejected"}),
    "kind": frozenset({"acknowledgement", "control_failure_event", "terminal transition", "transition"}),
}
DAEMON_LOG_INT_KEYS = ("attempt", "bytes", "generation", "lease_safety_margin_ms", "runtime_epoch", "skew_ms")
DAEMON_LOG_INT_LIMIT = 1 << 31

COMPOSE_REFUSAL_PREDICATES = (
    "claim_fence_observed",
    "no_native_task_process",
    "no_task_result",
    "no_process_authority",
    "no_stop_receipt",
    "no_provider_access",
    "non_goal_work_item",
)
COMPOSE_REFUSAL_HASHES = ("work_item_id_sha256", "task_id_sha256", "run_id_sha256", "runtime_id_sha256")


def fail(message: str) -> None:
    raise SystemExit(f"redacted evidence export failed: {message}")


def require_no_excluded_witness_file(
    roots: tuple[pathlib.Path, ...], sources: tuple[pathlib.Path, ...] = ()
) -> None:
    for root in roots:
        for name in EXCLUDED_WITNESS_NAMES:
            candidate = root / name
            if candidate.is_symlink() or candidate.exists():
                fail(f"{name} is a harness-private App stderr capture and is never exported")
    for source in sources:
        for name in EXCLUDED_WITNESS_NAMES:
            if name in source.parts:
                fail(f"{name} is a harness-private App stderr capture and is never exported")


def reject_duplicate_keys(pairs):
    value = {}
    for key, child in pairs:
        if key in value:
            raise ValueError("duplicate JSON member")
        value[key] = child
    return value


def validate_document(data: bytes, secret_values: tuple[bytes, ...]) -> dict:
    try:
        document = json.loads(data.decode("utf-8", errors="strict"), object_pairs_hook=reject_duplicate_keys)
    except (UnicodeError, ValueError, json.JSONDecodeError):
        fail("allowlisted evidence is not strict JSON")
    if not isinstance(document, dict):
        fail("allowlisted evidence root is not an object")
    if any(secret and secret in data for secret in secret_values):
        fail("allowlisted evidence contains a configured credential value")
    try:
        decoded_secrets = tuple(secret.decode("utf-8", errors="strict") for secret in secret_values if secret)
    except UnicodeError:
        fail("configured credential values are not UTF-8")

    def inspect(value) -> None:
        if isinstance(value, dict):
            for key, child in value.items():
                inspect(key)
                normalized = re.sub(r"[^a-z0-9_]", "", key.lower())
                if any(forbidden in normalized for forbidden in FORBIDDEN_KEYS):
                    fail("allowlisted evidence contains a credential or raw-request field")
                inspect(child)
        elif isinstance(value, list):
            for child in value:
                inspect(child)
        elif isinstance(value, str) and any(secret in value for secret in decoded_secrets):
            fail("allowlisted evidence contains a configured credential value")

    inspect(document)
    return document


def reject_unknown(document: dict, allowed: set[str], context: str) -> None:
    unknown = set(document) - allowed
    if unknown:
        fail(f"legacy {context} contains unknown fields: {', '.join(sorted(unknown))}")
