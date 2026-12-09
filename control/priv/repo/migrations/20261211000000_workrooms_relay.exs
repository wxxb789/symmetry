defmodule SymmetryControl.Repo.Migrations.WorkroomsRelay do
  use Ecto.Migration

  def up do
    alter table(:runs) do
      add :epoch_id, :bigint, null: false, default: 0
      add :active_turn_id, :text
      add :active_turn_steer_mode, :string
      add :last_turn_id, :text
    end

    alter table(:agent_switch_handoffs) do
      add :to_agent_profile, :text
      add :source_session_id, :text
      add :source_end_offset, :bigint
      add :room_seq_cut, :bigint
      add :seeded_target_session_id, :text
    end

    alter table(:worktree_claims) do
      add :last_stop_proof, :map
    end

    create table(:task_contract_revisions, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :task_id, references(:tasks, type: :uuid, on_delete: :delete_all), null: false
      add :revision, :integer, null: false
      add :body, :text, null: false
      add :authored_by_user_id, references(:users, type: :uuid, on_delete: :nilify_all)
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:task_contract_revisions, [:task_id, :revision])

    create table(:task_plan_items, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :task_id, references(:tasks, type: :uuid, on_delete: :delete_all), null: false
      add :item_key, :text, null: false
      add :title, :text, null: false
      add :state, :string, null: false, default: "pending"
      add :ordinal, :integer, null: false, default: 0
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:task_plan_items, [:task_id, :item_key])

    create table(:threads, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :workroom_id, references(:workrooms, type: :uuid, on_delete: :delete_all), null: false
      add :root_event_seq, :bigint, null: false
      add :title, :text
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:threads, [:workroom_id, :root_event_seq])

    create table(:thread_subscriptions, primary_key: false) do
      add :thread_id, references(:threads, type: :uuid, on_delete: :delete_all), primary_key: true
      add :user_id, references(:users, type: :uuid, on_delete: :delete_all), primary_key: true
      add :notified_at, :timestamptz
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
    end

    create table(:held_drafts, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :workroom_id, references(:workrooms, type: :uuid, on_delete: :delete_all), null: false
      add :run_id, references(:runs, type: :uuid, on_delete: :delete_all), null: false
      add :turn_id, :text, null: false
      add :source_room_seq, :bigint, null: false
      add :event_seq, :bigint, null: false
      add :root_request_id, :uuid
      add :reconcile_attempt, :integer, null: false, default: 0
      add :state, :string, null: false, default: "reconciling"
      add :missed_events, :map, null: false, default: fragment("'[]'::jsonb")
      add :workspace_display, :map
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:held_drafts, [:run_id, :turn_id])

    create table(:approval_requests, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :workroom_id, references(:workrooms, type: :uuid, on_delete: :delete_all), null: false
      add :run_id, references(:runs, type: :uuid, on_delete: :delete_all), null: false
      add :turn_id, :text, null: false
      add :status, :string, null: false, default: "pending"
      add :payload, :map, null: false, default: fragment("'{}'::jsonb")
      add :requested_at, :timestamptz, null: false, default: fragment("now()")
      add :resolved_at, :timestamptz
      add :resolved_by_user_id, references(:users, type: :uuid, on_delete: :nilify_all)
    end

    create index(:approval_requests, [:workroom_id, :status])
    create index(:approval_requests, [:run_id, :status])

    create unique_index(:approval_requests, [:run_id, :turn_id],
             where: "status = 'pending'",
             name: :approval_requests_one_pending_per_turn
           )

    create index(:execution_requests, [:workroom_id, :target_agent_profile, :state])
    create index(:runs, [:execution_request_id, :state])
    create index(:room_events, [:workroom_id, :occurred_at])

    create constraint(:workrooms, :workrooms_hop_bound_check,
             check: "max_agent_hops BETWEEN 0 AND 8 AND agent_hops_remaining >= 0"
           )

    create constraint(:runs, :runs_active_turn_steer_mode_check,
             check:
               "active_turn_steer_mode IS NULL OR active_turn_steer_mode IN ('native_mid_turn', 'next_turn', 'unsupported')"
           )

    create constraint(:held_drafts, :held_drafts_state_check,
             check: "state IN ('reconciling', 'held_for_human', 'resolved')"
           )

    create constraint(:held_drafts, :held_drafts_attempt_bound_check,
             check: "reconcile_attempt BETWEEN 0 AND 2"
           )

    create constraint(:approval_requests, :approval_requests_status_check,
             check: "status IN ('pending', 'approved', 'rejected', 'expired')"
           )

    create constraint(:task_plan_items, :task_plan_items_state_check,
             check: "state IN ('pending', 'in_progress', 'done', 'blocked')"
           )

    create constraint(:agent_switch_handoffs, :agent_switch_handoffs_profile_check,
             check: "to_agent_profile IS NULL OR char_length(to_agent_profile) BETWEEN 1 AND 128"
           )
  end

  def down do
    execute "ALTER TABLE workrooms DROP CONSTRAINT workrooms_hop_bound_check"
    drop index(:room_events, [:workroom_id, :occurred_at])
    drop index(:runs, [:execution_request_id, :state])
    drop index(:execution_requests, [:workroom_id, :target_agent_profile, :state])

    alter table(:agent_switch_handoffs) do
      remove :to_agent_profile
      remove :source_session_id
      remove :source_end_offset
      remove :room_seq_cut
      remove :seeded_target_session_id
    end

    alter table(:worktree_claims) do
      remove :last_stop_proof
    end

    alter table(:runs) do
      remove :epoch_id
      remove :active_turn_id
      remove :active_turn_steer_mode
      remove :last_turn_id
    end

    drop table(:approval_requests)
    drop table(:held_drafts)
    drop table(:thread_subscriptions)
    drop table(:threads)
    drop table(:task_plan_items)
    drop table(:task_contract_revisions)
  end
end
