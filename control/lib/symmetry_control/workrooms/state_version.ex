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
    uuid = UUID.dump(UUID.cast!(room_id))

    %{rows: [[version]]} =
      Repo.query!(
        "UPDATE workrooms SET state_version = state_version + 1, updated_at = $2 WHERE id = $1 RETURNING state_version",
        [uuid, Clock.now()]
      )

    version
  end

  @spec bump_for_task!(String.t() | nil) :: pos_integer() | nil
  def bump_for_task!(nil), do: nil

  def bump_for_task!(task_id) when is_binary(task_id) do
    uuid = UUID.dump(UUID.cast!(task_id))

    %{rows: rows} =
      Repo.query!(
        "UPDATE workrooms SET state_version = state_version + 1, updated_at = $2 WHERE task_id = $1 RETURNING state_version",
        [uuid, Clock.now()]
      )

    case rows do
      [[version] | _] -> version
      [] -> nil
    end
  end
end
