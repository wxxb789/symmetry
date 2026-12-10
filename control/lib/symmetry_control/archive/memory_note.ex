defmodule SymmetryControl.Archive.MemoryNote do
  @moduledoc false
  use Ecto.Schema

  @primary_key {:id, :binary_id, autogenerate: true}
  schema "memory_notes" do
    field :project_id, :binary_id
    field :slug, :string
    field :category, :string
    field :state, :string, default: "active"
    field :current_revision_id, :binary_id
    field :superseded_by_note_id, :binary_id
    field :pinned_by_user_id, :binary_id
    field :lock_version, :integer, default: 1
    field :inserted_at, :utc_datetime_usec
    field :updated_at, :utc_datetime_usec
  end
end
