defmodule SymmetryControl.Runs.Lease do
  @moduledoc """
  Typed row for the authoritative `leases` table (`run_id` is the primary key).
  """

  use Ecto.Schema

  @primary_key false
  schema "leases" do
    field :run_id, :binary_id, primary_key: true
    field :claim_id, :binary_id
    field :lease_token_sha256, :binary
    field :runtime_epoch, :integer, default: 0
    field :expires_at, :utc_datetime_usec
    field :inserted_at, :utc_datetime_usec
  end
end
