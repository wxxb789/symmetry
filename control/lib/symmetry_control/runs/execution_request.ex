defmodule SymmetryControl.Runs.ExecutionRequest do
  @moduledoc """
  Typed row for the authoritative `execution_requests` table.
  """

  use Ecto.Schema

  @state_values [:pending, :running, :applied, :superseded, :done, :held_for_human]

  @primary_key {:id, :binary_id, autogenerate: true}
  schema "execution_requests" do
    field :workroom_id, :binary_id
    field :task_id, :binary_id
    field :root_request_id, :binary_id
    field :kind, :string
    field :stage, :string
    field :disposition, :string
    field :access_mode, :string
    field :target_agent_profile, :string
    field :cause_event_seq, :integer
    field :epoch_id, :integer
    field :reconcile_attempt, :integer, default: 0
    field :current_generation, :integer, default: 1
    field :max_physical_attempts, :integer, default: 2
    field :state, Ecto.Enum, values: @state_values, default: :pending
    field :seed_payload, :map
    field :inserted_at, :utc_datetime_usec
    field :updated_at, :utc_datetime_usec
  end
end
