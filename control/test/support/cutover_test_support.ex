defmodule SymmetryControl.CutoverTestSupport do
  @moduledoc false

  alias SymmetryControl.Repo

  # Child tables must be deleted before every table they reference. Row-level DELETE takes
  # only RowExclusiveLock, so resetting inside a sandboxed test or alongside another PG
  # session never contends for TRUNCATE's AccessExclusiveLock.
  @delete_order [
    "worktree_relay_transfers",
    "user_inbox_items",
    "thread_subscriptions",
    "threads",
    "held_drafts",
    "approval_requests",
    "room_events",
    "workroom_mutation_receipts",
    "pr_review_requests",
    "gdd_stage_intents",
    "gdd_human_confirmation_grants",
    "agent_switch_handoffs",
    "worktree_claims",
    "run_commands",
    "leases",
    "run_session_segments",
    "team_credential_grants",
    "memory_citations",
    "memory_revision_inputs",
    "dream_attempt_inputs",
    "memory_revisions",
    "memory_notes",
    "dream_claim_attempts",
    "dream_batch_claims",
    "collected_turns",
    "collected_session_incarnations",
    "collected_sessions",
    "collected_ingest_receipts",
    "harness_merge_proposals",
    "instance_harness_status",
    "operator_alerts",
    "recall_tokens",
    "enrollment_receipts",
    "task_contract_revisions",
    "task_plan_items",
    "task_pinned_artifacts",
    "run_admin_stops",
    "instance_forfeits",
    "run_stops_legacy",
    "run_stops",
    "run_no_launch_stops",
    "runs",
    "execution_requests",
    "workrooms",
    "tasks",
    "harness_bundle_revisions",
    "automation_triggers",
    "webhook_deliveries",
    "worktrees",
    "repositories",
    "team_credentials",
    "projects",
    "instances",
    "oban_jobs",
    "harness_artifact_approvals",
    "user_sessions",
    "users"
  ]

  @doc "Clears committed test rows from every mutable domain table and resets the drain singleton."
  def reset_store! do
    Enum.each(@delete_order, fn table ->
      Repo.query!("DELETE FROM #{table}")
    end)

    Repo.query!("""
    INSERT INTO cutover_drain_state (id, state, drain_epoch, state_version, drain_id, reason, entered_by_user_id, entered_at, exited_by_user_id, exited_at, updated_at)
    VALUES (1, 'inactive', 0, 0, NULL, NULL, NULL, NULL, NULL, NULL, now())
    ON CONFLICT (id) DO UPDATE SET
      state = 'inactive',
      drain_epoch = 0,
      state_version = 0,
      drain_id = NULL,
      reason = NULL,
      entered_by_user_id = NULL,
      entered_at = NULL,
      exited_by_user_id = NULL,
      exited_at = NULL,
      updated_at = now()
    """)

    :ok
  end
end
