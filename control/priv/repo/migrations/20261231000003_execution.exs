defmodule SymmetryControl.Repo.Migrations.Execution do
  @moduledoc """
  Schema baseline: execution Requests, Runs, the Run Fence rows, occupancy, stop facts and automation.

  There is no upgrade chain before 1.0 (ADR 0006): change the schema by editing this
  baseline, then run `mix ecto.reset`.
  """

  use Ecto.Migration

  @schema ~S"""
  CREATE TABLE execution_requests (
    id uuid DEFAULT uuidv7() NOT NULL,
    workroom_id uuid NOT NULL,
    task_id uuid,
    root_request_id uuid,
    kind varchar(255) NOT NULL,
    stage varchar(255),
    disposition varchar(255) NOT NULL,
    access_mode varchar(255) NOT NULL,
    target_agent_profile varchar(255),
    cause_event_seq bigint NOT NULL,
    epoch_id bigint NOT NULL,
    reconcile_attempt integer DEFAULT 0 NOT NULL,
    current_generation bigint DEFAULT 1 NOT NULL,
    max_physical_attempts integer DEFAULT 2 NOT NULL,
    state varchar(255) DEFAULT 'pending' NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    seed_payload jsonb,
    CONSTRAINT execution_requests_access_mode_check CHECK ((access_mode IN ('writer', 'readonly'))),
    CONSTRAINT execution_requests_disposition_check CHECK ((disposition IN ('wake', 'steer', 'steer_unknown', 'stage'))),
    CONSTRAINT execution_requests_generation_bound CHECK ((current_generation <= max_physical_attempts)),
    CONSTRAINT execution_requests_kind_check CHECK ((kind IN ('chat_turn', 'readonly_review', 'reconcile_draft', 'gdd_stage', 'gate_check', 'external_effect'))),
    CONSTRAINT execution_requests_stage_check CHECK (((stage IS NULL) OR (stage IN ('implement', 'simplify', 'review', 'gates', 'publish')))),
    CONSTRAINT execution_requests_state_check CHECK ((state IN ('pending', 'running', 'applied', 'superseded', 'done', 'held_for_human'))),
    PRIMARY KEY (id),
    FOREIGN KEY (root_request_id) REFERENCES execution_requests(id) ON DELETE SET NULL,
    FOREIGN KEY (task_id) REFERENCES tasks(id) ON DELETE SET NULL,
    FOREIGN KEY (workroom_id) REFERENCES workrooms(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX execution_requests_cause_key ON execution_requests (workroom_id, cause_event_seq, target_agent_profile, reconcile_attempt);

  CREATE INDEX execution_requests_workroom_id_target_agent_profile_state_index ON execution_requests (workroom_id, target_agent_profile, state);

  CREATE TABLE runs (
    id uuid DEFAULT uuidv7() NOT NULL,
    execution_request_id uuid NOT NULL,
    instance_id uuid NOT NULL,
    generation bigint NOT NULL,
    claim_id uuid NOT NULL,
    access_mode varchar(255) NOT NULL,
    bundle_revision_id uuid,
    harness_session_id varchar(255),
    subject_commit_oid varchar(255),
    started_room_seq bigint DEFAULT 0 NOT NULL,
    observed_room_seq bigint DEFAULT 0 NOT NULL,
    workspace_display jsonb,
    state varchar(255) DEFAULT 'claimed' NOT NULL,
    terminal_transition_id varchar(255),
    terminal_body_sha256 bytea,
    terminal_body jsonb,
    terminal_accepted_at timestamptz,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    epoch_id bigint DEFAULT 0 NOT NULL,
    active_turn_id text,
    active_turn_steer_mode varchar(255),
    last_turn_id text,
    advisory_progress_seq bigint DEFAULT 0 NOT NULL,
    seed_room_seq bigint DEFAULT 0 NOT NULL,
    seed_sha256 varchar(255),
    seed_redaction_version bigint DEFAULT 0 NOT NULL,
    dispatched_turn_id text,
    dispatched_redaction_version bigint,
    dispatched_at timestamptz,
    observed_native_session_id text,
    admit_request_sha256 bytea,
    admission_seed_payload jsonb,
    admission_canonical_seed_json text,
    admission_local_worktree_id text,
    admission_worktree_id uuid,
    CONSTRAINT runs_access_mode_check CHECK ((access_mode IN ('writer', 'readonly'))),
    CONSTRAINT runs_active_turn_steer_mode_check CHECK (((active_turn_steer_mode IS NULL) OR (active_turn_steer_mode IN ('native_mid_turn', 'next_turn', 'unsupported')))),
    CONSTRAINT runs_writer_admission_check CHECK ((access_mode <> 'writer' OR admission_worktree_id IS NOT NULL)),
    CONSTRAINT runs_state_check CHECK ((state IN ('claimed', 'running', 'stopping', 'succeeded', 'failed', 'stopped', 'forfeited'))),
    PRIMARY KEY (id),
    FOREIGN KEY (bundle_revision_id) REFERENCES harness_bundle_revisions(id) ON DELETE SET NULL,
    FOREIGN KEY (execution_request_id) REFERENCES execution_requests(id) ON DELETE CASCADE,
    FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE RESTRICT
  );

  CREATE UNIQUE INDEX runs_claim_id_index ON runs (claim_id);

  CREATE UNIQUE INDEX runs_execution_request_id_generation_index ON runs (execution_request_id, generation);

  CREATE INDEX runs_execution_request_id_state_index ON runs (execution_request_id, state);

  CREATE UNIQUE INDEX runs_one_active_per_request ON runs (execution_request_id) WHERE (state IN ('claimed', 'running', 'stopping'));

  CREATE INDEX runs_instance_id_index ON runs (instance_id);

  CREATE INDEX runs_writer_worktree_index ON runs (instance_id, admission_worktree_id) WHERE (access_mode = 'writer');

  ALTER TABLE room_events ADD CONSTRAINT room_events_source_run_id_fkey FOREIGN KEY (source_run_id) REFERENCES runs(id) ON DELETE SET NULL;

  CREATE TABLE leases (
    run_id uuid NOT NULL,
    claim_id uuid NOT NULL,
    lease_token_sha256 bytea NOT NULL,
    runtime_epoch bigint DEFAULT 0 NOT NULL,
    expires_at timestamptz NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (run_id),
    FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE CASCADE
  );

  CREATE TABLE run_commands (
    id uuid DEFAULT uuidv7() NOT NULL,
    run_id uuid NOT NULL,
    command_seq bigint NOT NULL,
    kind varchar(255) NOT NULL,
    covered_room_seq bigint,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    state varchar(255) DEFAULT 'pending' NOT NULL,
    applied_in_turn_id varchar(255),
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    target_turn_id text,
    CONSTRAINT run_commands_kind_check CHECK ((kind IN ('steer', 'abort', 'approve_tool'))),
    CONSTRAINT run_commands_state_check CHECK ((state IN ('pending', 'dispatched', 'applied', 'rejected', 'expired', 'unknown'))),
    PRIMARY KEY (id),
    FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX run_commands_run_id_command_seq_index ON run_commands (run_id, command_seq);

  CREATE TABLE turn_receipts (
    run_id uuid NOT NULL,
    turn_id text NOT NULL,
    status varchar(255) NOT NULL,
    closed_reason varchar(255),
    start_request_sha256 bytea NOT NULL,
    start_receipt jsonb NOT NULL,
    publish_request_sha256 bytea,
    publish_receipt jsonb,
    hold_request_sha256 bytea,
    hold_receipt jsonb,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT turn_receipts_closed_has_reason_check CHECK (((status = 'open') OR (closed_reason IS NOT NULL))),
    CONSTRAINT turn_receipts_closed_reason_check CHECK (((closed_reason IS NULL) OR (closed_reason IN ('published', 'held', 'terminal', 'switched', 'expired', 'forfeited')))),
    CONSTRAINT turn_receipts_single_result_check CHECK (((publish_receipt IS NULL) OR (hold_receipt IS NULL))),
    CONSTRAINT turn_receipts_status_check CHECK ((status IN ('open', 'closed'))),
    PRIMARY KEY (run_id, turn_id),
    FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE CASCADE
  );

  CREATE TABLE held_drafts (
    id uuid DEFAULT uuidv7() NOT NULL,
    workroom_id uuid NOT NULL,
    run_id uuid NOT NULL,
    turn_id text NOT NULL,
    source_room_seq bigint NOT NULL,
    event_seq bigint NOT NULL,
    root_request_id uuid,
    reconcile_attempt integer DEFAULT 0 NOT NULL,
    state varchar(255) DEFAULT 'reconciling' NOT NULL,
    missed_events jsonb DEFAULT '[]'::jsonb NOT NULL,
    workspace_display jsonb,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT held_drafts_attempt_bound_check CHECK (((reconcile_attempt >= 0) AND (reconcile_attempt <= 2))),
    CONSTRAINT held_drafts_state_check CHECK ((state IN ('reconciling', 'held_for_human', 'resolved'))),
    PRIMARY KEY (id),
    FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE CASCADE,
    FOREIGN KEY (workroom_id) REFERENCES workrooms(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX held_drafts_run_id_turn_id_index ON held_drafts (run_id, turn_id);

  CREATE TABLE approval_requests (
    id uuid DEFAULT uuidv7() NOT NULL,
    workroom_id uuid NOT NULL,
    run_id uuid NOT NULL,
    turn_id text NOT NULL,
    status varchar(255) DEFAULT 'pending' NOT NULL,
    payload jsonb DEFAULT '{}'::jsonb NOT NULL,
    requested_at timestamptz DEFAULT now() NOT NULL,
    resolved_at timestamptz,
    resolved_by_user_id uuid,
    CONSTRAINT approval_requests_status_check CHECK ((status IN ('pending', 'approved', 'rejected', 'expired'))),
    PRIMARY KEY (id),
    FOREIGN KEY (resolved_by_user_id) REFERENCES users(id) ON DELETE SET NULL,
    FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE CASCADE,
    FOREIGN KEY (workroom_id) REFERENCES workrooms(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX approval_requests_one_pending_per_turn ON approval_requests (run_id, turn_id) WHERE (status = 'pending');

  CREATE INDEX approval_requests_run_id_status_index ON approval_requests (run_id, status);

  CREATE INDEX approval_requests_workroom_id_status_index ON approval_requests (workroom_id, status);

  CREATE TABLE worktree_claims (
    instance_id uuid NOT NULL,
    worktree_id uuid NOT NULL,
    owner_run_id uuid,
    owner_fence jsonb,
    active_switch_id uuid,
    fenced_until_stop_of_run_id uuid,
    lock_version bigint DEFAULT 1 NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (instance_id, worktree_id),
    FOREIGN KEY (fenced_until_stop_of_run_id) REFERENCES runs(id) ON DELETE SET NULL,
    FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE CASCADE,
    FOREIGN KEY (owner_run_id) REFERENCES runs(id) ON DELETE SET NULL,
    CONSTRAINT worktree_claims_worktree_coordinates_fkey FOREIGN KEY (instance_id, worktree_id) REFERENCES worktrees(instance_id, id) ON DELETE CASCADE
  );

  CREATE INDEX worktree_claims_owner_run_id_index ON worktree_claims (owner_run_id);

  CREATE INDEX worktree_claims_fenced_until_stop_of_run_id_index ON worktree_claims (fenced_until_stop_of_run_id);

  CREATE TABLE run_stops (
    run_id uuid NOT NULL,
    claim_id uuid NOT NULL,
    worktree_id uuid NOT NULL,
    release_lock_version bigint NOT NULL,
    stop_proof jsonb NOT NULL,
    proof_sha256 bytea NOT NULL,
    accepted_at timestamptz NOT NULL,
    CONSTRAINT run_stops_release_lock_version_check CHECK ((release_lock_version >= 1)),
    PRIMARY KEY (run_id),
    FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE RESTRICT
  );

  CREATE TABLE run_no_launch_stops (
    run_id uuid NOT NULL,
    claim_id uuid NOT NULL,
    instance_id uuid NOT NULL,
    worktree_id uuid NOT NULL,
    local_worktree_id text NOT NULL,
    ack_lock_version bigint NOT NULL,
    recorded_at timestamptz NOT NULL,
    CONSTRAINT run_no_launch_stops_ack_version_check CHECK ((ack_lock_version >= 1)),
    PRIMARY KEY (run_id),
    FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE RESTRICT,
    FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE RESTRICT,
    FOREIGN KEY (worktree_id) REFERENCES worktrees(id) ON DELETE RESTRICT
  );

  CREATE UNIQUE INDEX run_no_launch_stops_claim_id_index ON run_no_launch_stops (claim_id);

  CREATE TABLE run_admin_stops (
    run_id uuid NOT NULL,
    instance_id uuid NOT NULL,
    revoke_epoch bigint NOT NULL,
    worktree_id uuid,
    recorded_at timestamptz NOT NULL,
    CONSTRAINT run_admin_stops_revoke_epoch_check CHECK ((revoke_epoch >= 0)),
    PRIMARY KEY (run_id),
    FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE RESTRICT,
    FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE RESTRICT
  );

  CREATE TABLE worktree_reconcile_requests (
    instance_id uuid NOT NULL,
    worktree_id uuid NOT NULL,
    local_worktree_id text NOT NULL,
    reason text NOT NULL,
    reported_owner_run_id uuid,
    authoritative_owner_run_id uuid,
    requested_at timestamptz NOT NULL,
    resolved_at timestamptz,
    CONSTRAINT worktree_reconcile_requests_reason_check CHECK ((reason = ANY (ARRAY['control_occupied_daemon_unclaimed'::text, 'daemon_claimed_control_unoccupied'::text, 'owner_mismatch'::text]))),
    PRIMARY KEY (instance_id, worktree_id),
    FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE CASCADE,
    FOREIGN KEY (worktree_id) REFERENCES worktrees(id) ON DELETE CASCADE
  );

  CREATE INDEX worktree_reconcile_requests_instance_id_resolved_at_index ON worktree_reconcile_requests (instance_id, resolved_at);

  CREATE TABLE agent_switch_handoffs (
    id uuid DEFAULT uuidv7() NOT NULL,
    task_id uuid NOT NULL,
    worktree_id uuid NOT NULL,
    switch_id uuid NOT NULL,
    from_run_id uuid NOT NULL,
    from_fence jsonb,
    state varchar(255) DEFAULT 'pending' NOT NULL,
    stop_proof jsonb,
    fidelity jsonb,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    to_agent_profile text,
    source_session_id text,
    source_end_offset bigint,
    room_seq_cut bigint,
    seeded_target_session_id text,
    stop_receipt_body jsonb,
    completion_body_sha256 bytea,
    completion_error text,
    CONSTRAINT agent_switch_handoffs_profile_check CHECK (((to_agent_profile IS NULL) OR ((char_length(to_agent_profile) >= 1) AND (char_length(to_agent_profile) <= 128)))),
    CONSTRAINT agent_switch_handoffs_state_check CHECK ((state IN ('pending', 'stop_proven', 'completed', 'aborted', 'superseded'))),
    PRIMARY KEY (id),
    FOREIGN KEY (from_run_id) REFERENCES runs(id) ON DELETE RESTRICT,
    FOREIGN KEY (task_id) REFERENCES tasks(id) ON DELETE CASCADE,
    FOREIGN KEY (worktree_id) REFERENCES worktrees(id) ON DELETE RESTRICT
  );

  CREATE UNIQUE INDEX agent_switch_handoffs_switch_id_index ON agent_switch_handoffs (switch_id);

  CREATE TABLE worktree_relay_transfers (
    id uuid DEFAULT uuidv7() NOT NULL,
    task_id uuid NOT NULL,
    workroom_id uuid NOT NULL,
    source_instance_id uuid NOT NULL,
    source_worktree_id uuid NOT NULL,
    target_instance_id uuid NOT NULL,
    candidate_oid varchar(255) NOT NULL,
    file_manifest_sha256 varchar(255) NOT NULL,
    manifest jsonb DEFAULT '{}'::jsonb NOT NULL,
    excluded_paths varchar(255)[] DEFAULT ARRAY[]::varchar[] NOT NULL,
    state varchar(255) DEFAULT 'staged' NOT NULL,
    consented_by_user_id uuid,
    consented_at timestamptz,
    expires_at timestamptz NOT NULL,
    verified_target_worktree_id uuid,
    completed_at timestamptz,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT worktree_relay_transfers_state_check CHECK ((state IN ('staged', 'consented', 'reserved', 'rolling_back', 'transferred', 'expired', 'aborted'))),
    PRIMARY KEY (id),
    FOREIGN KEY (consented_by_user_id) REFERENCES users(id) ON DELETE SET NULL,
    FOREIGN KEY (source_instance_id) REFERENCES instances(id) ON DELETE RESTRICT,
    FOREIGN KEY (source_worktree_id) REFERENCES worktrees(id) ON DELETE RESTRICT,
    FOREIGN KEY (target_instance_id) REFERENCES instances(id) ON DELETE RESTRICT,
    FOREIGN KEY (task_id) REFERENCES tasks(id) ON DELETE CASCADE,
    FOREIGN KEY (verified_target_worktree_id) REFERENCES worktrees(id) ON DELETE SET NULL,
    FOREIGN KEY (workroom_id) REFERENCES workrooms(id) ON DELETE CASCADE
  );

  CREATE INDEX worktree_relay_transfers_task_id_state_index ON worktree_relay_transfers (task_id, state);

  CREATE TABLE team_credential_grants (
    run_id uuid NOT NULL,
    team_credential_id uuid NOT NULL,
    granted_at timestamptz DEFAULT now() NOT NULL,
    PRIMARY KEY (run_id, team_credential_id),
    FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE CASCADE,
    FOREIGN KEY (team_credential_id) REFERENCES team_credentials(id) ON DELETE CASCADE
  );

  CREATE INDEX team_credential_grants_team_credential_id_index ON team_credential_grants (team_credential_id);

  CREATE TABLE gdd_stage_intents (
    id uuid DEFAULT uuidv7() NOT NULL,
    task_id uuid NOT NULL,
    mode_generation bigint NOT NULL,
    stage varchar(255) NOT NULL,
    subject_commit_oid varchar(255) NOT NULL,
    contract_rev integer NOT NULL,
    check_policy_sha256 bytea NOT NULL,
    bundle_revision_id uuid,
    admitted_instance_id uuid,
    admitted_run_id uuid,
    action_key varchar(255) NOT NULL,
    state varchar(255) DEFAULT 'pending' NOT NULL,
    remote_receipt jsonb,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    destination jsonb,
    CONSTRAINT gdd_stage_intents_admitted_run_check CHECK ((((state)::text <> ALL ((ARRAY['dispatch_admitted', 'running'])::text[])) OR ((admitted_instance_id IS NOT NULL) AND (admitted_run_id IS NOT NULL)))),
    CONSTRAINT gdd_stage_intents_state_check CHECK ((state IN ('pending', 'dispatch_admitted', 'running', 'succeeded', 'already_issued', 'potentially_issued', 'aborted_before_send', 'failed', 'unknown_needs_readback', 'superseded'))),
    PRIMARY KEY (id),
    FOREIGN KEY (admitted_instance_id) REFERENCES instances(id) ON DELETE RESTRICT,
    FOREIGN KEY (admitted_run_id) REFERENCES runs(id) ON DELETE RESTRICT,
    FOREIGN KEY (bundle_revision_id) REFERENCES harness_bundle_revisions(id) ON DELETE RESTRICT,
    FOREIGN KEY (task_id) REFERENCES tasks(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX gdd_stage_intents_action_key_index ON gdd_stage_intents (action_key);

  CREATE INDEX gdd_stage_intents_task_generation_index ON gdd_stage_intents (task_id, mode_generation);

  CREATE UNIQUE INDEX gdd_stage_intents_tuple_null_bundle_uniq ON gdd_stage_intents (task_id, mode_generation, stage, contract_rev, check_policy_sha256, subject_commit_oid) WHERE (bundle_revision_id IS NULL);

  CREATE UNIQUE INDEX gdd_stage_intents_tuple_with_bundle_uniq ON gdd_stage_intents (task_id, mode_generation, stage, contract_rev, check_policy_sha256, bundle_revision_id, subject_commit_oid) WHERE (bundle_revision_id IS NOT NULL);

  CREATE TABLE gdd_human_confirmation_grants (
    id uuid DEFAULT uuidv7() NOT NULL,
    task_id uuid NOT NULL,
    action_key varchar(255) NOT NULL,
    provider varchar(255) NOT NULL,
    destination_repo varchar(255) NOT NULL,
    target_branch varchar(255) NOT NULL,
    granted_by_user_id uuid NOT NULL,
    granted_by_actor varchar(255) NOT NULL,
    consumed_at timestamptz,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT gdd_human_grants_provider_check CHECK ((provider IN ('github', 'azure_devops'))),
    PRIMARY KEY (id),
    FOREIGN KEY (granted_by_user_id) REFERENCES users(id) ON DELETE RESTRICT,
    FOREIGN KEY (task_id) REFERENCES tasks(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX gdd_human_confirmation_grants_task_id_action_key_index ON gdd_human_confirmation_grants (task_id, action_key);

  CREATE TABLE automation_triggers (
    id uuid DEFAULT uuidv7() NOT NULL,
    repository_id uuid NOT NULL,
    provider varchar(255) NOT NULL,
    subscription_id varchar(255) NOT NULL,
    organization varchar(255),
    project_name varchar(255),
    secret_ciphertext bytea NOT NULL,
    secret_sha256 bytea NOT NULL,
    trigger_policy_rev integer DEFAULT 1 NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT automation_triggers_policy_rev_check CHECK ((trigger_policy_rev >= 1)),
    CONSTRAINT automation_triggers_provider_check CHECK ((provider IN ('github', 'azure_devops'))),
    PRIMARY KEY (id),
    FOREIGN KEY (repository_id) REFERENCES repositories(id) ON DELETE CASCADE
  );

  CREATE UNIQUE INDEX automation_triggers_provider_subscription_id_index ON automation_triggers (provider, subscription_id);

  CREATE TABLE pr_review_requests (
    id uuid DEFAULT uuidv7() NOT NULL,
    repository_id uuid NOT NULL,
    trigger_id uuid,
    task_id uuid,
    provider varchar(255) NOT NULL,
    pr_number bigint NOT NULL,
    base_oid varchar(255),
    head_oid varchar(255),
    source_ref_name varchar(255),
    target_ref_name varchar(255),
    is_draft boolean DEFAULT false NOT NULL,
    trigger_policy_rev integer DEFAULT 1 NOT NULL,
    semantic_key varchar(255) NOT NULL,
    action_key varchar(255) NOT NULL,
    mode_generation bigint DEFAULT 1 NOT NULL,
    assigned_poster_instance_id uuid,
    admitted_instance_id uuid,
    admitted_poster_actor varchar(255),
    state varchar(255) DEFAULT 'pending' NOT NULL,
    runner_profile varchar(255),
    packet jsonb,
    packet_sha256 bytea,
    review_body text,
    reviewed_head_oid varchar(255),
    reviewed_iteration_id bigint,
    review_attempts integer DEFAULT 0 NOT NULL,
    attempt_nonce varchar(255),
    dispatched_at timestamptz,
    defer_until timestamptz,
    review_receipt jsonb,
    inserted_at timestamptz DEFAULT now() NOT NULL,
    updated_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT pr_review_requests_oid_check CHECK ((((state IN ('unbound', 'waiting_for_human_runner')) AND (base_oid IS NULL) AND (head_oid IS NULL)) OR (((base_oid)::text ~ '^([0-9a-f]{40}|[0-9a-f]{64})$'::text) AND ((head_oid)::text ~ '^([0-9a-f]{40}|[0-9a-f]{64})$'::text)))),
    CONSTRAINT pr_review_requests_state_check CHECK ((state IN ('unbound', 'pending', 'review_dispatched', 'awaiting_poster', 'dispatch_admitted', 'succeeded', 'already_issued', 'potentially_issued', 'aborted_before_send', 'failed', 'unknown_needs_readback', 'superseded', 'waiting_for_human_runner'))),
    PRIMARY KEY (id),
    FOREIGN KEY (admitted_instance_id) REFERENCES instances(id) ON DELETE SET NULL,
    FOREIGN KEY (assigned_poster_instance_id) REFERENCES instances(id) ON DELETE SET NULL,
    FOREIGN KEY (repository_id) REFERENCES repositories(id) ON DELETE CASCADE,
    FOREIGN KEY (task_id) REFERENCES tasks(id) ON DELETE SET NULL,
    FOREIGN KEY (trigger_id) REFERENCES automation_triggers(id) ON DELETE RESTRICT
  );

  CREATE UNIQUE INDEX pr_review_requests_action_key_index ON pr_review_requests (action_key);

  CREATE UNIQUE INDEX pr_review_requests_semantic_key_index ON pr_review_requests (semantic_key);

  CREATE INDEX pr_review_requests_state_inserted_at_index ON pr_review_requests (state, inserted_at);

  CREATE TABLE webhook_deliveries (
    id uuid DEFAULT uuidv7() NOT NULL,
    provider varchar(255) NOT NULL,
    subscription_id varchar(255) NOT NULL,
    delivery_id varchar(255) NOT NULL,
    event varchar(255),
    payload_sha256 bytea NOT NULL,
    status varchar(255) DEFAULT 'received' NOT NULL,
    received_at timestamptz DEFAULT now() NOT NULL,
    CONSTRAINT webhook_deliveries_provider_check CHECK ((provider IN ('github', 'azure_devops'))),
    PRIMARY KEY (id)
  );

  CREATE UNIQUE INDEX webhook_deliveries_provider_subscription_id_delivery_id_index ON webhook_deliveries (provider, subscription_id, delivery_id);

  CREATE VIEW protocol_run_resolutions AS
  SELECT run_id FROM run_stops
  UNION
  SELECT run_id FROM run_no_launch_stops
  UNION
  SELECT run_id FROM run_admin_stops;

  CREATE VIEW protocol_unstopped_writer_runs AS
  SELECT r.id AS run_id,
         COALESCE(e.task_id, wr.task_id) AS task_id,
         r.instance_id,
         r.admission_worktree_id
    FROM runs r
    LEFT JOIN execution_requests e ON e.id = r.execution_request_id
    LEFT JOIN workrooms wr ON wr.id = e.workroom_id
   WHERE r.access_mode = 'writer'
     -- One probe per stop table, so each anti-join can use that table's run_id key.
     AND NOT EXISTS (SELECT 1 FROM run_stops s WHERE s.run_id = r.id)
     AND NOT EXISTS (SELECT 1 FROM run_no_launch_stops n WHERE n.run_id = r.id)
     AND NOT EXISTS (SELECT 1 FROM run_admin_stops a WHERE a.run_id = r.id);

  CREATE VIEW protocol_live_runs AS
  SELECT r.id AS run_id,
         COALESCE(e.task_id, wr.task_id) AS task_id,
         r.access_mode
    FROM runs r
    LEFT JOIN execution_requests e ON e.id = r.execution_request_id
    LEFT JOIN workrooms wr ON wr.id = e.workroom_id
    JOIN leases l ON l.run_id = r.id
   WHERE r.state IN ('claimed', 'running', 'stopping')
     AND l.expires_at >= now();

  CREATE VIEW protocol_pause_satisfied_tasks AS
  SELECT t.id AS task_id
    FROM tasks t
   WHERE NOT EXISTS (SELECT 1 FROM protocol_unstopped_writer_runs u WHERE u.task_id = t.id);

  CREATE VIEW protocol_occupied_worktrees AS
  SELECT u.instance_id, u.admission_worktree_id AS worktree_id, u.run_id AS owner_run_id, u.task_id
    FROM protocol_unstopped_writer_runs u
   WHERE u.admission_worktree_id IS NOT NULL
  UNION
  SELECT c.instance_id, c.worktree_id, u.run_id, u.task_id
    FROM protocol_unstopped_writer_runs u
    JOIN worktree_claims c
      ON c.owner_run_id = u.run_id OR c.fenced_until_stop_of_run_id = u.run_id;

  CREATE VIEW protocol_resume_allowed_tasks AS
  SELECT t.id AS task_id
    FROM tasks t
   WHERE NOT EXISTS (SELECT 1 FROM protocol_unstopped_writer_runs u WHERE u.task_id = t.id)
     AND NOT EXISTS (
           SELECT 1 FROM protocol_live_runs l WHERE l.task_id = t.id AND l.access_mode = 'writer'
         )
     AND (
           t.worktree_id IS NULL OR NOT EXISTS (
             SELECT 1 FROM protocol_occupied_worktrees o WHERE o.worktree_id = t.worktree_id
           )
         )
     AND NOT EXISTS (
           SELECT 1 FROM gdd_stage_intents g WHERE g.task_id = t.id AND g.state IN ('dispatch_admitted', 'running', 'potentially_issued', 'unknown_needs_readback')
         )
     AND NOT EXISTS (
           SELECT 1 FROM pr_review_requests p WHERE p.task_id = t.id AND p.state IN ('dispatch_admitted', 'potentially_issued', 'unknown_needs_readback')
         );

  CREATE VIEW protocol_drain_residuals AS
  WITH counts AS (
    SELECT
      (SELECT count(*) FROM protocol_live_runs) AS live_runs,
      (SELECT count(*) FROM (
         SELECT DISTINCT instance_id, worktree_id FROM protocol_occupied_worktrees
       ) occupied) AS occupied_worktrees,
      (SELECT count(*) FROM worktree_claims
        WHERE owner_run_id IS NOT NULL
           OR fenced_until_stop_of_run_id IS NOT NULL
           OR active_switch_id IS NOT NULL) AS open_claims,
      (SELECT count(*) FROM tasks t
        WHERE NOT EXISTS (
          SELECT 1 FROM protocol_pause_satisfied_tasks p WHERE p.task_id = t.id
        )) AS pausing_tasks,
      (SELECT count(*) FROM agent_switch_handoffs
        WHERE state NOT IN ('completed', 'aborted', 'superseded')) AS active_switch_handoffs,
      (SELECT count(*) FROM worktree_relay_transfers
        WHERE state IN ('reserved', 'rolling_back')) AS active_relay_transfers,
      (SELECT count(*) FROM gdd_stage_intents
        WHERE state IN ('dispatch_admitted', 'running', 'potentially_issued', 'unknown_needs_readback')) AS unsettled_gdd_intents,
      (SELECT count(*) FROM pr_review_requests
        WHERE state IN ('dispatch_admitted', 'potentially_issued', 'unknown_needs_readback')) AS unsettled_pr_reviews
  )
  SELECT counts.*,
         (live_runs = 0 AND occupied_worktrees = 0 AND open_claims = 0 AND pausing_tasks = 0 AND
          active_switch_handoffs = 0 AND active_relay_transfers = 0 AND
          unsettled_gdd_intents = 0 AND unsettled_pr_reviews = 0) AS control_drained
    FROM counts;
  """

  def up, do: run(@schema)

  defp run(sql), do: sql |> String.split(";\n", trim: true) |> Enum.each(&execute/1)
end
