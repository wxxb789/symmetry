defmodule SymmetryControl.Accounts.UserSession do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  @primary_key {:id, :binary_id, autogenerate: true}

  schema "user_sessions" do
    belongs_to :user, SymmetryControl.Accounts.User, type: :binary_id
    field :token_sha256, :binary
    field :expires_at, :utc_datetime_usec
    field :created_at, :utc_datetime_usec
    field :last_verified_at, :utc_datetime_usec
    field :revoked_at, :utc_datetime_usec
  end

  def changeset(session, attrs) do
    session
    |> cast(attrs, [:user_id, :token_sha256, :expires_at, :created_at])
    |> validate_required([:user_id, :token_sha256, :expires_at])
    |> unique_constraint([:token_sha256])
  end
end
