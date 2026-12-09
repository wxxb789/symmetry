defmodule SymmetryControl.Archive.CollectedSession do
  @moduledoc false
  use Ecto.Schema

  @primary_key {:id, :binary_id, autogenerate: true}
  schema "collected_sessions" do
    field :instance_id, :binary_id
    field :user_id, :binary_id
    field :origin_kind, :string
    field :project_id, :binary_id
    field :repository_id, :binary_id
    field :task_id, :binary_id
    field :harness_kind, :string
    field :harness_version, :string
    field :native_session_id, :string
    field :current_incarnation_seq, :integer, default: 1
    field :seeded_from_session_id, :binary_id
    field :seeded_from_incarnation_seq, :integer
    field :seeded_up_to_turn_seq, :integer
    field :origin, :string
    field :git_branch, :string
    field :head_oid, :string
    field :title, :string
    field :summary_sketch, :map
    field :turn_count, :integer, default: 0
    field :max_committed_turn_seq, :integer, default: 0
    field :total_input_tokens, :integer, default: 0
    field :total_output_tokens, :integer, default: 0
    field :cost_microusd, :integer, default: 0
    field :is_quarantined, :boolean, default: false
    field :outcome, :string
    field :started_at, :utc_datetime_usec
    field :last_activity_at, :utc_datetime_usec
  end

  def changeset(session, attrs) do
    session
    |> Ecto.Changeset.cast(attrs, [
      :instance_id,
      :user_id,
      :origin_kind,
      :project_id,
      :repository_id,
      :task_id,
      :harness_kind,
      :harness_version,
      :native_session_id,
      :current_incarnation_seq,
      :seeded_from_session_id,
      :seeded_from_incarnation_seq,
      :seeded_up_to_turn_seq,
      :origin,
      :git_branch,
      :head_oid,
      :title,
      :summary_sketch,
      :turn_count,
      :max_committed_turn_seq,
      :total_input_tokens,
      :total_output_tokens,
      :cost_microusd,
      :is_quarantined,
      :outcome,
      :started_at,
      :last_activity_at
    ])
    |> Ecto.Changeset.validate_required([
      :instance_id,
      :user_id,
      :origin_kind,
      :project_id,
      :harness_kind,
      :native_session_id,
      :origin,
      :started_at,
      :last_activity_at
    ])
  end
end
