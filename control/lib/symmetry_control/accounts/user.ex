defmodule SymmetryControl.Accounts.User do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  @primary_key {:id, :binary_id, autogenerate: true}
  @timestamps_opts [type: :utc_datetime_usec]

  schema "users" do
    belongs_to :team, SymmetryControl.Accounts.Team, type: :binary_id
    field :entra_tid, :string
    field :entra_oid, :string
    field :email, :string
    field :display_name, :string
    field :disabled_at, :utc_datetime_usec
    field :group_verified_at, :utc_datetime_usec
    timestamps()
  end

  def changeset(user, attrs) do
    user
    |> cast(attrs, [:team_id, :entra_tid, :entra_oid, :email, :display_name])
    |> validate_required([:team_id, :entra_tid, :entra_oid])
    |> unique_constraint([:entra_tid, :entra_oid])
  end
end
