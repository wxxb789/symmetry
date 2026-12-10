defmodule SymmetryControl.Repo.Migrations.GddAutomation do
  use Ecto.Migration

  def up do
    alter table(:tasks) do
      add :pausing_until_stop_of_run_id, references(:runs, type: :uuid, on_delete: :nilify_all)
      add :check_policy_sha256, :binary
      add :gdd_base_branch, :string

      add :active_bundle_revision_id,
          references(:harness_bundle_revisions, type: :uuid, on_delete: :nilify_all)
    end

    alter table(:instances) do
      add :dedicated_poster, :boolean, null: false, default: false
      add :poster_provider, :string
      add :poster_actor, :string
      add :last_heartbeat_at, :timestamptz
      add :isolated_vcs_custody_verified, :boolean, null: false, default: false
      add :isolated_vcs_provider, :string
      add :isolated_vcs_principal, :string
      add :isolated_vcs_credential_fingerprint, :string
    end

    create constraint(:instances, :instances_poster_provider_check,
             check: "poster_provider IS NULL OR poster_provider IN ('github', 'azure_devops')"
           )

    create constraint(:instances, :instances_isolated_vcs_provider_check,
             check:
               "isolated_vcs_provider IS NULL OR isolated_vcs_provider IN ('github', 'azure_devops')"
           )

    alter table(:gdd_stage_intents) do
      add :destination, :map
    end

    create table(:gdd_human_confirmation_grants, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :task_id, references(:tasks, type: :uuid, on_delete: :delete_all), null: false
      add :action_key, :string, null: false
      add :provider, :string, null: false
      add :destination_repo, :string, null: false
      add :target_branch, :string, null: false
      add :granted_by_user_id, references(:users, type: :uuid, on_delete: :restrict), null: false
      add :granted_by_actor, :string, null: false
      add :consumed_at, :timestamptz
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:gdd_human_confirmation_grants, [:task_id, :action_key])

    create constraint(:gdd_human_confirmation_grants, :gdd_human_grants_provider_check,
             check: "provider IN ('github', 'azure_devops')"
           )

    create index(:gdd_stage_intents, [:task_id, :mode_generation],
             name: :gdd_stage_intents_task_generation_index
           )

    create unique_index(
             :gdd_stage_intents,
             [
               :task_id,
               :mode_generation,
               :stage,
               :contract_rev,
               :check_policy_sha256,
               :subject_commit_oid
             ],
             where: "bundle_revision_id IS NULL",
             name: :gdd_stage_intents_tuple_null_bundle_uniq
           )

    create unique_index(
             :gdd_stage_intents,
             [
               :task_id,
               :mode_generation,
               :stage,
               :contract_rev,
               :check_policy_sha256,
               :bundle_revision_id,
               :subject_commit_oid
             ],
             where: "bundle_revision_id IS NOT NULL",
             name: :gdd_stage_intents_tuple_with_bundle_uniq
           )

    create table(:automation_triggers, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")

      add :repository_id, references(:repositories, type: :uuid, on_delete: :delete_all),
        null: false

      add :provider, :string, null: false
      add :subscription_id, :string, null: false
      add :organization, :string
      add :project_name, :string
      add :secret_ciphertext, :binary, null: false
      add :secret_sha256, :binary, null: false
      add :trigger_policy_rev, :integer, null: false, default: 1
      add :enabled, :boolean, null: false, default: true
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:automation_triggers, [:provider, :subscription_id])

    create constraint(:automation_triggers, :automation_triggers_provider_check,
             check: "provider IN ('github', 'azure_devops')"
           )

    create constraint(:automation_triggers, :automation_triggers_policy_rev_check,
             check: "trigger_policy_rev >= 1"
           )

    create table(:pr_review_requests, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")

      add :repository_id, references(:repositories, type: :uuid, on_delete: :delete_all),
        null: false

      add :trigger_id, references(:automation_triggers, type: :uuid, on_delete: :restrict)
      add :task_id, references(:tasks, type: :uuid, on_delete: :nilify_all)

      add :provider, :string, null: false
      add :pr_number, :bigint, null: false
      add :base_oid, :string
      add :head_oid, :string
      add :source_ref_name, :string
      add :target_ref_name, :string
      add :is_draft, :boolean, null: false, default: false
      add :trigger_policy_rev, :integer, null: false, default: 1
      add :semantic_key, :string, null: false
      add :action_key, :string, null: false
      add :mode_generation, :bigint, null: false, default: 1

      add :assigned_poster_instance_id,
          references(:instances, type: :uuid, on_delete: :nilify_all)

      add :admitted_instance_id, references(:instances, type: :uuid, on_delete: :nilify_all)
      add :admitted_poster_actor, :string
      add :state, :string, null: false, default: "pending"
      add :runner_profile, :string
      add :packet, :map
      add :packet_sha256, :binary
      add :review_body, :text
      add :reviewed_head_oid, :string
      add :reviewed_iteration_id, :bigint
      add :review_attempts, :integer, null: false, default: 0
      add :attempt_nonce, :string
      add :dispatched_at, :timestamptz
      add :defer_until, :timestamptz
      add :review_receipt, :map
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:pr_review_requests, [:semantic_key])
    create unique_index(:pr_review_requests, [:action_key])
    create index(:pr_review_requests, [:state, :inserted_at])

    create constraint(:pr_review_requests, :pr_review_requests_state_check,
             check:
               "state IN ('unbound', 'pending', 'review_dispatched', 'awaiting_poster', 'dispatch_admitted', " <>
                 "'succeeded', 'already_issued', 'potentially_issued', 'aborted_before_send', " <>
                 "'failed', 'unknown_needs_readback', 'superseded', 'waiting_for_human_runner')"
           )

    create constraint(:pr_review_requests, :pr_review_requests_oid_check,
             check:
               "(state IN ('unbound', 'waiting_for_human_runner') AND base_oid IS NULL AND head_oid IS NULL) OR " <>
                 "(base_oid ~ '^([0-9a-f]{40}|[0-9a-f]{64})$' AND head_oid ~ '^([0-9a-f]{40}|[0-9a-f]{64})$')"
           )
  end

  def down do
    drop table(:pr_review_requests)
    drop table(:automation_triggers)
    drop table(:gdd_human_confirmation_grants)

    alter table(:gdd_stage_intents) do
      remove :destination
    end

    drop constraint(:instances, :instances_poster_provider_check)
    drop constraint(:instances, :instances_isolated_vcs_provider_check)

    alter table(:instances) do
      remove :isolated_vcs_credential_fingerprint
      remove :isolated_vcs_principal
      remove :isolated_vcs_provider
      remove :isolated_vcs_custody_verified
      remove :last_heartbeat_at
      remove :poster_actor
      remove :poster_provider
      remove :dedicated_poster
    end

    drop index(
           :gdd_stage_intents,
           [
             :task_id,
             :mode_generation,
             :stage,
             :contract_rev,
             :check_policy_sha256,
             :bundle_revision_id,
             :subject_commit_oid
           ],
           name: :gdd_stage_intents_tuple_with_bundle_uniq
         )

    drop index(
           :gdd_stage_intents,
           [
             :task_id,
             :mode_generation,
             :stage,
             :contract_rev,
             :check_policy_sha256,
             :subject_commit_oid
           ],
           name: :gdd_stage_intents_tuple_null_bundle_uniq
         )

    drop index(:gdd_stage_intents, [:task_id, :mode_generation],
           name: :gdd_stage_intents_task_generation_index
         )

    alter table(:tasks) do
      remove :active_bundle_revision_id
      remove :check_policy_sha256
      remove :gdd_base_branch
      remove :pausing_until_stop_of_run_id
    end
  end
end
