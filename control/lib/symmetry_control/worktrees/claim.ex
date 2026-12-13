defmodule SymmetryControl.Worktrees.Claim do
  @moduledoc """
  Typed row for the authoritative `worktree_claims` table.
  """

  use Ecto.Schema

  @primary_key false
  schema "worktree_claims" do
    field :instance_id, :binary_id, primary_key: true
    field :worktree_id, :binary_id, primary_key: true
    field :owner_run_id, :binary_id
    field :owner_fence, :map
    field :active_switch_id, :binary_id
    field :fenced_until_stop_of_run_id, :binary_id
    field :lock_version, :integer, default: 1
    field :last_stop_proof, :map
    field :inserted_at, :utc_datetime_usec
    field :updated_at, :utc_datetime_usec
  end
end
