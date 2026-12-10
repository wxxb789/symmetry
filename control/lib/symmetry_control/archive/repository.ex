defmodule SymmetryControl.Archive.Repository do
  @moduledoc false
  use Ecto.Schema

  @primary_key {:id, :binary_id, autogenerate: true}
  schema "repositories" do
    field :project_id, :binary_id
    field :provider, :string
    field :external_id, :string
    field :full_name, :string
    field :default_branch, :string
    field :inserted_at, :utc_datetime_usec
    field :updated_at, :utc_datetime_usec
  end
end
