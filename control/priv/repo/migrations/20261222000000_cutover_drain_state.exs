defmodule SymmetryControl.Repo.Migrations.CutoverDrainState do
  @moduledoc """
  Goal 0035a: durable singleton cutover drain state in PostgreSQL 18.

  One row (`id = 1`) owns the active drain epoch so every Control replica and
  restart observes the same authority. Mutations lock only this row (`FOR UPDATE`);
  new-work transactions verify it (`FOR SHARE`) inside their own transaction.
  """

  use Ecto.Migration

  def up do
    create table(:cutover_drain_state, primary_key: false) do
      add :id, :integer, primary_key: true, default: 1
      add :state, :string, null: false, default: "inactive"
      add :drain_id, :uuid
      add :drain_epoch, :bigint, null: false, default: 0
      add :state_version, :bigint, null: false, default: 0
      add :reason, :text
      add :entered_by_user_id, :uuid
      add :entered_at, :timestamptz
      add :exited_by_user_id, :uuid
      add :exited_at, :timestamptz
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create constraint(:cutover_drain_state, :cutover_drain_state_singleton_check,
             check: "id = 1"
           )

    create constraint(:cutover_drain_state, :cutover_drain_state_state_check,
             check: "state IN ('inactive', 'draining')"
           )

    create constraint(:cutover_drain_state, :cutover_drain_state_draining_fields_check,
             check:
               "state = 'inactive' OR (drain_id IS NOT NULL AND entered_by_user_id IS NOT NULL AND entered_at IS NOT NULL)"
           )

    create constraint(:cutover_drain_state, :cutover_drain_state_monotonic_check,
             check: "drain_epoch >= 0 AND state_version >= 0"
           )

    create unique_index(:cutover_drain_state, [:drain_id],
             where: "drain_id IS NOT NULL",
             name: :cutover_drain_state_drain_id_uniq
           )

    execute("""
    INSERT INTO cutover_drain_state (id, state, drain_epoch, state_version)
    VALUES (1, 'inactive', 0, 0)
    ON CONFLICT (id) DO NOTHING
    """)

    alter table(:worktrees) do
      add :registration_version, :bigint, null: false, default: 1
    end
  end

  def down do
    alter table(:worktrees) do
      remove :registration_version
    end

    drop table(:cutover_drain_state)
  end
end
