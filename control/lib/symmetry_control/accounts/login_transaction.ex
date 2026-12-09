defmodule SymmetryControl.Accounts.LoginTransaction do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  @primary_key {:id, :binary_id, autogenerate: true}

  schema "auth_login_transactions" do
    field :state_hash, :binary
    field :nonce_hash, :binary
    field :browser_binding_hash, :binary
    field :code_challenge, :string
    field :return_to, :string
    field :expires_at, :utc_datetime_usec
    field :consumed_at, :utc_datetime_usec
    field :inserted_at, :utc_datetime_usec
  end

  def changeset(transaction, attrs) do
    transaction
    |> cast(attrs, [:state_hash, :nonce_hash, :browser_binding_hash, :code_challenge, :return_to, :expires_at])
    |> validate_required([:state_hash, :nonce_hash, :browser_binding_hash, :code_challenge, :expires_at])
    |> unique_constraint([:state_hash])
  end
end
