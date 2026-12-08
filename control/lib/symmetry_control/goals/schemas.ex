defmodule SymmetryControl.Goals.Goal do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  alias SymmetryControl.Goals.GoalDecision
  alias SymmetryControl.Goals.GoalEvent
  alias SymmetryControl.Goals.GoalRevision
  alias SymmetryControl.Goals.WorkDependency
  alias SymmetryControl.Goals.WorkOutcome
  alias SymmetryControl.Workspaces.Project
  alias SymmetryControl.Workspaces.WorkItem

  @states ["draft", "active", "paused", "achieved", "cancelled"]
  @terminal_states ["achieved", "cancelled"]
  @terminal_authority_fields [:state, :current_revision, :project_id]

  @primary_key {:id, :binary_id, autogenerate: true}
  @foreign_key_type :binary_id
  schema "goals" do
    belongs_to(:project, Project)
    field(:title, :string)
    field(:state, :string, default: "draft")
    field(:current_revision, :integer)
    field(:event_sequence, :integer, default: 0)
    field(:next_wake_at, :utc_datetime_usec)
    field(:lock_version, :integer, default: 1)
    field(:operator_version, :integer, default: 1)

    has_many(:revisions, GoalRevision)
    has_many(:work_items, WorkItem)
    has_many(:dependencies, WorkDependency)
    has_many(:outcomes, WorkOutcome)
    has_many(:decisions, GoalDecision)
    has_many(:events, GoalEvent)

    timestamps(type: :utc_datetime_usec)
  end

  def changeset(goal, attrs) do
    goal
    |> cast(attrs, [
      :project_id,
      :title,
      :state,
      :current_revision,
      :event_sequence,
      :next_wake_at
    ])
    |> update_change(:title, &trim/1)
    |> validate_required([:project_id, :title, :state, :current_revision, :event_sequence])
    |> validate_length(:title, min: 1, max: 240)
    |> validate_inclusion(:state, @states)
    |> validate_number(:current_revision, greater_than: 0)
    |> validate_number(:event_sequence, greater_than_or_equal_to: 0)
    |> reject_terminal_authority_mutation()
    |> validate_terminal_next_wake_at()
    |> assoc_constraint(:project)
    |> check_constraint(:state, name: :goals_state_check)
    |> check_constraint(:current_revision, name: :goals_current_revision_positive)
    |> check_constraint(:event_sequence, name: :goals_event_sequence_nonnegative)
    |> check_constraint(:operator_version, name: :goals_operator_version_positive)
  end

  def transition_changeset(goal, attrs) do
    goal
    |> cast(attrs, [:state, :next_wake_at])
    |> validate_required([:state])
    |> validate_inclusion(:state, @states)
    |> reject_terminal_authority_mutation()
    |> validate_terminal_next_wake_at()
    |> check_constraint(:state, name: :goals_state_check)
    |> optimistic_lock(:lock_version)
  end

  defp trim(value) when is_binary(value), do: String.trim(value)
  defp trim(value), do: value

  defp reject_terminal_authority_mutation(changeset) do
    if changeset.data.state in @terminal_states do
      Enum.reduce(@terminal_authority_fields, changeset, fn field, acc ->
        if Map.has_key?(acc.changes, field) do
          add_error(acc, field, "cannot be changed after Goal terminalization")
        else
          acc
        end
      end)
    else
      changeset
    end
  end

  defp validate_terminal_next_wake_at(changeset) do
    if get_field(changeset, :state) in @terminal_states and
         not is_nil(get_field(changeset, :next_wake_at)) do
      add_error(changeset, :next_wake_at, "must be absent for a terminal Goal")
    else
      changeset
    end
  end
end

defmodule SymmetryControl.Goals.JsonDocument do
  @moduledoc false
  @behaviour Ecto.Type

  @impl Ecto.Type
  def type, do: :map

  @impl Ecto.Type
  def cast(value) when is_map(value) or is_list(value), do: {:ok, value}
  def cast(_value), do: :error

  @impl Ecto.Type
  def load(value) when is_map(value) or is_list(value), do: {:ok, value}
  def load(_value), do: :error

  @impl Ecto.Type
  def dump(value) when is_map(value) or is_list(value), do: {:ok, value}
  def dump(_value), do: :error

  @impl Ecto.Type
  def embed_as(_format), do: :self

  @impl Ecto.Type
  def equal?(left, right), do: left == right
end

defmodule SymmetryControl.Goals.GoalRevision do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  alias SymmetryControl.Goals.ChangesetValidators
  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Goals.JsonDocument

  @execution_policy_keys [
    "automatic_execution",
    "max_parallel_tasks",
    "max_task_admissions",
    "max_run_attempts_per_task",
    "budget_limit_microusd",
    "per_run_cost_limit_microusd",
    "budget_mode",
    "hard_cost_limit_required",
    "allowed_runtime_ids",
    "allowed_model_profiles",
    "final_acceptance",
    "allowed_actions",
    "allowed_resource_ids"
  ]
  @positive_integer_keys [
    "max_parallel_tasks",
    "max_task_admissions",
    "max_run_attempts_per_task"
  ]
  @max_safe_integer 9_007_199_254_740_991
  @max_microusd 9_223_372_036_854_775_807

  @primary_key false
  @foreign_key_type :binary_id
  schema "goal_revisions" do
    belongs_to(:goal, Goal, primary_key: true)
    field(:revision, :integer, primary_key: true)
    field(:objective, :string)
    field(:non_goals, JsonDocument, default: [])
    field(:acceptance_contract, :map)
    field(:authority_policy, :map)
    field(:execution_policy, :map)
    field(:context_manifest, :map)
    field(:reason, :string)
    field(:actor_ref, :string)

    timestamps(type: :utc_datetime_usec, updated_at: false)
  end

  def changeset(revision, attrs) do
    revision
    |> cast(attrs, [
      :goal_id,
      :revision,
      :objective,
      :non_goals,
      :acceptance_contract,
      :authority_policy,
      :execution_policy,
      :context_manifest,
      :reason,
      :actor_ref
    ])
    |> update_change(:objective, &trim/1)
    |> validate_required([
      :goal_id,
      :revision,
      :objective,
      :non_goals,
      :acceptance_contract,
      :authority_policy,
      :execution_policy,
      :context_manifest,
      :reason,
      :actor_ref
    ])
    |> validate_number(:revision, greater_than: 0)
    |> validate_length(:objective, min: 1, max: 20_000)
    |> validate_length(:reason, min: 1, max: 4_000)
    |> validate_length(:actor_ref, max: 500)
    |> validate_non_goals()
    |> ChangesetValidators.validate_map(:acceptance_contract)
    |> ChangesetValidators.validate_map(:authority_policy)
    |> ChangesetValidators.validate_map(:execution_policy)
    |> validate_execution_policy()
    |> ChangesetValidators.validate_map(:context_manifest)
    |> assoc_constraint(:goal)
    |> check_constraint(:revision, name: :goal_revisions_revision_positive)
    |> check_constraint(:objective, name: :goal_revisions_objective_present)
    |> check_constraint(:non_goals, name: :goal_revisions_non_goals_array)
    |> check_constraint(:acceptance_contract, name: :goal_revisions_contracts_are_objects)
    |> check_constraint(:execution_policy, name: :goal_revisions_execution_policy_v1)
  end

  def immutable_changeset(revision, attrs) do
    revision
    |> change()
    |> cast(attrs, [
      :goal_id,
      :revision,
      :objective,
      :non_goals,
      :acceptance_contract,
      :authority_policy,
      :execution_policy,
      :context_manifest,
      :reason,
      :actor_ref
    ])
    |> ChangesetValidators.reject_changes("goal_revision")
  end

  defp validate_non_goals(changeset) do
    validate_change(changeset, :non_goals, fn :non_goals, non_goals ->
      if Enum.all?(non_goals, &(is_binary(&1) and String.trim(&1) != "")),
        do: [],
        else: [non_goals: "must contain non-blank strings"]
    end)
  end

  defp validate_execution_policy(changeset) do
    validate_change(changeset, :execution_policy, fn :execution_policy, policy ->
      execution_policy_errors(policy)
    end)
  end

  defp execution_policy_errors(policy) when is_map(policy) do
    errors = []

    errors =
      if MapSet.new(Map.keys(policy)) == MapSet.new(@execution_policy_keys) do
        errors
      else
        [{:execution_policy, "must contain exactly the v1 execution policy keys"} | errors]
      end

    errors =
      if Enum.all?(@positive_integer_keys, &positive_safe_integer?(Map.get(policy, &1))) do
        errors
      else
        [{:execution_policy, "must use positive safe integers for execution limits"} | errors]
      end

    errors =
      if nullable_microusd?(Map.get(policy, "budget_limit_microusd")) and
           nullable_microusd?(Map.get(policy, "per_run_cost_limit_microusd")) do
        errors
      else
        [{:execution_policy, "must use nullable non-negative signed 64-bit cost limits"} | errors]
      end

    errors =
      if is_boolean(Map.get(policy, "automatic_execution")) and
           is_boolean(Map.get(policy, "hard_cost_limit_required")) do
        errors
      else
        [{:execution_policy, "must use booleans for execution flags"} | errors]
      end

    errors =
      if Map.get(policy, "budget_mode") in ["soft", "strict"] and
           Map.get(policy, "final_acceptance") in ["operator", "deterministic"] do
        errors
      else
        [{:execution_policy, "contains an unsupported execution mode"} | errors]
      end

    errors =
      if uuid_array?(Map.get(policy, "allowed_runtime_ids")) and
           uuid_array?(Map.get(policy, "allowed_resource_ids")) and
           nonblank_string_array?(Map.get(policy, "allowed_model_profiles")) and
           nonblank_string_array?(Map.get(policy, "allowed_actions")) do
        errors
      else
        [{:execution_policy, "contains invalid allowed-value arrays"} | errors]
      end

    errors =
      if Map.get(policy, "automatic_execution") == true and
           is_nil(Map.get(policy, "budget_limit_microusd")) do
        [{:execution_policy, "automatic execution requires a total budget"} | errors]
      else
        errors
      end

    if Map.get(policy, "budget_mode") == "strict" and
         (is_nil(Map.get(policy, "per_run_cost_limit_microusd")) or
            Map.get(policy, "hard_cost_limit_required") != true) do
      [{:execution_policy, "strict execution requires a per-run ceiling and hard limit"} | errors]
    else
      errors
    end
  end

  defp execution_policy_errors(_policy), do: [execution_policy: "must be an object"]

  defp positive_safe_integer?(value), do: is_integer(value) and value >= 1 and value <= @max_safe_integer

  defp nullable_microusd?(nil), do: true
  defp nullable_microusd?(value), do: is_integer(value) and value >= 0 and value <= @max_microusd

  defp uuid_array?(values) when is_list(values), do: Enum.all?(values, &valid_uuid?/1)
  defp uuid_array?(_values), do: false

  defp nonblank_string_array?(values) when is_list(values), do: Enum.all?(values, &nonblank_string?/1)

  defp nonblank_string_array?(_values), do: false

  defp valid_uuid?(value) when is_binary(value), do: match?({:ok, _}, Ecto.UUID.cast(value))
  defp valid_uuid?(_value), do: false

  defp nonblank_string?(value) when is_binary(value), do: String.trim(value) != ""
  defp nonblank_string?(_value), do: false

  defp trim(value) when is_binary(value), do: String.trim(value)
  defp trim(value), do: value
end

defmodule SymmetryControl.Goals.WorkDependency do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  alias SymmetryControl.Goals.ChangesetValidators
  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Workspaces.WorkItem

  @primary_key false
  @foreign_key_type :binary_id
  schema "work_dependencies" do
    belongs_to(:goal, Goal)
    belongs_to(:work_item, WorkItem, primary_key: true)
    belongs_to(:depends_on, WorkItem, primary_key: true)

    timestamps(type: :utc_datetime_usec, updated_at: false)
  end

  def changeset(dependency, attrs) do
    dependency
    |> cast(attrs, [:goal_id, :work_item_id, :depends_on_id])
    |> validate_required([:goal_id, :work_item_id, :depends_on_id])
    |> validate_distinct_items()
    |> assoc_constraint(:goal)
    |> foreign_key_constraint(:work_item_id, name: :work_dependencies_work_item_ownership_fkey)
    |> foreign_key_constraint(:depends_on_id, name: :work_dependencies_depends_on_ownership_fkey)
    |> check_constraint(:depends_on_id, name: :work_dependencies_distinct_items)
  end

  def immutable_changeset(dependency, attrs) do
    dependency
    |> change()
    |> cast(attrs, [:goal_id, :work_item_id, :depends_on_id])
    |> ChangesetValidators.reject_changes("work dependency")
  end

  defp validate_distinct_items(changeset) do
    if get_field(changeset, :work_item_id) == get_field(changeset, :depends_on_id) do
      add_error(changeset, :depends_on_id, "must differ from work item")
    else
      changeset
    end
  end
end

defmodule SymmetryControl.Goals.ContextSnapshot do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  alias SymmetryControl.Goals.ChangesetValidators
  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Workspaces.WorkItem

  @primary_key {:id, :binary_id, autogenerate: true}
  @foreign_key_type :binary_id
  schema "context_snapshots" do
    belongs_to(:goal, Goal)
    belongs_to(:work_item, WorkItem)
    field(:goal_revision, :integer)
    field(:schema_version, :integer)
    field(:content_hash, :binary)
    field(:payload, :map)

    timestamps(type: :utc_datetime_usec, updated_at: false)
  end

  def changeset(snapshot, attrs) do
    snapshot
    |> cast(attrs, [
      :goal_id,
      :goal_revision,
      :work_item_id,
      :schema_version,
      :content_hash,
      :payload
    ])
    |> validate_required([
      :goal_id,
      :goal_revision,
      :schema_version,
      :content_hash,
      :payload
    ])
    |> validate_number(:goal_revision, greater_than: 0)
    |> validate_number(:schema_version, greater_than: 0)
    |> ChangesetValidators.validate_digest(:content_hash)
    |> ChangesetValidators.validate_map(:payload)
    |> foreign_key_constraint(:goal_id, name: :context_snapshots_goal_revision_fkey)
    |> foreign_key_constraint(:work_item_id, name: :context_snapshots_work_item_ownership_fkey)
    |> check_constraint(:schema_version, name: :context_snapshots_schema_version_positive)
    |> check_constraint(:content_hash, name: :context_snapshots_content_hash_size)
    |> check_constraint(:payload, name: :context_snapshots_payload_object)
  end

  def immutable_changeset(snapshot, attrs) do
    snapshot
    |> change()
    |> cast(attrs, [
      :goal_id,
      :goal_revision,
      :work_item_id,
      :schema_version,
      :content_hash,
      :payload
    ])
    |> ChangesetValidators.reject_changes("context snapshot")
  end
end
