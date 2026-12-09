defmodule SymmetryControl.Repo.Migrations.ArchiveIncarnationUniqueness do
  @moduledoc """
  Goal 0014B Round 2A: enforce injective source->Control incarnation mapping
  per session so two source incarnations can never map to the same Control
  incarnation coordinate.
  """

  use Ecto.Migration

  def change do
    create unique_index(:collected_session_incarnations, [:session_id, :control_incarnation_seq],
             name: :collected_session_incarnations_control_unique_idx
           )
  end
end
