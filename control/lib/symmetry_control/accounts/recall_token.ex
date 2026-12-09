defmodule SymmetryControl.Accounts.RecallToken do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  @primary_key {:id, :binary_id, autogenerate: true}

  schema "recall_tokens" do
    belongs_to :user, SymmetryControl.Accounts.User, type: :binary_id
    field :parent_instance_id, :binary_id
    field :parent_session_id, :binary_id
    field :project_scope_id, :binary_id
    field :token_sha256, :binary
    field :expires_at, :utc_datetime_usec
    field :revoked_at, :utc_datetime_usec
    field :inserted_at, :utc_datetime_usec
  end

  def changeset(token, attrs) do
    token
    |> cast(attrs, [:user_id, :parent_instance_id, :parent_session_id, :project_scope_id, :token_sha256, :expires_at])
    |> validate_required([:user_id, :token_sha256, :expires_at])
    |> check_constraint(:parent_instance_id, name: :recall_tokens_single_parent)
    |> unique_constraint([:token_sha256])
  end
end
