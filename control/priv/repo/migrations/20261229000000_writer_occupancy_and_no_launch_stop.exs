defmodule SymmetryControl.Repo.Migrations.WriterOccupancyAndNoLaunchStop do
  use Ecto.Migration

  def up do
    create unique_index(:runs, [:claim_id], name: :runs_claim_id_index)

    alter table(:runs) do
      add :admit_request_sha256, :binary
      add :admission_seed_payload, :map
      add :admission_canonical_seed_json, :text
      add :admission_local_worktree_id, :text
      add :admission_worktree_id, :uuid
    end

    create table(:run_no_launch_stops, primary_key: false) do
      add :run_id, references(:runs, type: :uuid, on_delete: :restrict), primary_key: true
      add :claim_id, :uuid, null: false
      add :instance_id, references(:instances, type: :uuid, on_delete: :restrict), null: false
      add :worktree_id, references(:worktrees, type: :uuid, on_delete: :restrict), null: false
      add :local_worktree_id, :text, null: false
      add :ack_lock_version, :bigint, null: false
      add :recorded_at, :timestamptz, null: false
    end

    create unique_index(:run_no_launch_stops, [:claim_id])

    create constraint(:run_no_launch_stops, :run_no_launch_stops_ack_version_check,
             check: "ack_lock_version >= 1"
           )
  end

  def down do
    drop constraint(:run_no_launch_stops, :run_no_launch_stops_ack_version_check)
    drop table(:run_no_launch_stops)

    alter table(:runs) do
      remove :admission_worktree_id
      remove :admission_local_worktree_id
      remove :admission_canonical_seed_json
      remove :admission_seed_payload
      remove :admit_request_sha256
    end

    drop index(:runs, [:claim_id], name: :runs_claim_id_index)
  end
end
