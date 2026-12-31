defmodule SymmetryControl.Runs.Run do
  @moduledoc """
  Typed row for the authoritative `runs` table.
  """

  use Ecto.Schema

  @state_values [:claimed, :running, :stopping, :succeeded, :failed, :stopped, :forfeited]

  @active_states ~w(claimed running stopping)

  @doc "States of a Run that has not ended, as stored in `runs.state`."
  @spec active_states() :: [String.t()]
  def active_states, do: @active_states

  @primary_key {:id, :binary_id, autogenerate: true}
  schema "runs" do
    field :execution_request_id, :binary_id
    field :instance_id, :binary_id
    field :generation, :integer
    field :claim_id, :binary_id
    field :access_mode, :string
    field :bundle_revision_id, :binary_id
    field :harness_session_id, :string
    field :subject_commit_oid, :string
    field :started_room_seq, :integer, default: 0
    field :observed_room_seq, :integer, default: 0
    field :workspace_display, :map
    field :state, Ecto.Enum, values: @state_values, default: :claimed
    field :terminal_transition_id, :string
    field :terminal_body_sha256, :binary
    field :terminal_body, :map
    field :terminal_accepted_at, :utc_datetime_usec
    field :epoch_id, :integer, default: 0
    field :active_turn_id, :string
    field :active_turn_steer_mode, :string
    field :last_turn_id, :string
    field :advisory_progress_seq, :integer, default: 0
    field :seed_room_seq, :integer, default: 0
    field :seed_sha256, :string
    field :seed_redaction_version, :integer, default: 0
    field :dispatched_turn_id, :string
    field :dispatched_redaction_version, :integer
    field :dispatched_at, :utc_datetime_usec
    field :observed_native_session_id, :string
    field :inserted_at, :utc_datetime_usec
    field :updated_at, :utc_datetime_usec
  end
end
