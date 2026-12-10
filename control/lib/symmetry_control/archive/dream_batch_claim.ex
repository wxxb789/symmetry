defmodule SymmetryControl.Archive.DreamBatchClaim do
  @moduledoc false
  use Ecto.Schema

  @primary_key {:id, :binary_id, autogenerate: true}
  schema "dream_batch_claims" do
    field :project_id, :binary_id
    field :claim_owner, :string
    field :claim_attempt_id, :binary_id
    field :lease_expires_at, :utc_datetime_usec
    field :retry_count, :integer, default: 0
    field :state, :string, default: "claimed"
    field :inserted_at, :utc_datetime_usec
    field :updated_at, :utc_datetime_usec
  end
end
