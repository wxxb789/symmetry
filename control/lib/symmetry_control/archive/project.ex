defmodule SymmetryControl.Archive.Project do
  @moduledoc false
  use Ecto.Schema

  @primary_key {:id, :binary_id, autogenerate: true}
  schema "projects" do
    field :team_id, :binary_id
    field :name, :string
    field :slug, :string
    field :lock_version, :integer, default: 1
    field :inserted_at, :utc_datetime_usec
    field :updated_at, :utc_datetime_usec
  end
end
