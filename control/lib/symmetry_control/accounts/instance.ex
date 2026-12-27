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
    field :revoke_epoch, :integer, default: 0
    field :group_verified_at, :utc_datetime_usec
    field :dedicated_poster, :boolean, default: false
    field :poster_provider, :string
    field :poster_actor, :string
    field :last_heartbeat_at, :utc_datetime_usec
    field :isolated_vcs_custody_verified, :boolean, default: false
    field :isolated_vcs_provider, :string
    field :isolated_vcs_principal, :string
    field :isolated_vcs_credential_fingerprint, :string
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
      :dedicated_poster,
      :poster_provider,
      :poster_actor,
      :last_heartbeat_at,
      :isolated_vcs_custody_verified,
      :isolated_vcs_provider,
      :isolated_vcs_principal,
      :isolated_vcs_credential_fingerprint,
      :status
    ])
    |> validate_required([:owner_user_id, :instance_kind, :hostname, :os, :arch, :machine_fingerprint])
    |> validate_inclusion(:instance_kind, ["member", "automation"])
    |> validate_inclusion(:poster_provider, ["github", "azure_devops"])
    |> validate_inclusion(:isolated_vcs_provider, ["github", "azure_devops"])
    |> unique_constraint([:token_sha256])
    |> unique_constraint([:owner_user_id, :machine_fingerprint])
  end
end
