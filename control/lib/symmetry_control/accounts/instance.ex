defmodule SymmetryControl.Accounts.Instance do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  @primary_key {:id, :binary_id, autogenerate: true}
  @timestamps_opts [type: :utc_datetime_usec]

  schema "instances" do
    belongs_to :owner_user, SymmetryControl.Accounts.User, type: :binary_id, foreign_key: :owner_user_id
    field :instance_kind, :string, default: "member"
    field :hostname, :string
    field :os, :string
    field :arch, :string
    field :machine_fingerprint, :string
    field :token_sha256, :binary
    field :token_expires_at, :utc_datetime_usec
    field :revoked_at, :utc_datetime_usec
    field :group_verified_at, :utc_datetime_usec
    field :status, :string, default: "active"
    timestamps()
  end

  def changeset(instance, attrs) do
    instance
    |> cast(attrs, [
      :owner_user_id,
      :instance_kind,
      :hostname,
      :os,
      :arch,
      :machine_fingerprint,
      :token_sha256,
      :token_expires_at,
      :revoked_at,
      :group_verified_at,
      :status
    ])
    |> validate_required([:owner_user_id, :instance_kind, :hostname, :os, :arch, :machine_fingerprint])
    |> validate_inclusion(:instance_kind, ["member", "automation"])
    |> unique_constraint([:token_sha256])
    |> unique_constraint([:owner_user_id, :machine_fingerprint])
  end
end
