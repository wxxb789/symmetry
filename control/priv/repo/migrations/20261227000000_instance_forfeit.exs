defmodule SymmetryControl.Repo.Migrations.InstanceForfeit do
  use Ecto.Migration

  def up do
    alter table(:instances) do
      add :revoke_epoch, :bigint, null: false, default: 0
    end

    create constraint(:instances, :instances_revoke_epoch_check, check: "revoke_epoch >= 0")

    create table(:run_admin_stops, primary_key: false) do
      add :run_id, references(:runs, type: :uuid, on_delete: :restrict), primary_key: true
      add :instance_id, references(:instances, type: :uuid, on_delete: :restrict), null: false
      add :revoke_epoch, :bigint, null: false
      add :worktree_id, :uuid
      add :recorded_at, :timestamptz, null: false
    end

    create constraint(:run_admin_stops, :run_admin_stops_revoke_epoch_check,
             check: "revoke_epoch >= 0"
           )

    create table(:instance_forfeits, primary_key: false) do
      add :instance_id, references(:instances, type: :uuid, on_delete: :restrict),
        primary_key: true

      add :revoke_epoch, :bigint, primary_key: true
      add :authority_user_id, references(:users, type: :uuid, on_delete: :restrict), null: false
      add :declared_lost, :boolean, null: false, default: false
      add :forfeited_runs, :integer, null: false
      add :administrative_stops, :integer, null: false
      add :preserved_terminals, :integer, null: false
      add :recorded_at, :timestamptz, null: false
      add :settled_at, :timestamptz
    end

    create constraint(:instance_forfeits, :instance_forfeits_revoke_epoch_check,
             check: "revoke_epoch >= 0"
           )

    drop constraint(:runs, :runs_state_check)

    create constraint(:runs, :runs_state_check,
             check:
               "state IN ('claimed', 'running', 'stopping', 'succeeded', 'failed', 'stopped', 'forfeited')"
           )
  end

  def down do
    drop constraint(:runs, :runs_state_check)

    create constraint(:runs, :runs_state_check,
             check:
               "state IN ('claimed', 'running', 'stopping', 'succeeded', 'failed', 'stopped')"
           )

    drop table(:instance_forfeits)
    drop table(:run_admin_stops)
    drop constraint(:instances, :instances_revoke_epoch_check)

    alter table(:instances) do
      remove :revoke_epoch
    end
  end
end
