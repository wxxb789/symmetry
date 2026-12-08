defmodule SymmetryControl.Goals.Commands.Envelope do
  @moduledoc false

  import SymmetryControl.Goals.ContractValidation, only: [validate_contract: 3]

  import SymmetryControl.Goals.Internal,
    only: [
      normalize_map: 1,
      nullable_microusd: 2,
      only_known_keys?: 2,
      optional_list: 3,
      required_map!: 2,
      required_map: 2,
      required_safe_positive_integer: 2,
      required_string!: 2,
      required_string: 2,
      required_uuid: 2,
      rollback: 1,
      value: 2,
      value: 3
    ]

  alias SymmetryControl.Goals.ContextAssembly
  alias SymmetryControl.Goals.PlanContracts

  @command_kinds [
    "activate",
    "pause",
    "resume",
    "cancel",
    "amend",
    "request_plan",
    "accept_plan",
    "request_decision",
    "resolve_decision",
    "admit_task",
    "add_dependency",
    "remove_dependency",
    "achieve"
  ]
  @default_max_parallel_tasks 1
  @default_max_run_attempts 2
  @max_safe_integer 9_007_199_254_740_991
  @max_microusd 9_223_372_036_854_775_807

  def valid_actor(actor_ref) do
    if is_binary(actor_ref) and String.trim(actor_ref) != "",
      do: :ok,
      else: {:error, :invalid_request}
  end

  def validate_goal_contract(kind, document, opts) do
    case validate_contract(kind, document, opts) do
      :ok -> :ok
      {:error, reason} -> {:error, {:invalid_contract, reason}}
    end
  end

  def parse_create_envelope(attrs) do
    with true <-
           only_known_keys?(attrs, ["schema_version", "mutation_id", "title", "initial_revision"]),
         "symmetry.goal_create.v1" <- value(attrs, :schema_version),
         {:ok, mutation_id} <- required_uuid(attrs, :mutation_id),
         {:ok, title} <- required_string(attrs, :title),
         {:ok, initial_revision} <- required_map(attrs, :initial_revision) do
      {:ok, %{mutation_id: mutation_id, title: title, initial_revision: initial_revision}}
    else
      _ -> {:error, :invalid_request}
    end
  end

  def parse_command(command, opts) do
    allowed = [
      "schema_version",
      "mutation_id",
      "expected_version",
      "expected_revision",
      "kind",
      "payload"
    ]

    cond do
      not only_known_keys?(command, allowed) ->
        {:error, :invalid_request}

      match?({:ok, kind} when kind in @command_kinds, required_string(command, :kind)) ->
        parse_known_command_envelope(command, opts)

      true ->
        {:error, :invalid_request}
    end
  end

  def valid_initial_revision(revision, opts) when is_map(revision) and is_list(opts) do
    with {:ok, _} <- required_string(revision, :objective),
         {:ok, non_goals} <- optional_list(revision, :non_goals, []),
         true <- Enum.all?(non_goals, &(is_binary(&1) and String.trim(&1) != "")),
         {:ok, acceptance} <- required_map(revision, :acceptance_contract),
         true <- is_map(value(revision, :authority_policy, %{})),
         true <- is_map(value(revision, :execution_policy, %{})),
         true <- is_map(value(revision, :context_manifest, %{})),
         {:ok, _} <- required_string(revision, :reason),
         true <- PlanContracts.valid_acceptance_contract?(acceptance),
         :ok <- PlanContracts.immutable_acceptance_contracts_valid?([acceptance], opts) do
      :ok
    else
      {:error, reason} -> {:error, reason}
      _ -> {:error, :invalid_request}
    end
  end

  def valid_initial_revision(_, _), do: {:error, :invalid_request}

  def revision_attrs(goal_id, revision, contract, actor_ref) do
    authority_policy =
      contract
      |> value(:authority_policy, %{})
      |> ContextAssembly.canonical_authority_policy()

    context_manifest =
      contract
      |> value(:context_manifest, %{})
      |> ContextAssembly.canonical_context_manifest()

    %{
      goal_id: goal_id,
      revision: revision,
      objective: required_string!(contract, :objective),
      non_goals: value(contract, :non_goals, []),
      acceptance_contract: required_map!(contract, :acceptance_contract),
      authority_policy: authority_policy,
      execution_policy: normalized_policy(value(contract, :execution_policy, %{})),
      context_manifest: context_manifest,
      reason: required_string!(contract, :reason),
      actor_ref: actor_ref
    }
  end

  def goal_revision_wire(attrs, inserted_at) do
    execution_policy =
      attrs.execution_policy
      |> stringify_policy_microusd("budget_limit_microusd")
      |> stringify_policy_microusd("per_run_cost_limit_microusd")

    %{
      "schema_version" => "symmetry.goal_revision.v1",
      "goal_id" => attrs.goal_id,
      "revision" => attrs.revision,
      "objective" => attrs.objective,
      "non_goals" => attrs.non_goals,
      "acceptance_contract" => attrs.acceptance_contract,
      "authority_policy" => attrs.authority_policy,
      "execution_policy" => execution_policy,
      "context_manifest" => attrs.context_manifest,
      "reason" => attrs.reason,
      "actor_ref" => attrs.actor_ref,
      "inserted_at" => DateTime.to_iso8601(inserted_at)
    }
  end

  defp stringify_policy_microusd(execution_policy, key) do
    case execution_policy[key] do
      amount when is_integer(amount) ->
        Map.put(execution_policy, key, Integer.to_string(amount))

      _ ->
        execution_policy
    end
  end

  defp normalized_policy(policy) do
    policy = normalize_map(policy)

    budget_limit = policy_microusd!(value(policy, "budget_limit_microusd"))
    per_run_cost_limit = policy_microusd!(value(policy, "per_run_cost_limit_microusd"))
    budget_mode = value(policy, "budget_mode", "soft")

    hard_cost_limit_required =
      case value(policy, "hard_cost_limit_required", budget_mode == "strict") do
        flag when is_boolean(flag) -> flag
        _ -> rollback(:invalid_request)
      end

    normalized =
      policy
      |> Map.put_new("automatic_execution", false)
      |> Map.put_new("max_parallel_tasks", @default_max_parallel_tasks)
      |> Map.put_new("max_task_admissions", 1)
      |> Map.put_new("max_run_attempts_per_task", @default_max_run_attempts)
      |> Map.put("budget_limit_microusd", budget_limit)
      |> Map.put("per_run_cost_limit_microusd", per_run_cost_limit)
      |> Map.put("budget_mode", budget_mode)
      |> Map.put("hard_cost_limit_required", hard_cost_limit_required)
      |> Map.put_new("allowed_runtime_ids", [])
      |> Map.put_new("final_acceptance", "operator")
      |> Map.put_new("allowed_actions", [])
      |> Map.put_new("allowed_resource_ids", [])
      |> Map.put_new("allowed_model_profiles", [])

    validate_execution_policy!(normalized)
    normalized
  end

  defp policy_microusd!(nil), do: nil

  defp policy_microusd!(amount) when is_binary(amount) do
    case nullable_microusd(%{"value" => amount}, "value") do
      {:ok, parsed} -> parsed
      {:error, reason} -> rollback(reason)
    end
  end

  defp policy_microusd!(amount) when is_integer(amount) and amount >= 0 and amount <= @max_microusd, do: amount

  defp policy_microusd!(_amount), do: rollback(:invalid_request)

  defp parse_known_command_envelope(command, opts) do
    with "symmetry.goal_command.v1" <- value(command, :schema_version),
         {:ok, mutation_id} <- required_uuid(command, :mutation_id),
         {:ok, expected_version} <- required_safe_nonnegative_integer(command, :expected_version),
         {:ok, expected_revision} <- required_safe_positive_integer(command, :expected_revision),
         {:ok, kind} <- required_string(command, :kind),
         true <- kind in @command_kinds,
         {:ok, payload} <- required_map(command, :payload),
         payload = canonical_command_payload(kind, payload),
         true <- valid_command_payload?(kind, payload) do
      {:ok,
       %{
         mutation_id: mutation_id,
         expected_version: expected_version,
         expected_revision: expected_revision,
         kind: kind,
         payload: payload,
         document: command
       }}
    else
      _ ->
        case validate_goal_contract(:goal_command, command, opts) do
          :ok -> {:error, :invalid_request}
          {:error, reason} -> {:error, reason}
        end
    end
  end

  defp valid_command_payload?("activate", payload), do: only_known_keys?(payload, ["approved_revision"])

  defp valid_command_payload?(kind, payload) when kind in ["pause", "resume", "cancel"],
    do: only_known_keys?(payload, ["reason"])

  defp valid_command_payload?("amend", payload), do: only_known_keys?(payload, ["revision_contract", "reason"])

  defp valid_command_payload?("request_plan", payload) do
    only_known_keys?(payload, [
      "model_profile",
      "repository_resource_id",
      "subject",
      "session_mode",
      "requested_session_id",
      "handoff_source_run_id"
    ])
  end

  defp valid_command_payload?("accept_plan", payload),
    do: only_known_keys?(payload, ["proposal", "proposal_hash", "decision_id"])

  defp valid_command_payload?("request_decision", payload) do
    only_known_keys?(payload, [
      "kind",
      "question",
      "options",
      "work_item_id",
      "subject_hash",
      "depends_on_id",
      "dependency_operation",
      "proposal",
      "expires_at"
    ])
  end

  defp valid_command_payload?("resolve_decision", payload) do
    only_known_keys?(payload, [
      "decision_id",
      "expected_decision_version",
      "option_id",
      "comment"
    ])
  end

  defp valid_command_payload?("admit_task", payload) do
    only_known_keys?(payload, [
      "work_item_id",
      "purpose",
      "model_profile",
      "session_mode",
      "requested_session_id",
      "handoff_source_run_id",
      "validation_of_task_id"
    ])
  end

  defp valid_command_payload?(kind, payload) when kind in ["add_dependency", "remove_dependency"],
    do: only_known_keys?(payload, ["work_item_id", "depends_on_id", "decision_id"])

  defp valid_command_payload?("achieve", payload) do
    only_known_keys?(payload, [
      "subject",
      "integration_work_item_id",
      "evidence_ids",
      "decision_id"
    ])
  end

  defp valid_command_payload?(_, _payload), do: false

  defp canonical_command_payload("accept_plan", payload) do
    Map.update(payload, "proposal", nil, &PlanContracts.canonical_plan_proposal/1)
  end

  defp canonical_command_payload("request_decision", payload) do
    if value(payload, :kind) == "plan" do
      Map.update(payload, "proposal", nil, &PlanContracts.canonical_plan_proposal/1)
    else
      payload
    end
  end

  defp canonical_command_payload(_kind, payload), do: payload

  defp required_nonnegative_integer(map, key) do
    case value(map, key) do
      number when is_integer(number) and number >= 0 -> {:ok, number}
      _ -> {:error, :invalid_request}
    end
  end

  defp required_safe_nonnegative_integer(map, key) do
    with {:ok, number} <- required_nonnegative_integer(map, key),
         true <- number <= @max_safe_integer do
      {:ok, number}
    else
      _ -> {:error, :invalid_request}
    end
  end

  defp validate_execution_policy!(policy) do
    validate_positive_policy_bounds!(policy)
    budget_limit = validate_optional_microusd!(value(policy, "budget_limit_microusd"))
    per_run_cost_limit = validate_optional_microusd!(value(policy, "per_run_cost_limit_microusd"))
    validate_budget_mode!(policy, per_run_cost_limit)
    validate_automatic_execution!(policy, budget_limit)
  end

  defp validate_positive_policy_bounds!(policy) do
    Enum.each(["max_parallel_tasks", "max_task_admissions", "max_run_attempts_per_task"], fn key ->
      bound = value(policy, key)

      if !(is_integer(bound) and bound > 0 and bound <= @max_safe_integer) do
        rollback(:invalid_request)
      end
    end)
  end

  defp validate_optional_microusd!(nil), do: nil

  defp validate_optional_microusd!(amount) when is_integer(amount) and amount >= 0 and amount <= @max_microusd, do: amount

  defp validate_optional_microusd!(_amount), do: rollback(:invalid_request)

  defp validate_budget_mode!(policy, per_run_cost_limit) do
    case value(policy, "budget_mode") do
      "soft" ->
        :ok

      "strict" ->
        if is_nil(per_run_cost_limit) or value(policy, "hard_cost_limit_required") != true do
          rollback(:strict_budget_requires_reservation)
        end

      _ ->
        rollback(:invalid_request)
    end
  end

  defp validate_automatic_execution!(policy, budget_limit) do
    automatic = value(policy, "automatic_execution")
    if !is_boolean(automatic), do: rollback(:invalid_request)
    if automatic and is_nil(budget_limit), do: rollback(:automatic_budget_limit_required)
  end
end
