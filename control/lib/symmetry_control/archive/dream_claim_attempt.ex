defmodule SymmetryControl.Archive.DreamClaimAttempt do
  @moduledoc false
  use Ecto.Schema

  @primary_key {:claim_attempt_id, :binary_id, autogenerate: true}
  schema "dream_claim_attempts" do
    field :dream_batch_id, :binary_id
    field :claim_owner, :string
    field :reserved_budget_microusd, :integer
    field :actual_spend_microusd, :integer, default: 0
    field :input_bytes, :integer, default: 0
    field :dispatch_state, :string, default: "claimed"
    field :dispatched_at, :utc_datetime_usec
    field :admitted_at, :utc_datetime_usec
    field :started_at, :utc_datetime_usec
    field :finished_at, :utc_datetime_usec
  end
end
