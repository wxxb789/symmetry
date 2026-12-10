defmodule SymmetryControl.Repo.Migrations.WorkroomProjectionSeq do
  @moduledoc """
  Goal 0016 Round 4 (P1-05, P2-02):
  Durable PostgreSQL sequence for monotonic workroom projection versions across
  Control restarts and nodes, ordered against REPEATABLE READ snapshots via
  per-workroom advisory locks.
  """

  use Ecto.Migration

  def up do
    execute(
      "CREATE SEQUENCE IF NOT EXISTS workroom_projection_seq AS bigint START WITH 1 INCREMENT BY 1"
    )
  end

  def down do
    execute("DROP SEQUENCE IF EXISTS workroom_projection_seq")
  end
end
