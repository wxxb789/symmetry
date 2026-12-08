defmodule SymmetryControl.Goals.GoalDecision do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  alias SymmetryControl.Goals.ChangesetValidators
  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Goals.JsonDocument
  alias SymmetryControl.Workspaces.WorkItem

  @kinds ["plan", "scope", "review", "budget", "external_action", "completion"]
  @states ["open", "resolved", "superseded"]
  @terminal_states ["resolved", "superseded"]

  @terminal_authority_fields [
    :goal_id,
    :goal_revision,
    :work_item_id,
    :kind,
    :action_hash,
    :subject_hash,
    :state,
    :question,
    :options,
    :resolution,
    :actor_ref,
    :expires_at
  ]

  @primary_key {:id, :binary_id, autogenerate: true}
  @foreign_key_type :binary_id
  schema "goal_decisions" do
    belongs_to(:goal, Goal)
    belongs_to(:work_item, WorkItem)
    field(:goal_revision, :integer)
    field(:kind, :string)
    field(:action_hash, :binary)
    field(:subject_hash, :binary)
    field(:state, :string, default: "open")
    field(:question, :string)
    field(:options, JsonDocument, default: [])
    field(:resolution, :map)
    field(:actor_ref, :string)
    field(:expires_at, :utc_datetime_usec)
    field(:lock_version, :integer, default: 1)

    timestamps(type: :utc_datetime_usec)
  end

  def changeset(decision, attrs) do
    decision
    |> cast(attrs, [
      :goal_id,
      :goal_revision,
      :work_item_id,
      :kind,
      :action_hash,
      :subject_hash,
      :state,
      :question,
      :options,
      :resolution,
      :actor_ref,
      :expires_at
    ])
    |> validate_required([
      :goal_id,
      :goal_revision,
      :kind,
      :action_hash,
      :state,
      :question,
      :options
    ])
    |> validate_number(:goal_revision, greater_than: 0)
    |> validate_length(:question, min: 1, max: 8_000)
    |> validate_length(:actor_ref, max: 500)
    |> validate_inclusion(:kind, @kinds)
    |> validate_inclusion(:state, @states)
    |> ChangesetValidators.validate_digest(:action_hash)
    |> validate_optional_digest(:subject_hash)
    |> validate_options()
    |> validate_resolution_state()
    |> require_open_decision_creation()
    |> reject_terminal_authority_mutation()
    |> foreign_key_constraint(:goal_id, name: :goal_decisions_goal_revision_fkey)
    |> foreign_key_constraint(:work_item_id, name: :goal_decisions_work_item_ownership_fkey)
    |> unique_constraint([:goal_id, :goal_revision, :action_hash])
    |> check_constraint(:kind, name: :goal_decisions_kind_check)
    |> check_constraint(:state, name: :goal_decisions_state_resolution_check)
    |> check_constraint(:action_hash, name: :goal_decisions_action_hash_size)
    |> check_constraint(:subject_hash, name: :goal_decisions_subject_hash_size)
    |> check_constraint(:question, name: :goal_decisions_question_present)
    |> check_constraint(:options, name: :goal_decisions_options_array)
  end

  def resolve_changeset(decision, attrs) do
    decision
    |> cast(attrs, [:state, :resolution])
    |> reject_resolution_change()
    |> require_open_decision("resolved")
    |> validate_required([:state, :resolution])
    |> validate_inclusion(:state, ["resolved"])
    |> validate_change(:resolution, fn :resolution, resolution ->
      if is_map(resolution), do: [], else: [resolution: "must be an object"]
    end)
    |> optimistic_lock(:lock_version)
  end

  def supersede_changeset(decision) do
    decision
    |> change(state: "superseded")
    |> require_open_decision("superseded")
    |> validate_inclusion(:state, ["superseded"])
    |> optimistic_lock(:lock_version)
  end

  defp validate_optional_digest(changeset, field) do
    validate_change(changeset, field, fn ^field, value ->
      if is_nil(value) or (is_binary(value) and byte_size(value) == 32),
        do: [],
        else: [{field, "must be a 32-byte digest"}]
    end)
  end

  defp validate_options(changeset) do
    validate_change(changeset, :options, fn :options, options ->
      valid? =
        is_list(options) and options != [] and
          Enum.all?(options, fn option ->
            is_map(option) and
              Enum.all?(["id", "label", "consequence"], fn key ->
                is_binary(Map.get(option, key)) and String.trim(Map.get(option, key)) != ""
              end)
          end) and unique_option_ids?(options)

      if valid?, do: [], else: [options: "must contain id, label, and consequence records"]
    end)
  end

  defp unique_option_ids?(options) do
    option_ids = Enum.map(options, &Map.get(&1, "id"))
    length(option_ids) == MapSet.size(MapSet.new(option_ids))
  end

  defp validate_resolution_state(changeset) do
    state = get_field(changeset, :state)
    resolution = get_field(changeset, :resolution)

    cond do
      state == "open" and not is_nil(resolution) ->
        add_error(changeset, :resolution, "must be absent while decision is open")

      state == "resolved" and not is_map(resolution) ->
        add_error(changeset, :resolution, "must be present when decision is resolved")

      true ->
        changeset
    end
  end

  defp reject_resolution_change(changeset) do
    if not is_nil(changeset.data.resolution) and Map.has_key?(changeset.changes, :resolution) do
      add_error(changeset, :resolution, "cannot be changed once resolved")
    else
      changeset
    end
  end

  defp require_open_decision(changeset, target_state) do
    if changeset.data.state == "open" do
      changeset
    else
      add_error(changeset, :state, "only open decisions can be marked #{target_state}")
    end
  end

  defp require_open_decision_creation(changeset) do
    if changeset.data.__meta__.state == :built and get_field(changeset, :state) != "open" do
      add_error(changeset, :state, "new decisions must start open")
    else
      changeset
    end
  end

  defp reject_terminal_authority_mutation(changeset) do
    if changeset.data.state in @terminal_states do
      Enum.reduce(@terminal_authority_fields, changeset, fn field, acc ->
        if Map.has_key?(acc.changes, field) do
          add_error(acc, field, "cannot be changed after decision terminalization")
        else
          acc
        end
      end)
    else
      changeset
    end
  end
end

defmodule SymmetryControl.Goals.GoalEvent do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  alias SymmetryControl.Goals.ChangesetValidators
  alias SymmetryControl.Goals.Goal

  @primary_key {:id, :binary_id, autogenerate: false}
  @foreign_key_type :binary_id
  schema "goal_events" do
    belongs_to(:goal, Goal)
    field(:sequence, :integer)
    field(:kind, :string)
    field(:actor_ref, :string)
    field(:request_hash, :binary)
    field(:request_hash_version, :integer, default: 1)
    field(:revision, :integer)
    field(:payload, :map)
    field(:response, :map)

    timestamps(type: :utc_datetime_usec, updated_at: false)
  end

  def changeset(event, attrs) do
    event
    |> cast(attrs, [
      :id,
      :goal_id,
      :sequence,
      :kind,
      :actor_ref,
      :request_hash,
      :request_hash_version,
      :revision,
      :payload,
      :response
    ])
    |> validate_required([
      :id,
      :goal_id,
      :sequence,
      :kind,
      :actor_ref,
      :request_hash,
      :revision,
      :payload,
      :response
    ])
    |> validate_number(:sequence, greater_than: 0)
    |> validate_number(:revision, greater_than: 0)
    |> validate_length(:kind, min: 1, max: 120)
    |> validate_length(:actor_ref, max: 500)
    |> validate_number(:request_hash_version, greater_than: 0)
    |> ChangesetValidators.validate_digest(:request_hash)
    |> ChangesetValidators.validate_map(:payload)
    |> ChangesetValidators.validate_map(:response)
    |> foreign_key_constraint(:goal_id, name: :goal_events_goal_revision_fkey)
    |> unique_constraint([:goal_id, :sequence])
    |> check_constraint(:sequence, name: :goal_events_sequence_positive)
    |> check_constraint(:revision, name: :goal_events_revision_positive)
    |> check_constraint(:request_hash, name: :goal_events_request_hash_size)
    |> check_constraint(:request_hash_version, name: :goal_events_request_hash_version_positive)
    |> check_constraint(:kind, name: :goal_events_kind_present)
    |> check_constraint(:payload, name: :goal_events_payloads_are_objects)
  end

  def immutable_changeset(event, attrs) do
    event
    |> change()
    |> cast(attrs, [
      :goal_id,
      :sequence,
      :kind,
      :actor_ref,
      :request_hash,
      :request_hash_version,
      :revision,
      :payload,
      :response
    ])
    |> ChangesetValidators.reject_changes("goal event")
  end
end

defmodule SymmetryControl.Goals.GoalBudgetReservation do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Orchestration.Task

  @states ["held", "settled", "released", "unknown"]

  @primary_key {:id, :binary_id, autogenerate: true}
  @foreign_key_type :binary_id
  schema "goal_budget_reservations" do
    belongs_to(:goal, Goal)
    belongs_to(:task, Task)
    field(:goal_revision, :integer)
    field(:admission_key, Ecto.UUID)
    field(:reserved_microusd, :integer)
    field(:state, :string, default: "held")
    field(:lock_version, :integer, default: 1)

    timestamps(type: :utc_datetime_usec)
  end

  def changeset(reservation, attrs) do
    reservation
    |> cast(attrs, [
      :goal_id,
      :goal_revision,
      :task_id,
      :admission_key,
      :reserved_microusd,
      :state
    ])
    |> validate_required([:goal_id, :goal_revision, :task_id, :admission_key, :state])
    |> validate_number(:goal_revision, greater_than: 0)
    |> validate_number(:reserved_microusd, greater_than_or_equal_to: 0)
    |> validate_inclusion(:state, @states)
    |> foreign_key_constraint(:goal_id, name: :goal_budget_reservations_goal_revision_fkey)
    |> foreign_key_constraint(:task_id, name: :goal_budget_reservations_task_identity_fkey)
    |> unique_constraint(:task_id)
    |> unique_constraint([:goal_id, :admission_key])
    |> check_constraint(:reserved_microusd, name: :goal_budget_reservations_amount_nonnegative)
    |> check_constraint(:state, name: :goal_budget_reservations_state_check)
  end

  def settle_changeset(reservation, state) when state in @states do
    reservation
    |> change(state: state)
    |> validate_inclusion(:state, @states)
    |> optimistic_lock(:lock_version)
  end
end

defmodule SymmetryControl.Goals.RunUsage do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  alias SymmetryControl.Goals.ChangesetValidators
  alias SymmetryControl.Orchestration.Run

  @cost_bases ["reported", "estimated", "unknown"]

  @primary_key {:id, :binary_id, autogenerate: true}
  @foreign_key_type :binary_id
  schema "run_usage" do
    belongs_to(:run, Run)
    belongs_to(:supersedes, __MODULE__)
    field(:usage_key, :string)
    field(:provider, :string)
    field(:model, :string)
    field(:input_tokens, :integer)
    field(:output_tokens, :integer)
    field(:cached_input_tokens, :integer)
    field(:cost_microusd, :integer)
    field(:cost_basis, :string)
    field(:price_version, :string)

    timestamps(type: :utc_datetime_usec, updated_at: false)
  end

  def changeset(usage, attrs) do
    usage
    |> cast(attrs, [
      :run_id,
      :usage_key,
      :provider,
      :model,
      :input_tokens,
      :output_tokens,
      :cached_input_tokens,
      :cost_microusd,
      :cost_basis,
      :price_version,
      :supersedes_id
    ])
    |> validate_required([:run_id, :usage_key, :provider, :model, :cost_basis])
    |> validate_length(:usage_key, min: 1, max: 240)
    |> validate_length(:provider, min: 1, max: 240)
    |> validate_length(:model, min: 1, max: 500)
    |> validate_length(:price_version, max: 240)
    |> validate_nonnegative([:input_tokens, :output_tokens, :cached_input_tokens, :cost_microusd])
    |> validate_inclusion(:cost_basis, @cost_bases)
    |> assoc_constraint(:run)
    |> assoc_constraint(:supersedes)
    |> foreign_key_constraint(:supersedes_id, name: :run_usage_supersedes_same_run_fkey)
    |> unique_constraint([:run_id, :usage_key])
    |> unique_constraint(:supersedes_id, name: :run_usage_supersedes_id_key)
    |> check_constraint(:supersedes_id, name: :run_usage_supersedes_not_self)
    |> check_constraint(:input_tokens, name: :run_usage_count_nonnegative)
    |> check_constraint(:cost_basis, name: :run_usage_cost_basis_check)
    |> check_constraint(:usage_key, name: :run_usage_key_present)
    |> validate_not_self_supersede()
  end

  def immutable_changeset(usage, attrs) do
    usage
    |> change()
    |> cast(attrs, [
      :run_id,
      :usage_key,
      :provider,
      :model,
      :input_tokens,
      :output_tokens,
      :cached_input_tokens,
      :cost_microusd,
      :cost_basis,
      :price_version,
      :supersedes_id
    ])
    |> ChangesetValidators.reject_changes("run usage")
  end

  defp validate_nonnegative(changeset, fields) do
    Enum.reduce(fields, changeset, fn field, acc ->
      validate_number(acc, field, greater_than_or_equal_to: 0)
    end)
  end

  defp validate_not_self_supersede(changeset) do
    if same_uuid?(get_field(changeset, :id), get_field(changeset, :supersedes_id)) do
      add_error(changeset, :supersedes_id, "cannot supersede itself")
    else
      changeset
    end
  end

  defp same_uuid?(_left, nil), do: false

  defp same_uuid?(left, right) when is_binary(left) and is_binary(right) do
    case {Ecto.UUID.dump(left), Ecto.UUID.dump(right)} do
      {{:ok, left}, {:ok, right}} -> left == right
      _ -> false
    end
  end

  defp same_uuid?(_left, _right), do: false
end

defmodule SymmetryControl.Goals.GoalExternalWait do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  alias SymmetryControl.Goals.ChangesetValidators
  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Goals.GoalEvent
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Workspaces.ProjectResource
  alias SymmetryControl.Workspaces.WorkItem

  @states ["satisfied", "failed", "cancelled", "unsupported"]
  @active_states []
  @terminal_states ["satisfied", "failed", "cancelled", "unsupported"]

  @identity_fields [
    :goal_id,
    :goal_revision,
    :work_item_id,
    :task_id,
    :run_id,
    :run_generation,
    :source_ref,
    :result_id,
    :result,
    :resource_id,
    :external_ref,
    :subject,
    :subject_hash
  ]

  @primary_key {:id, :binary_id, autogenerate: true}
  @foreign_key_type :binary_id
  schema "goal_external_waits" do
    belongs_to(:goal, Goal)
    belongs_to(:work_item, WorkItem)
    belongs_to(:task, Task)
    belongs_to(:run, Run)
    belongs_to(:resource, ProjectResource, foreign_key: :resource_id)
    belongs_to(:receipt_event, GoalEvent, foreign_key: :receipt_event_id)

    field(:goal_revision, :integer)
    field(:run_generation, :integer)
    field(:source_ref, :map)
    field(:result_id, Ecto.UUID)
    field(:result, :map)
    field(:external_ref, :string)
    field(:subject, :map)
    field(:subject_hash, :binary)
    field(:next_check_at, :utc_datetime_usec)
    field(:state, :string, default: "unsupported")
    field(:check_seq, :integer, default: 0)

    timestamps(type: :utc_datetime_usec)
  end

  @doc "All durable states accepted by the external-wait record."
  def states, do: @states

  @doc "States that represent a current wait and should be scanned for reconciliation."
  def active_states, do: @active_states

  @doc "Terminal states cannot be changed by a reconciliation update."
  def terminal_states, do: @terminal_states

  @doc "Freeze the durable external wait source identity."
  def external_wait_identity(wait) do
    "external:" <>
      wait.id <>
      ":" <>
      wait.task_id <>
      ":" <> wait.run_id <> ":" <> wait.result_id <> ":" <> Integer.to_string(wait.check_seq)
  end

  @doc "Build the immutable source and target snapshot for a new external wait."
  def changeset(wait, attrs) do
    wait
    |> cast(attrs, @identity_fields ++ [:next_check_at, :state, :receipt_event_id])
    |> validate_required(@identity_fields ++ [:state, :receipt_event_id])
    |> validate_number(:goal_revision, greater_than: 0)
    |> validate_number(:run_generation, greater_than: 0)
    |> validate_number(:check_seq, greater_than_or_equal_to: 0)
    |> validate_length(:external_ref, min: 1, max: 1_000)
    |> validate_inclusion(:state, @states)
    |> ChangesetValidators.validate_map(:source_ref)
    |> ChangesetValidators.validate_map(:result)
    |> validate_subject()
    |> ChangesetValidators.validate_digest(:subject_hash)
    |> validate_schedule()
    |> assoc_constraint(:goal)
    |> assoc_constraint(:work_item)
    |> assoc_constraint(:task)
    |> assoc_constraint(:run)
    |> assoc_constraint(:resource)
    |> foreign_key_constraint(:goal_id, name: :goal_external_waits_goal_revision_fkey)
    |> foreign_key_constraint(:work_item_id, name: :goal_external_waits_work_item_identity_fkey)
    |> foreign_key_constraint(:task_id, name: :goal_external_waits_task_identity_fkey)
    |> foreign_key_constraint(:run_id, name: :goal_external_waits_run_identity_fkey)
    |> foreign_key_constraint(:receipt_event_id,
      name: :goal_external_waits_receipt_event_identity_fkey
    )
    |> unique_constraint([:goal_id, :goal_revision, :task_id, :run_id, :result_id],
      name: :goal_external_waits_source_identity_key
    )
    |> unique_constraint([:goal_id, :goal_revision, :work_item_id],
      name: :goal_external_waits_current_work_item_key
    )
    |> check_constraint(:goal_revision, name: :goal_external_waits_goal_revision_positive)
    |> check_constraint(:run_generation, name: :goal_external_waits_run_generation_positive)
    |> check_constraint(:state, name: :goal_external_waits_state_check)
    |> check_constraint(:next_check_at, name: :goal_external_waits_next_check_state_check)
    |> check_constraint(:source_ref, name: :goal_external_waits_source_ref_object)
    |> check_constraint(:result, name: :goal_external_waits_result_object)
    |> check_constraint(:subject, name: :goal_external_waits_subject_object)
    |> check_constraint(:subject_hash, name: :goal_external_waits_subject_hash_size)
    |> check_constraint(:external_ref, name: :goal_external_waits_external_ref_present)
    |> check_constraint(:result_id, name: :goal_external_waits_result_identity_check)
  end

  @doc "Apply one Goal-first reconciliation transition using `check_seq` as the CAS version."
  def reconcile_changeset(%__MODULE__{} = wait, attrs) do
    wait
    |> cast(attrs, [:next_check_at, :state, :receipt_event_id])
    |> validate_required([:state])
    |> validate_inclusion(:state, @states)
    |> validate_schedule()
    |> reject_terminal_mutation()
    |> assoc_constraint(:receipt_event)
    |> foreign_key_constraint(:receipt_event_id,
      name: :goal_external_waits_receipt_event_identity_fkey
    )
    |> check_constraint(:state, name: :goal_external_waits_state_check)
    |> check_constraint(:next_check_at, name: :goal_external_waits_next_check_state_check)
    |> optimistic_lock(:check_seq)
  end

  @doc "Reject program-level changes to an external wait history row."
  def immutable_changeset(wait, attrs) do
    wait
    |> change()
    |> cast(attrs, @identity_fields ++ [:next_check_at, :state, :receipt_event_id, :check_seq])
    |> ChangesetValidators.reject_changes("external wait history")
  end

  defp validate_subject(changeset) do
    validate_change(changeset, :subject, fn :subject, value ->
      valid? =
        is_map(value) and
          value |> Map.keys() |> Enum.sort() == ["commit", "resource_id", "tree_digest"] and
          Enum.all?(~w(commit resource_id tree_digest), fn key ->
            is_binary(Map.get(value, key)) and String.trim(Map.get(value, key)) != ""
          end) and
          Regex.match?(~r/^(?:[0-9a-f]{40}|[0-9a-f]{64})$/, value["commit"]) and
          Regex.match?(~r/^sha256:[0-9a-f]{64}$/, value["tree_digest"]) and
          match?({:ok, _}, Ecto.UUID.cast(value["resource_id"]))

      if valid?, do: [], else: [subject: "must be a canonical Subject object"]
    end)
  end

  defp validate_schedule(changeset) do
    next_check_at = get_field(changeset, :next_check_at)

    if is_nil(next_check_at),
      do: changeset,
      else: add_error(changeset, :next_check_at, "must be absent after the wait is terminal")
  end

  defp reject_terminal_mutation(changeset) do
    current_state = changeset.data.state

    if current_state in @terminal_states and changeset.changes != %{} do
      Enum.reduce(changeset.changes, changeset, fn {field, _value}, acc ->
        add_error(acc, field, "terminal external wait is immutable")
      end)
    else
      changeset
    end
  end
end
