defmodule SymmetryControl.Repo.Migrations.DropCutoverDrainState do
  @moduledoc """
  Goal 0043: retire the one-time legacy-fleet cutover bridge schema.

  The bridge had no deployed predecessor (fresh install); drop its drain
  singleton and the inventory-only worktree registration version indicator.
  """

  use Ecto.Migration

  def up do
    execute("DROP TABLE IF EXISTS cutover_drain_state")

    alter table(:worktrees) do
      remove :registration_version
    end
  end

  def down do
    raise "Goal 0043 retired the cutover bridge drain state; restore from backup instead of rolling back"
  end
end
