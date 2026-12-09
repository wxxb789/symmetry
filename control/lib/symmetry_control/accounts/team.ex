defmodule SymmetryControl.Accounts.Team do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  @primary_key {:id, :binary_id, autogenerate: true}
  @timestamps_opts [type: :utc_datetime_usec]

  schema "teams" do
    field :slug, :string
    field :name, :string
    field :allowed_tenant_ids, {:array, :string}, default: []
    field :required_group_id, :string
    timestamps()
  end

  def changeset(team, attrs) do
    team
    |> cast(attrs, [:slug, :name, :allowed_tenant_ids, :required_group_id])
    |> validate_required([:slug, :name])
    |> unique_constraint([:slug])
  end
end
