defmodule SymmetryControl.Repo.Migrations.HarnessWorktreeSync do
  use Ecto.Migration

  def up do
    alter table(:worktrees) do
      add :local_worktree_id, :string
      add :read_only, :map, null: false, default: fragment("'{}'::jsonb")
      add :reported_at, :timestamptz
    end

    create unique_index(:worktrees, [:instance_id, :local_worktree_id],
             where: "local_worktree_id IS NOT NULL",
             name: :worktrees_instance_local_identity
           )

    alter table(:harness_bundle_revisions) do
      add :manifest_sha256, :string
      add :origin, :string, null: false, default: "git"
      add :note, :text
      add :executable_change, :boolean, null: false, default: false
    end

    create unique_index(:harness_bundle_revisions, [:team_id, :manifest_sha256],
             where: "manifest_sha256 IS NOT NULL",
             name: :harness_bundle_revisions_team_manifest
           )

    create table(:harness_artifact_approvals, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :team_id, references(:teams, type: :uuid, on_delete: :delete_all), null: false
      add :artifact_id, :string, null: false
      add :content_sha256, :string, null: false
      add :approved_by_user_id, references(:users, type: :uuid, on_delete: :restrict), null: false
      add :approved_at, :timestamptz, null: false, default: fragment("now()")
      add :revoked_at, :timestamptz
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:harness_artifact_approvals, [:team_id, :artifact_id, :content_sha256])

    create table(:harness_merge_proposals, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :team_id, references(:teams, type: :uuid, on_delete: :delete_all), null: false
      add :instance_id, references(:instances, type: :uuid, on_delete: :delete_all), null: false
      add :proposal_id, :string, null: false
      add :artifact_id, :string, null: false
      add :target_path, :text, null: false
      add :bundle_revision_id, :uuid
      add :manifest_sha256, :string, null: false
      add :content_sha256, :string, null: false
      add :base_content_sha256, :string, null: false, default: ""
      add :unified_diff, :text, null: false
      add :managed_keys, {:array, :string}, null: false, default: []
      add :state, :string, null: false, default: "pending"
      add :consented_by_user_id, references(:users, type: :uuid, on_delete: :restrict)
      add :consented_at, :timestamptz
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:harness_merge_proposals, [:instance_id, :proposal_id])
    create index(:harness_merge_proposals, [:team_id, :state])

    create constraint(:harness_merge_proposals, :harness_merge_proposals_state,
             check: "state IN ('pending', 'consented', 'applied', 'superseded')"
           )

    create table(:instance_harness_status, primary_key: false) do
      add :instance_id, references(:instances, type: :uuid, on_delete: :delete_all),
        primary_key: true

      add :bundle_revision_id, :uuid
      add :manifest_sha256, :string
      add :drift, :map, null: false, default: fragment("'{}'::jsonb")
      add :provenance, :map, null: false, default: fragment("'{\"entries\":[]}'::jsonb")
      add :harnesses, :map, null: false, default: fragment("'{\"reports\":[]}'::jsonb")
      add :generated_at, :timestamptz
      add :reported_at, :timestamptz, null: false, default: fragment("now()")
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end
  end

  def down do
    drop table(:instance_harness_status)
    drop table(:harness_merge_proposals)
    drop table(:harness_artifact_approvals)

    drop_if_exists index(:harness_bundle_revisions, [:team_id, :manifest_sha256],
                     name: :harness_bundle_revisions_team_manifest
                   )

    alter table(:harness_bundle_revisions) do
      remove :executable_change
      remove :note
      remove :origin
      remove :manifest_sha256
    end

    drop_if_exists index(:worktrees, [:instance_id, :local_worktree_id],
                     name: :worktrees_instance_local_identity
                   )

    alter table(:worktrees) do
      remove :reported_at
      remove :read_only
      remove :local_worktree_id
    end
  end
end
