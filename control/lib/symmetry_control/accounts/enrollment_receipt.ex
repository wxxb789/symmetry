defmodule SymmetryControl.Accounts.EnrollmentReceipt do
  @moduledoc """
  One consumed delegated enrollment proof and the credential it issued.

  The row is keyed by the SHA-256 digest of the presented access token and bounded by the
  token's own `exp`. The issued raw token is Cloak-encrypted so an ACK-loss retry resolves
  the original attempt instead of silently rotating the instance credential.
  """

  use Ecto.Schema

  import Ecto.Changeset

  @primary_key {:id, :binary_id, autogenerate: true}
  @timestamps_opts [type: :utc_datetime_usec, inserted_at: :inserted_at, updated_at: false]

  schema "enrollment_receipts" do
    field :proof_sha256, :binary
    field :enrolling_user_id, :binary_id
    field :instance_id, :binary_id
    field :issued_token_ciphertext, SymmetryControl.Vault.Binary
    field :proof_expires_at, :utc_datetime_usec
    timestamps(updated_at: false)
  end

  def changeset(receipt, attrs) do
    receipt
    |> cast(attrs, [:proof_sha256, :enrolling_user_id, :instance_id, :issued_token_ciphertext, :proof_expires_at])
    |> validate_required([:proof_sha256, :enrolling_user_id, :instance_id, :issued_token_ciphertext, :proof_expires_at])
    |> unique_constraint([:proof_sha256])
  end
end
