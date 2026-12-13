defmodule SymmetryControl.Workrooms.Workroom do
  @moduledoc """
  Typed row for the authoritative `workrooms` table.
  """

  use Ecto.Schema

  @primary_key {:id, :binary_id, autogenerate: true}
  schema "workrooms" do
    field :project_id, :binary_id
    field :task_id, :binary_id
    field :room_seq, :integer, default: 0
    field :redaction_version, :integer, default: 0
    field :epoch_id, :integer, default: 0
    field :epoch_kind, :string, default: "human"
    field :agent_hops_remaining, :integer, default: 3
    field :max_agent_hops, :integer, default: 3
    field :default_agent_profile, :string
    field :lock_version, :integer, default: 1
    field :inserted_at, :utc_datetime_usec
    field :updated_at, :utc_datetime_usec
  end
end
