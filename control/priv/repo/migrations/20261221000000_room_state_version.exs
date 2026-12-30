defmodule SymmetryControl.Repo.Migrations.RoomStateVersion do
  @moduledoc """
  Goal 0032: replace the read-path advisory lock and projection sequence with a
  write-incremented per-room projection version.
  """

  use Ecto.Migration

  def up do
    execute(
      "ALTER TABLE workrooms ADD COLUMN IF NOT EXISTS state_version bigint NOT NULL DEFAULT 0"
    )

    execute("ALTER TABLE runs ADD COLUMN IF NOT EXISTS start_turn_receipt jsonb")
    execute("ALTER TABLE worktrees ADD COLUMN IF NOT EXISTS diff_projection jsonb")
    execute("DROP SEQUENCE IF EXISTS workroom_projection_seq")
  end

  def down do
    execute("ALTER TABLE worktrees DROP COLUMN IF EXISTS diff_projection")
    execute("ALTER TABLE runs DROP COLUMN IF EXISTS start_turn_receipt")
    execute("ALTER TABLE workrooms DROP COLUMN IF EXISTS state_version")

    execute(
      "CREATE SEQUENCE IF NOT EXISTS workroom_projection_seq AS bigint START WITH 1 INCREMENT BY 1"
    )
  end
end
