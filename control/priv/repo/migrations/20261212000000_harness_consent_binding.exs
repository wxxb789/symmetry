defmodule SymmetryControl.Repo.Migrations.HarnessConsentBinding do
  use Ecto.Migration

  def up do
    alter table(:harness_merge_proposals) do
      add :managed_patch, :text, null: false, default: ""
      add :preview_sha256, :string, null: false, default: ""
      add :apply_admitted_preview_sha256, :string
      add :apply_attempt_id, :string
      add :applied_at, :timestamptz
    end

    create index(:harness_merge_proposals, [:team_id, :instance_id, :proposal_id],
             name: :harness_merge_proposals_team_instance_proposal
           )
  end

  def down do
    drop_if_exists index(:harness_merge_proposals, [:team_id, :instance_id, :proposal_id],
                     name: :harness_merge_proposals_team_instance_proposal
                   )

    alter table(:harness_merge_proposals) do
      remove :applied_at
      remove :apply_attempt_id
      remove :apply_admitted_preview_sha256
      remove :preview_sha256
      remove :managed_patch
    end
  end
end
