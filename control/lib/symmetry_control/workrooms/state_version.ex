defmodule SymmetryControl.Workrooms.StateVersion do
  @moduledoc """
  Write-side room projection version.

  Every transaction that changes a room's projection increments
  `workrooms.state_version` once in the same transaction. Reads are plain
  REPEATABLE READ snapshots of this committed value.
  """

  alias SymmetryControl.Clock
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID

  @spec bump!(String.t() | map()) :: pos_integer()
  def bump!(%{id: id}), do: bump!(id)

  def bump!(room_id) when is_binary(room_id) do
    [[version]] = bump_matching!(:id, room_id)
    version
  end

  @spec bump_for_task!(String.t() | nil) :: pos_integer() | nil
  def bump_for_task!(nil), do: nil

  def bump_for_task!(task_id) when is_binary(task_id) do
    case bump_matching!(:task_id, task_id) do
      [[version] | _] -> version
      [] -> nil
    end
  end

  defp bump_matching!(column, id) do
    %{rows: rows} =
      Repo.query!(
        "UPDATE workrooms SET state_version = state_version + 1, updated_at = $2 WHERE #{column} = $1 RETURNING state_version",
        [UUID.dump!(UUID.cast!(id)), Clock.now()]
      )

    rows
  end
end
