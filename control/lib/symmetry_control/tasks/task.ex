defmodule SymmetryControl.Tasks.Task do
  @moduledoc """
  Typed row for the authoritative `tasks` table.
  """

  use Ecto.Schema

  @primary_key {:id, :binary_id, autogenerate: true}
  schema "tasks" do
    field :project_id, :binary_id
    field :repository_id, :binary_id
    field :number, :integer
    field :title, :string
    field :state, :string, default: "open"
    field :execution_mode, :string, default: "interactive"
    field :mode_generation, :integer, default: 1
    field :driver_user_id, :binary_id
    field :driver_revision, :integer, default: 1
    field :host_instance_id, :binary_id
    field :worktree_id, :binary_id
    field :current_contract_rev, :integer, default: 1
    field :lock_version, :integer, default: 1
    field :pausing_until_stop_of_run_id, :binary_id
    field :pausing_until_stop_of_launch_id, :string
    field :check_policy_sha256, :binary
    field :gdd_base_branch, :string
    field :active_bundle_revision_id, :binary_id
    field :inserted_at, :utc_datetime_usec
    field :updated_at, :utc_datetime_usec
  end
end
