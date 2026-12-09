defmodule SymmetryControl.Repo.Migrations.V2Baseline do
  use Ecto.Migration

  def up do
    create table(:teams, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :slug, :string, null: false
      add :name, :string, null: false
      add :allowed_tenant_ids, {:array, :string}, null: false, default: fragment("'{}'::text[]")
      add :required_group_id, :string
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:teams, [:slug])

    create table(:users, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :team_id, references(:teams, type: :uuid, on_delete: :restrict), null: false
      add :entra_tid, :string, null: false
      add :entra_oid, :string, null: false
      add :email, :text
      add :display_name, :text
      add :disabled_at, :timestamptz
      add :group_verified_at, :timestamptz
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:users, [:entra_tid, :entra_oid])

    create table(:auth_login_transactions, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :state_hash, :binary, null: false
      add :nonce_hash, :binary, null: false
      add :browser_binding_hash, :binary, null: false
      add :code_challenge, :string, null: false
      add :return_to, :text
      add :expires_at, :timestamptz, null: false
      add :consumed_at, :timestamptz
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:auth_login_transactions, [:state_hash])

    create table(:user_sessions, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :user_id, references(:users, type: :uuid, on_delete: :restrict), null: false
      add :token_sha256, :binary, null: false
      add :expires_at, :timestamptz, null: false
      add :created_at, :timestamptz, null: false, default: fragment("now()")
      add :last_verified_at, :timestamptz
      add :revoked_at, :timestamptz
    end

    create unique_index(:user_sessions, [:token_sha256])
    create index(:user_sessions, [:user_id])

    create table(:projects, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :team_id, references(:teams, type: :uuid, on_delete: :restrict), null: false
      add :name, :string, null: false
      add :slug, :string, null: false
      add :lock_version, :bigint, null: false, default: 1
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:projects, [:team_id, :slug])

    create table(:repositories, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :project_id, references(:projects, type: :uuid, on_delete: :delete_all), null: false
      add :provider, :string, null: false
      add :external_id, :string
      add :full_name, :string, null: false
      add :default_branch, :string
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:repositories, [:project_id, :provider, :full_name])

    create table(:instances, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :owner_user_id, references(:users, type: :uuid, on_delete: :restrict), null: false
      add :instance_kind, :string, null: false
      add :hostname, :string, null: false
      add :os, :string, null: false
      add :arch, :string, null: false
      add :machine_fingerprint, :text, null: false
      add :token_sha256, :binary, null: false
      add :token_expires_at, :timestamptz, null: false
      add :revoked_at, :timestamptz
      add :group_verified_at, :timestamptz
      add :status, :string, null: false, default: "active"
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:instances, [:token_sha256])
    create unique_index(:instances, [:owner_user_id, :machine_fingerprint])

    create table(:recall_tokens, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :user_id, references(:users, type: :uuid, on_delete: :restrict), null: false
      add :parent_instance_id, references(:instances, type: :uuid, on_delete: :restrict)
      add :parent_session_id, references(:user_sessions, type: :uuid, on_delete: :restrict)
      add :project_scope_id, references(:projects, type: :uuid, on_delete: :restrict)
      add :token_sha256, :binary, null: false
      add :expires_at, :timestamptz, null: false
      add :revoked_at, :timestamptz
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:recall_tokens, [:token_sha256])

    create constraint(:recall_tokens, :recall_tokens_single_parent,
             check: "num_nonnulls(parent_instance_id, parent_session_id) = 1"
           )

    create table(:team_credentials, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :team_id, references(:teams, type: :uuid, on_delete: :restrict), null: false
      add :project_id, references(:projects, type: :uuid, on_delete: :restrict)
      add :name, :string, null: false
      add :kind, :string, null: false
      add :ciphertext, :binary, null: false
      add :rotation_required, :boolean, null: false, default: false
      add :lock_version, :bigint, null: false, default: 1
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:team_credentials, [:team_id, :name])

    create table(:harness_bundle_revisions, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :team_id, references(:teams, type: :uuid, on_delete: :restrict), null: false
      add :project_id, references(:projects, type: :uuid, on_delete: :restrict)
      add :revision, :bigint, null: false
      add :bundle_oid, :string, null: false
      add :manifest, :map, null: false, default: fragment("'{}'::jsonb")
      add :approved_by_user_id, references(:users, type: :uuid, on_delete: :restrict)
      add :approved_at, :timestamptz
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:harness_bundle_revisions, [:team_id, :revision])

    create table(:worktrees, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :instance_id, references(:instances, type: :uuid, on_delete: :delete_all), null: false
      add :repository_id, references(:repositories, type: :uuid, on_delete: :nilify_all)
      add :git_dir_fs_id, :string, null: false
      add :toplevel_fs_id, :string, null: false
      add :git_common_dir_fs_id, :string, null: false
      add :display_path, :string
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:worktrees, [:instance_id, :git_dir_fs_id])
    create unique_index(:worktrees, [:instance_id, :id])
    create unique_index(:worktrees, [:instance_id, :toplevel_fs_id])

    create table(:tasks, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :project_id, references(:projects, type: :uuid, on_delete: :restrict), null: false
      add :repository_id, references(:repositories, type: :uuid, on_delete: :nilify_all)
      add :number, :bigint, null: false
      add :title, :string, null: false
      add :state, :string, null: false, default: "open"
      add :execution_mode, :string, null: false, default: "interactive"
      add :mode_generation, :bigint, null: false, default: 1
      add :driver_user_id, references(:users, type: :uuid, on_delete: :nilify_all)
      add :driver_revision, :bigint, null: false, default: 1
      add :host_instance_id, references(:instances, type: :uuid, on_delete: :nilify_all)
      add :worktree_id, references(:worktrees, type: :uuid, on_delete: :nilify_all)
      add :current_contract_rev, :integer, null: false, default: 1
      add :lock_version, :bigint, null: false, default: 1
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:tasks, [:project_id, :number])

    create table(:workrooms, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :project_id, references(:projects, type: :uuid, on_delete: :restrict), null: false
      add :task_id, references(:tasks, type: :uuid, on_delete: :nilify_all)
      add :room_seq, :bigint, null: false, default: 0
      add :redaction_version, :bigint, null: false, default: 0
      add :epoch_id, :bigint, null: false, default: 0
      add :epoch_kind, :string, null: false, default: "human"
      add :agent_hops_remaining, :integer, null: false, default: 3
      add :max_agent_hops, :integer, null: false, default: 3
      add :default_agent_profile, :string
      add :lock_version, :bigint, null: false, default: 1
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:workrooms, [:task_id])

    create table(:room_events, primary_key: false) do
      add :workroom_id, references(:workrooms, type: :uuid, on_delete: :delete_all),
        null: false,
        primary_key: true

      add :seq, :bigint, null: false, primary_key: true
      add :id, :uuid, null: false, default: fragment("uuidv7()")
      add :kind, :string, null: false
      add :thread_id, :uuid
      add :client_msg_id, :string
      add :author_kind, :string, null: false
      add :author_user_id, references(:users, type: :uuid, on_delete: :nilify_all)
      add :author_agent_profile, :string
      add :source_run_id, :uuid
      add :source_turn_id, :text
      add :archive_turn_id, :uuid
      add :archive_session_id, :uuid
      add :archive_incarnation_seq, :integer
      add :archive_turn_seq, :integer
      add :is_quarantined, :boolean, null: false, default: false
      add :payload, :map, null: false, default: fragment("'{}'::jsonb")
      add :occurred_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:room_events, [:id])
    create unique_index(:room_events, [:workroom_id, :author_user_id, :client_msg_id])

    create table(:execution_requests, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :workroom_id, references(:workrooms, type: :uuid, on_delete: :delete_all), null: false
      add :task_id, references(:tasks, type: :uuid, on_delete: :nilify_all)
      add :root_request_id, references(:execution_requests, type: :uuid, on_delete: :nilify_all)
      add :kind, :string, null: false
      add :stage, :string
      add :disposition, :string, null: false
      add :access_mode, :string, null: false
      add :target_agent_profile, :string
      add :cause_event_seq, :bigint, null: false
      add :epoch_id, :bigint, null: false
      add :reconcile_attempt, :integer, null: false, default: 0
      add :current_generation, :bigint, null: false, default: 1
      add :max_physical_attempts, :integer, null: false, default: 2
      add :state, :string, null: false, default: "pending"
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(
             :execution_requests,
             [:workroom_id, :cause_event_seq, :target_agent_profile, :reconcile_attempt],
             name: :execution_requests_cause_key
           )

    create constraint(:execution_requests, :execution_requests_generation_bound,
             check: "current_generation <= max_physical_attempts"
           )

    create constraint(:execution_requests, :execution_requests_disposition_check,
             check: "disposition IN ('wake', 'steer', 'steer_unknown', 'stage')"
           )

    create constraint(:execution_requests, :execution_requests_access_mode_check,
             check: "access_mode IN ('writer', 'readonly')"
           )

    create table(:runs, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")

      add :execution_request_id,
          references(:execution_requests, type: :uuid, on_delete: :delete_all), null: false

      add :instance_id, references(:instances, type: :uuid, on_delete: :restrict), null: false
      add :generation, :bigint, null: false
      add :claim_id, :uuid, null: false
      add :access_mode, :string, null: false

      add :bundle_revision_id,
          references(:harness_bundle_revisions, type: :uuid, on_delete: :nilify_all)

      add :harness_session_id, :string
      add :subject_commit_oid, :string
      add :started_room_seq, :bigint, null: false, default: 0
      add :observed_room_seq, :bigint, null: false, default: 0
      add :workspace_display, :map
      add :state, :string, null: false, default: "claimed"
      add :terminal_transition_id, :string
      add :terminal_body_sha256, :binary
      add :terminal_body, :map
      add :terminal_accepted_at, :timestamptz
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:runs, [:execution_request_id, :generation])

    create constraint(:runs, :runs_access_mode_check,
             check: "access_mode IN ('writer', 'readonly')"
           )

    create unique_index(:runs, [:execution_request_id],
             where: "state IN ('claimed', 'running', 'stopping')",
             name: :runs_one_active_per_request
           )

    create table(:leases, primary_key: false) do
      add :run_id, references(:runs, type: :uuid, on_delete: :delete_all), primary_key: true
      add :claim_id, :uuid, null: false
      add :lease_token_sha256, :binary, null: false
      add :runtime_epoch, :bigint, null: false, default: 0
      add :expires_at, :timestamptz, null: false
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
    end

    create table(:run_commands, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :run_id, references(:runs, type: :uuid, on_delete: :delete_all), null: false
      add :command_seq, :bigint, null: false
      add :kind, :string, null: false
      add :covered_room_seq, :bigint
      add :payload, :map, null: false, default: fragment("'{}'::jsonb")
      add :state, :string, null: false, default: "pending"
      add :applied_in_turn_id, :string
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:run_commands, [:run_id, :command_seq])

    create table(:worktree_claims, primary_key: false) do
      add :instance_id, references(:instances, type: :uuid, on_delete: :delete_all),
        null: false,
        primary_key: true

      add :worktree_id, :uuid,
        null: false,
        primary_key: true

      add :owner_run_id, references(:runs, type: :uuid, on_delete: :nilify_all)
      add :owner_fence, :map
      add :active_switch_id, :uuid
      add :fenced_until_stop_of_run_id, references(:runs, type: :uuid, on_delete: :nilify_all)
      add :lock_version, :bigint, null: false, default: 1
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create table(:gdd_stage_intents, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :task_id, references(:tasks, type: :uuid, on_delete: :delete_all), null: false
      add :mode_generation, :bigint, null: false
      add :stage, :string, null: false
      add :subject_commit_oid, :string, null: false
      add :contract_rev, :integer, null: false
      add :check_policy_sha256, :binary, null: false

      add :bundle_revision_id,
          references(:harness_bundle_revisions, type: :uuid, on_delete: :restrict)

      add :admitted_instance_id, references(:instances, type: :uuid, on_delete: :restrict)
      add :admitted_run_id, references(:runs, type: :uuid, on_delete: :restrict)
      add :action_key, :string, null: false
      add :state, :string, null: false, default: "pending"
      add :remote_receipt, :map
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:gdd_stage_intents, [:action_key])

    create table(:agent_switch_handoffs, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :task_id, references(:tasks, type: :uuid, on_delete: :delete_all), null: false
      add :worktree_id, references(:worktrees, type: :uuid, on_delete: :restrict), null: false
      add :switch_id, :uuid, null: false
      add :from_run_id, references(:runs, type: :uuid, on_delete: :restrict), null: false
      add :from_fence, :map
      add :to_run_id, references(:runs, type: :uuid, on_delete: :nilify_all)
      add :state, :string, null: false, default: "pending"
      add :stop_proof, :map
      add :fidelity, :map
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:agent_switch_handoffs, [:switch_id])

    create table(:collected_sessions, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :instance_id, references(:instances, type: :uuid, on_delete: :restrict), null: false
      add :user_id, references(:users, type: :uuid, on_delete: :restrict), null: false
      add :origin_kind, :string, null: false
      add :project_id, references(:projects, type: :uuid, on_delete: :restrict), null: false
      add :repository_id, references(:repositories, type: :uuid, on_delete: :restrict)
      add :task_id, references(:tasks, type: :uuid, on_delete: :nilify_all)
      add :harness_kind, :string, null: false
      add :harness_version, :string
      add :native_session_id, :string, null: false
      add :current_incarnation_seq, :integer, null: false, default: 1

      add :seeded_from_session_id,
          references(:collected_sessions, type: :uuid, on_delete: :nilify_all)

      add :seeded_from_incarnation_seq, :integer
      add :seeded_up_to_turn_seq, :integer
      add :origin, :string, null: false
      add :git_branch, :string
      add :head_oid, :string
      add :title, :string
      add :summary_sketch, :map
      add :turn_count, :integer, null: false, default: 0
      add :max_committed_turn_seq, :integer, null: false, default: 0
      add :total_input_tokens, :bigint, null: false, default: 0
      add :total_output_tokens, :bigint, null: false, default: 0
      add :cost_microusd, :bigint, null: false, default: 0
      add :is_quarantined, :boolean, null: false, default: false
      add :outcome, :string
      add :started_at, :timestamptz, null: false
      add :last_activity_at, :timestamptz, null: false
    end

    create unique_index(:collected_sessions, [:instance_id, :harness_kind, :native_session_id])

    create table(:collected_turns, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")

      add :session_id, references(:collected_sessions, type: :uuid, on_delete: :delete_all),
        null: false

      add :incarnation_seq, :integer, null: false, default: 1
      add :turn_seq, :integer, null: false
      add :native_entry_id, :text
      add :parent_entry_id, :text
      add :is_imported_seed, :boolean, null: false, default: false
      add :is_quarantined, :boolean, null: false, default: false
      add :payload_expired_at, :timestamptz
      add :dream_committed_at, :timestamptz
      add :role, :string, null: false
      add :model, :string
      add :tool_name, :string
      add :files_touched, {:array, :text}, null: false, default: fragment("'{}'::text[]")
      add :files_touched_text, :text, null: false, default: ""
      add :content_text, :text, null: false
      add :content_sha256, :binary, null: false
      add :structured_payload, :map
      add :occurred_at, :timestamptz, null: false
      add :ingested_at, :timestamptz, null: false, default: fragment("now()")

      add :search_tsv, :tsvector,
        generated:
          "ALWAYS AS (setweight(to_tsvector('simple'::regconfig, left(files_touched_text, 4096)), 'A') || setweight(to_tsvector('english'::regconfig, coalesce(left(tool_name, 256), '')), 'B') || setweight(to_tsvector('english'::regconfig, left(content_text, 32768)), 'C')) STORED"
    end

    create unique_index(:collected_turns, [:session_id, :incarnation_seq, :turn_seq])
    create unique_index(:collected_turns, [:id, :session_id, :incarnation_seq, :turn_seq])

    create index(:collected_turns, [:search_tsv],
             using: "GIN",
             where: "NOT is_quarantined AND NOT is_imported_seed",
             name: :collected_turns_search_tsv_gin
           )

    create index(:collected_turns, [:files_touched],
             using: "GIN",
             where: "NOT is_quarantined",
             name: :collected_turns_files_gin
           )

    create table(:run_session_segments, primary_key: false) do
      add :run_id, references(:runs, type: :uuid, on_delete: :delete_all),
        null: false,
        primary_key: true

      add :session_id, references(:collected_sessions, type: :uuid, on_delete: :delete_all),
        null: false,
        primary_key: true

      add :incarnation_seq, :integer, null: false, primary_key: true
      add :from_turn_seq, :integer, null: false
      add :to_turn_seq, :integer, null: false
    end

    create table(:memory_notes, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :project_id, references(:projects, type: :uuid, on_delete: :delete_all), null: false
      add :slug, :string, null: false
      add :category, :string, null: false
      add :state, :string, null: false, default: "active"
      add :current_revision_id, :uuid
      add :superseded_by_note_id, references(:memory_notes, type: :uuid, on_delete: :nilify_all)
      add :pinned_by_user_id, references(:users, type: :uuid, on_delete: :nilify_all)
      add :lock_version, :bigint, null: false, default: 1
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:memory_notes, [:project_id, :slug])

    create table(:dream_batch_claims, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :project_id, references(:projects, type: :uuid, on_delete: :delete_all), null: false
      add :claim_owner, :string, null: false
      add :claim_attempt_id, :uuid, null: false, default: fragment("uuidv7()")
      add :lease_expires_at, :timestamptz, null: false
      add :retry_count, :integer, null: false, default: 0
      add :state, :string, null: false, default: "claimed"
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:dream_batch_claims, [:project_id],
             where: "state = 'claimed'",
             name: :dream_batch_one_active_per_project
           )

    create table(:dream_claim_attempts, primary_key: false) do
      add :claim_attempt_id, :uuid, primary_key: true, default: fragment("uuidv7()")

      add :dream_batch_id, references(:dream_batch_claims, type: :uuid, on_delete: :delete_all),
        null: false

      add :claim_owner, :string, null: false
      add :reserved_budget_microusd, :bigint, null: false
      add :actual_spend_microusd, :bigint, null: false, default: 0
      add :input_bytes, :integer, null: false, default: 0
      add :started_at, :timestamptz, null: false, default: fragment("now()")
      add :finished_at, :timestamptz
    end

    create table(:dream_attempt_inputs, primary_key: false) do
      add :claim_attempt_id,
          references(:dream_claim_attempts,
            type: :uuid,
            column: :claim_attempt_id,
            on_delete: :delete_all
          ),
          null: false,
          primary_key: true

      add :turn_id, references(:collected_turns, type: :uuid, on_delete: :restrict),
        null: false,
        primary_key: true

      add :session_id, references(:collected_sessions, type: :uuid, on_delete: :delete_all),
        null: false

      add :input_kind, :string, null: false
    end

    create table(:memory_revisions, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :note_id, references(:memory_notes, type: :uuid, on_delete: :delete_all), null: false
      add :project_id, references(:projects, type: :uuid, on_delete: :delete_all), null: false
      add :revision, :integer, null: false
      add :title, :text, null: false
      add :summary_line, :text, null: false
      add :body_markdown, :text, null: false
      add :authored_by_kind, :string, null: false
      add :authored_by_user_id, references(:users, type: :uuid, on_delete: :nilify_all)
      add :human_verified, :boolean, null: false, default: false
      add :is_quarantined, :boolean, null: false, default: false
      add :dream_batch_id, references(:dream_batch_claims, type: :uuid, on_delete: :nilify_all)

      add :claim_attempt_id,
          references(:dream_claim_attempts,
            type: :uuid,
            column: :claim_attempt_id,
            on_delete: :nilify_all
          )

      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:memory_revisions, [:note_id, :revision])

    execute """
    ALTER TABLE memory_notes
      ADD CONSTRAINT memory_notes_current_revision_id_fkey
      FOREIGN KEY (current_revision_id) REFERENCES memory_revisions (id) ON DELETE SET NULL
    """

    create table(:memory_revision_inputs, primary_key: false) do
      add :revision_id, references(:memory_revisions, type: :uuid, on_delete: :delete_all),
        null: false,
        primary_key: true

      add :turn_id, references(:collected_turns, type: :uuid, on_delete: :restrict),
        null: false,
        primary_key: true
    end

    create index(:memory_revision_inputs, [:turn_id])

    create table(:memory_citations, primary_key: false) do
      add :revision_id, references(:memory_revisions, type: :uuid, on_delete: :delete_all),
        null: false,
        primary_key: true

      add :turn_id, references(:collected_turns, type: :uuid, on_delete: :restrict),
        null: false,
        primary_key: true

      add :session_id, :uuid, null: false
      add :incarnation_seq, :integer, null: false
      add :turn_seq, :integer, null: false
      add :is_quarantined, :boolean, null: false, default: false
      add :excerpt, :text, null: false
    end

    execute """
    ALTER TABLE memory_citations
      ADD CONSTRAINT memory_citations_turn_coordinates_fkey
      FOREIGN KEY (turn_id, session_id, incarnation_seq, turn_seq)
      REFERENCES collected_turns (id, session_id, incarnation_seq, turn_seq)
      ON DELETE RESTRICT
    """

    execute """
    ALTER TABLE worktree_claims
      ADD CONSTRAINT worktree_claims_worktree_coordinates_fkey
      FOREIGN KEY (instance_id, worktree_id)
      REFERENCES worktrees (instance_id, id)
      ON DELETE CASCADE
    """

    execute """
    ALTER TABLE room_events
      ADD CONSTRAINT room_events_archive_turn_fkey
      FOREIGN KEY (archive_turn_id, archive_session_id, archive_incarnation_seq, archive_turn_seq)
      REFERENCES collected_turns (id, session_id, incarnation_seq, turn_seq)
      MATCH FULL
      ON DELETE SET NULL
    """

    execute """
    ALTER TABLE room_events
      ADD CONSTRAINT room_events_source_run_id_fkey
      FOREIGN KEY (source_run_id) REFERENCES runs (id) ON DELETE SET NULL
    """

    create table(:webhook_deliveries, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :provider, :string, null: false
      add :subscription_id, :string, null: false
      add :delivery_id, :string, null: false
      add :event, :string
      add :payload_sha256, :binary, null: false
      add :status, :string, null: false, default: "received"
      add :received_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:webhook_deliveries, [:provider, :subscription_id, :delivery_id])

    create constraint(:instances, :instances_kind_check,
             check: "instance_kind IN ('member', 'automation')"
           )

    create constraint(:tasks, :tasks_execution_mode_check,
             check: "execution_mode IN ('interactive', 'gdd', 'trigger')"
           )

    create constraint(:workrooms, :workrooms_epoch_kind_check,
             check: "epoch_kind IN ('human', 'automation')"
           )

    create constraint(:room_events, :room_events_author_kind_check,
             check: "author_kind IN ('user', 'agent', 'system')"
           )

    create constraint(:execution_requests, :execution_requests_kind_check,
             check:
               "kind IN ('chat_turn', 'readonly_review', 'reconcile_draft', 'gdd_stage', 'gate_check', 'external_effect')"
           )

    create constraint(:execution_requests, :execution_requests_stage_check,
             check:
               "stage IS NULL OR stage IN ('implement', 'simplify', 'review', 'gates', 'publish')"
           )

    create constraint(:run_commands, :run_commands_kind_check,
             check: "kind IN ('steer', 'abort', 'approve_tool')"
           )

    create constraint(:run_commands, :run_commands_state_check,
             check: "state IN ('pending', 'dispatched', 'applied', 'rejected', 'expired')"
           )

    create constraint(:gdd_stage_intents, :gdd_stage_intents_state_check,
             check:
               "state IN ('pending', 'dispatch_admitted', 'running', 'succeeded', 'already_issued', 'potentially_issued', 'aborted_before_send', 'failed', 'unknown_needs_readback', 'superseded')"
           )

    create constraint(:gdd_stage_intents, :gdd_stage_intents_admitted_run_check,
             check:
               "state NOT IN ('dispatch_admitted', 'running') OR (admitted_instance_id IS NOT NULL AND admitted_run_id IS NOT NULL)"
           )

    create constraint(:agent_switch_handoffs, :agent_switch_handoffs_state_check,
             check: "state IN ('pending', 'stop_proven', 'completed', 'aborted', 'superseded')"
           )

    create constraint(:collected_turns, :collected_turns_positive_coords_check,
             check: "incarnation_seq > 0 AND turn_seq > 0"
           )

    create constraint(:room_events, :room_events_positive_archive_coords_check,
             check:
               "(archive_incarnation_seq IS NULL OR archive_incarnation_seq > 0) AND (archive_turn_seq IS NULL OR archive_turn_seq > 0)"
           )

    create constraint(:collected_sessions, :collected_sessions_origin_kind_check,
             check: "origin_kind IN ('human', 'automation')"
           )

    create constraint(:collected_sessions, :collected_sessions_origin_check,
             check: "origin IN ('symmetry_run', 'local_adhoc')"
           )

    create constraint(:collected_sessions, :collected_sessions_outcome_check,
             check:
               "outcome IS NULL OR outcome IN ('active', 'succeeded', 'failed', 'aborted', 'unknown')"
           )

    create constraint(:collected_turns, :collected_turns_role_check,
             check: "role IN ('user', 'assistant', 'tool_call', 'tool_result', 'compaction')"
           )

    create constraint(:memory_notes, :memory_notes_category_check,
             check:
               "category IN ('architecture_decision', 'repo_gotcha', 'verification_recipe', 'team_workflow', 'domain_glossary')"
           )

    create constraint(:memory_notes, :memory_notes_state_check,
             check: "state IN ('active', 'proposed_conflict', 'superseded', 'archived')"
           )

    create constraint(:dream_batch_claims, :dream_batch_claims_retry_check,
             check: "retry_count <= 2"
           )

    create constraint(:dream_batch_claims, :dream_batch_claims_state_check,
             check: "state IN ('claimed', 'succeeded', 'failed', 'abandoned')"
           )

    create constraint(:dream_attempt_inputs, :dream_attempt_inputs_kind_check,
             check: "input_kind IN ('gathered', 'orient_transitive')"
           )

    create constraint(:memory_revisions, :memory_revisions_title_check,
             check: "char_length(title) <= 120"
           )

    create constraint(:memory_revisions, :memory_revisions_summary_check,
             check: "char_length(summary_line) <= 200"
           )

    create constraint(:memory_revisions, :memory_revisions_body_check,
             check: "octet_length(body_markdown) <= 8192"
           )

    create constraint(:memory_revisions, :memory_revisions_authored_check,
             check: "authored_by_kind IN ('dream_worker', 'human')"
           )

    create constraint(:memory_citations, :memory_citations_excerpt_check,
             check: "char_length(excerpt) <= 400"
           )

    create constraint(:webhook_deliveries, :webhook_deliveries_provider_check,
             check: "provider IN ('github', 'azure_devops')"
           )

    Oban.Migration.up()
  end

  def down do
    Oban.Migration.down()

    drop table(:webhook_deliveries)
    drop table(:memory_citations)
    drop table(:memory_revision_inputs)
    drop table(:room_events)

    execute "ALTER TABLE memory_notes DROP CONSTRAINT memory_notes_current_revision_id_fkey"

    drop table(:memory_revisions)
    drop table(:memory_notes)
    drop table(:dream_attempt_inputs)
    drop table(:dream_claim_attempts)
    drop table(:dream_batch_claims)
    drop table(:run_session_segments)
    drop table(:collected_turns)
    drop table(:collected_sessions)
    drop table(:agent_switch_handoffs)
    drop table(:gdd_stage_intents)
    drop table(:worktree_claims)
    drop table(:run_commands)
    drop table(:leases)
    drop table(:runs)
    drop table(:execution_requests)
    drop table(:workrooms)
    drop table(:tasks)
    drop table(:worktrees)
    drop table(:harness_bundle_revisions)
    drop table(:team_credentials)
    drop table(:recall_tokens)
    drop table(:instances)
    drop table(:repositories)
    drop table(:projects)
    drop table(:user_sessions)
    drop table(:auth_login_transactions)
    drop table(:users)
    drop table(:teams)
  end
end
