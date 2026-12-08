defmodule SymmetryControl.Integrations.ProviderAccess.Policy do
  @moduledoc false

  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Integrations.ChangeAction
  alias SymmetryControl.Integrations.ProviderActionIntent
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo
  alias SymmetryControl.Workspaces.ProjectResource
  alias SymmetryControl.Workspaces.WorkItem

  @active_states ["claimed", "running", "waiting_for_input"]
  @change_operations ["change.upsert", "change.update"]
  @all_operations ["resource.sync" | @change_operations]

  def all_operations, do: @all_operations
  def change_operation?(operation), do: operation in @change_operations

  def validate_goal_claim_authority(goal, revision, task, work_item, claim_scope) do
    allowed_operations =
      Map.new(claim_scope.resources, fn {resource, connection} ->
        {resource.id, goal_allowed_operations(revision, resource, connection, task)}
      end)

    valid? =
      goal.state == "active" and
        goal.current_revision == revision.revision and
        goal.project_id == work_item.project_id and
        goal_task_membership_current?(goal, revision, task, work_item) and
        Enum.all?(claim_scope.resources, fn {resource, _connection} ->
          goal_resource_allowed?(revision, resource.id) and
            Map.get(allowed_operations, resource.id, []) != []
        end)

    if valid?, do: {:ok, allowed_operations}, else: {:error, :provider_access_unavailable}
  end

  def validate_goal_provider_authority!(context, operation) do
    if !goal_provider_authorized?(context, operation),
      do: Repo.rollback(:provider_access_unavailable)
  end

  def goal_provider_authorized?(%{goal: %Goal{} = goal} = context, operation) do
    goal_provider_authority_matches?(goal, context, operation, "active")
  end

  def goal_provider_authorized?(_context, _operation), do: true

  def unstarted_goal_recovery_status(%ProviderActionIntent{} = intent, %{goal: %Goal{} = goal} = context, operation) do
    cond do
      goal_provider_authorized?(context, operation) and
          persisted_intent_execution_live?(intent, context) ->
        :authorized

      not persisted_intent_execution_live?(intent, context) ->
        :ownership_lost

      goal_provider_authority_matches?(goal, context, operation, "paused") ->
        :paused

      true ->
        :revoked
    end
  end

  def unstarted_goal_recovery_status(_intent, _context, _operation), do: :authorized

  def persisted_intent_execution_live?(%ProviderActionIntent{} = intent, context) do
    live_execution?(intent_execution_claims(intent), context.run, context.task, context.runtime)
  end

  defp goal_provider_authority_matches?(goal, context, operation, expected_goal_state) do
    goal.state == expected_goal_state and
      context.project.status == "active" and
      goal.current_revision == context.revision.revision and
      goal.project_id == context.project.id and
      goal_task_membership_current?(goal, context.revision, context.task, context.work_item) and
      goal_resource_allowed?(context.revision, context.resource.id) and
      operation in goal_allowed_operations(
        context.revision,
        context.resource,
        context.connection,
        context.task
      )
  end

  defp intent_execution_claims(%ProviderActionIntent{} = intent) do
    %{
      "run" => intent.run_id,
      "task" => intent.task_id,
      "runtime" => intent.runtime_id,
      "runtime_epoch" => intent.runtime_epoch,
      "generation" => intent.generation,
      "claim" => intent.claim_id
    }
  end

  # A cancelled or superseded Goal may no longer authorize a new effect, but a
  # previously dispatched unknown intent still needs a bounded readback of its
  # immutable original target.
  def validate_goal_readback_target!(intent, context) do
    if !goal_readback_target_valid?(intent, context), do: Repo.rollback(:ownership_lost)
  end

  defp goal_readback_target_valid?(intent, context) do
    context.goal.project_id == intent.project_id and
      context.task.id == intent.task_id and
      context.task.goal_id == context.goal.id and
      context.work_item.id == intent.work_item_id and
      context.work_item.goal_id == context.goal.id and
      context.run.id == intent.run_id and
      context.run.task_id == intent.task_id and
      context.run.runtime_id == intent.runtime_id and
      context.run.generation == intent.generation and
      context.runtime.id == intent.runtime_id and
      context.resource.id == intent.resource_id and
      context.connection.id == intent.connection_id
  end

  def validate_public_goal_execution_binding!(context) do
    current? =
      context.task.goal_id == context.goal.id and
        context.task.goal_revision == context.goal.current_revision and
        context.work_item.goal_id == context.goal.id and
        context.work_item.admitted_revision == context.goal.current_revision

    if !current?, do: Repo.rollback(:ownership_lost)
  end

  def validate_live_execution!(claims, context) do
    valid? =
      context.project.status == "active" and
        live_execution?(claims, context.run, context.task, context.runtime)

    if !valid?, do: Repo.rollback(:ownership_lost)
  end

  def validate_persisted_intent_execution!(intent, context) do
    validate_live_execution!(intent_execution_claims(intent), context)
  end

  def validate_intent_claims!(intent, claims) do
    static? =
      intent.run_id == claims["run"] and
        intent.task_id == claims["task"] and
        intent.runtime_id == claims["runtime"] and
        intent.runtime_epoch == claims["runtime_epoch"] and
        intent.generation == claims["generation"] and
        intent.claim_id == claims["claim"]

    if !static?, do: Repo.rollback(:ownership_lost)
  end

  def live_execution?(claims, run, task, runtime) do
    run.task_id == claims["task"] and
      run.runtime_id == claims["runtime"] and
      runtime.status == "online" and
      runtime.agent_profile == task.agent_profile and
      runtime.workspace == task.workspace and
      capabilities_match?(runtime.capabilities, task.required_capabilities) and
      runtime.connection_epoch == claims["runtime_epoch"] and
      run.claimed_runtime_epoch == claims["runtime_epoch"] and
      run.generation == claims["generation"] and
      task.current_generation == claims["generation"] and
      task.attempt_generation == claims["generation"] and
      run.claim_id == claims["claim"] and
      run.state in @active_states and
      task.state in @active_states and
      not is_nil(run.lease_expires_at) and
      DateTime.after?(run.lease_expires_at, DateTime.utc_now())
  end

  def validate_bound_resource!(context) do
    provider_resource_ids =
      case provider_resource_ids(context.task) do
        {:ok, resource_ids} -> resource_ids
        {:error, reason} -> Repo.rollback(reason)
      end

    valid? =
      context.work_item.project_id == context.project.id and
        work_item_belongs_to_task?(context.work_item, context.task) and
        context.resource.project_id == context.project.id and
        context.resource.connection_id == context.connection.id and
        context.resource.id in bound_resource_ids(context.work_item) and
        context.resource.id in provider_resource_ids

    if !valid?, do: Repo.rollback(:forbidden)
  end

  def validate_operation!(operation, resource, connection, task) do
    case grant_operations(resource, connection, task) do
      {:ok, operations} ->
        if operation not in operations, do: Repo.rollback(:forbidden)

      {:error, reason} ->
        Repo.rollback(reason)
    end
  end

  # The Goal authority a claim and an unstarted-intent recovery re-run against
  # the rows they locked, in one order.
  def validate_goal_dispatch!(intent, context) do
    validate_persisted_intent_execution!(intent, context)
    validate_bound_resource!(context)
    validate_operation!(intent.operation, context.resource, context.connection, context.task)
    validate_goal_provider_authority!(context, intent.operation)
  end

  # The provider call has already occurred. Projection is allowed only while
  # the original execution fence and the current Goal authority still agree.
  def projection_authorized?(intent, context) do
    persisted_intent_execution_live?(intent, context) and
      bound_resource?(context) and
      operation_allowed?(intent.operation, context.resource, context.connection, context.task) and
      (not Map.has_key?(context, :goal) or
         (goal_readback_target_valid?(intent, context) and
            goal_provider_authorized?(context, intent.operation)))
  end

  def authorized_context(context, intent) do
    Map.merge(context, %{
      intent: intent,
      connection: authorized_connection(context.connection, intent.resource_kind, intent),
      resource: authorized_resource(context.resource, intent),
      work_item: authorized_work_item(context.work_item, intent)
    })
  end

  def immutable_readback_context(context, intent) do
    Map.merge(context, %{
      intent: intent,
      connection: immutable_readback_connection(context.connection, intent),
      resource: authorized_resource(context.resource, intent)
    })
  end

  def goal_task_membership_current?(goal, revision, task, work_item) do
    task_work_item_membership(task) == :durable and
      task.goal_id == goal.id and
      task.goal_revision == revision.revision and
      task.work_item_id == work_item.id and
      work_item.goal_id == goal.id and
      work_item.admitted_revision == revision.revision
  end

  # Goal tasks retain durable WorkItem membership. Goal-less tasks continue to
  # use the v1 current-task pointer until their data is migrated.
  def task_work_item(%Task{} = task) do
    case task_work_item_membership(task) do
      :durable ->
        case Repo.get(WorkItem, Map.get(task, :work_item_id)) do
          %WorkItem{} = work_item ->
            if WorkItem.goal_managed?(work_item), do: work_item

          _missing ->
            nil
        end

      :legacy ->
        Repo.get_by(WorkItem, orchestration_task_id: task.id)
    end
  end

  def task_work_item_membership(task) do
    if is_binary(Map.get(task, :work_item_id)) and
         is_binary(Map.get(task, :goal_id)) and
         is_integer(Map.get(task, :goal_revision)) and
         is_binary(Map.get(task, :context_snapshot_id)) and
         is_binary(Map.get(task, :admission_key)) and
         is_integer(Map.get(task, :max_run_attempts)),
       do: :durable,
       else: :legacy
  end

  def work_item_belongs_to_task?(work_item, %{task_id: task_id, work_item_id: work_item_id, membership: membership}) do
    case membership do
      :durable -> work_item.id == work_item_id and WorkItem.goal_managed?(work_item)
      :legacy -> work_item.orchestration_task_id == task_id
    end
  end

  def work_item_belongs_to_task?(work_item, %Task{} = task) do
    case task_work_item_membership(task) do
      :durable ->
        work_item.id == Map.get(task, :work_item_id) and WorkItem.goal_managed?(work_item)

      :legacy ->
        work_item.orchestration_task_id == task.id
    end
  end

  def build_grants(connected, task, allowed_operations) do
    connected
    |> Enum.reduce_while({:ok, []}, fn {resource, connection}, {:ok, grants} ->
      case grant_operations(resource, connection, task) do
        {:ok, operations} ->
          operations = restrict_operations(operations, resource.id, allowed_operations)

          if operations == [] do
            {:halt, {:error, :provider_access_unavailable}}
          else
            grant = %{
              resource_id: resource.id,
              provider: connection.provider,
              kind: resource.kind,
              operations: operations
            }

            {:cont, {:ok, [grant | grants]}}
          end

        {:error, reason} ->
          {:halt, {:error, reason}}
      end
    end)
    |> case do
      {:ok, grants} -> {:ok, Enum.reverse(grants)}
      error -> error
    end
  end

  defp grant_operations(%ProjectResource{kind: "work_tracking"}, connection, _task) do
    require_grant(connection, "work_items", ["resource.sync"])
  end

  defp grant_operations(%ProjectResource{kind: "ci"}, connection, _task) do
    require_grant(connection, "ci", ["resource.sync"])
  end

  defp grant_operations(%ProjectResource{kind: "repository"} = resource, connection, task) do
    cond do
      "repositories" not in connection.capabilities ->
        {:error, :provider_access_unavailable}

      goal_managed_task?(task) ->
        case frozen_goal_provider_scope(task) do
          {:ok, scope} ->
            with {:ok, frozen_operations} <- frozen_goal_provider_operations(scope, resource.id),
                 true <-
                   "changes" in connection.capabilities or
                     Enum.all?(frozen_operations, &(&1 == "resource.sync")) do
              {:ok,
               if("changes" in connection.capabilities,
                 do: ["resource.sync" | @change_operations],
                 else: ["resource.sync"]
               )}
            else
              _invalid -> {:error, :provider_access_unavailable}
            end

          {:error, reason} ->
            {:error, reason}
        end

      "changes" in connection.capabilities ->
        case change_scope(task) do
          {:ok, _source, _target} -> {:ok, ["resource.sync" | @change_operations]}
          :error -> {:error, :provider_access_unavailable}
        end

      change_scope_configured?(task) ->
        {:error, :provider_access_unavailable}

      true ->
        {:ok, ["resource.sync"]}
    end
  end

  defp grant_operations(_resource, _connection, _task), do: {:error, :provider_access_unavailable}

  def change_scope(task) do
    if goal_managed_task?(task),
      do: frozen_goal_change_scope(task),
      else: legacy_change_scope(task)
  end

  def task_input(%Task{input: input}) when is_map(input), do: input
  def task_input(_task), do: %{}

  def provider_access_required?(%Task{required_capabilities: capabilities}) when is_map(capabilities),
    do: capabilities["provider_access"] == true or capabilities[:provider_access] == true

  def provider_access_required?(_task), do: false

  def provider_resource_ids(task) do
    if goal_managed_task?(task) do
      with {:ok, scope} <- frozen_goal_provider_scope(task), do: {:ok, scope.resource_ids}
    else
      legacy_provider_resource_ids(task)
    end
  end

  def goal_managed_task?(%Task{goal_id: goal_id}) when is_binary(goal_id), do: true
  def goal_managed_task?(_task), do: false

  def frozen_goal_provider_scope(task) do
    case task_input(task)["provider_scope"] do
      %{
        "resource_ids" => resource_ids,
        "operations_by_resource" => operations_by_resource,
        "change_target" => change_target
      }
      when is_list(resource_ids) and is_map(operations_by_resource) ->
        with true <- resource_ids != [] and Enum.all?(resource_ids, &valid_uuid?/1),
             true <- length(resource_ids) == length(Enum.uniq(resource_ids)),
             true <-
               MapSet.equal?(
                 MapSet.new(resource_ids),
                 MapSet.new(Map.keys(operations_by_resource))
               ),
             {:ok, operations_by_resource} <-
               normalize_frozen_goal_provider_operations(resource_ids, operations_by_resource),
             {:ok, change_target} <-
               validate_frozen_goal_change_target(operations_by_resource, change_target) do
          {:ok,
           %{
             resource_ids: resource_ids,
             operations_by_resource: operations_by_resource,
             change_target: change_target
           }}
        else
          _invalid -> {:error, :provider_access_unavailable}
        end

      _invalid ->
        {:error, :provider_access_unavailable}
    end
  end

  def bound_resource_ids(work_item) do
    [
      work_item.external_work_item_resource_id,
      work_item.repository_resource_id,
      work_item.ci_resource_id
    ]
    |> Enum.reject(&is_nil/1)
    |> Enum.uniq()
  end

  def normalize_json(%DateTime{} = value), do: DateTime.to_iso8601(value)

  def normalize_json(value) when is_map(value) do
    Map.new(value, fn {key, nested} -> {to_string(key), normalize_json(nested)} end)
  end

  def normalize_json(value) when is_list(value), do: Enum.map(value, &normalize_json/1)
  def normalize_json(value), do: value

  def present(value) when is_binary(value) do
    case String.trim(value) do
      "" -> nil
      trimmed -> trimmed
    end
  end

  def present(_value), do: nil

  def valid_uuid?(value) when is_binary(value), do: match?({:ok, _}, Ecto.UUID.cast(value))
  def valid_uuid?(_), do: false

  def now, do: DateTime.truncate(DateTime.utc_now(), :microsecond)

  def stored_failure(%{"code" => code}) do
    case code do
      "invalid_request" -> :invalid_request
      "unauthenticated" -> :unauthenticated
      "forbidden" -> :forbidden
      "not_found" -> :not_found
      "idempotency_conflict" -> :idempotency_conflict
      "ownership_lost" -> :ownership_lost
      "stale" -> :stale
      "state_conflict" -> :state_conflict
      "not_connected" -> :not_connected
      "provider_unauthorized" -> :provider_unauthorized
      "provider_failure" -> :provider_failure
      "capability_not_granted" -> :capability_not_granted
      "provider_access_unavailable" -> :provider_access_unavailable
      _code -> :provider_failure
    end
  end

  def stored_failure(_failure), do: :provider_failure

  defp authorized_connection(connection, kind, intent) do
    required =
      case {kind, intent.operation} do
        {"repository", operation} when operation in @change_operations ->
          ["repositories", "changes"]

        {"repository", _operation} ->
          ["repositories"]

        {"work_tracking", _operation} ->
          ["work_items"]

        {"ci", _operation} ->
          ["ci"]
      end

    %{
      connection
      | provider: intent.provider,
        account_ref: intent.account_ref,
        capabilities: Enum.uniq(connection.capabilities ++ required),
        lock_version: intent.connection_lock_version
    }
  end

  defp authorized_resource(resource, intent) do
    %{
      resource
      | connection_id: intent.connection_id,
        provider: intent.provider,
        kind: intent.resource_kind,
        external_ref: intent.resource_external_ref,
        lock_version: intent.resource_lock_version
    }
  end

  defp authorized_work_item(work_item, %{operation: "change.update"} = intent) do
    %{
      work_item
      | repository_resource_id: intent.resource_id,
        external_pull_request_url: intent.input["pull_request_url"],
        lock_version: intent.work_item_lock_version
    }
  end

  defp authorized_work_item(work_item, intent) do
    %{
      work_item
      | repository_resource_id: intent.resource_id,
        lock_version: intent.work_item_lock_version
    }
  end

  defp immutable_readback_connection(connection, intent) do
    %{
      connection
      | provider: intent.provider,
        account_ref: intent.account_ref,
        capabilities: immutable_readback_capabilities(intent)
    }
  end

  defp immutable_readback_capabilities(%{resource_kind: "repository", operation: operation})
       when operation in @change_operations, do: ["repositories", "changes"]

  defp immutable_readback_capabilities(%{resource_kind: "repository"}), do: ["repositories"]
  defp immutable_readback_capabilities(%{resource_kind: "work_tracking"}), do: ["work_items"]
  defp immutable_readback_capabilities(%{resource_kind: "ci"}), do: ["ci"]

  defp goal_allowed_operations(revision, resource, connection, task) do
    with {:ok, operations} <- grant_operations(resource, connection, task),
         {:ok, scope} <- frozen_goal_provider_scope(task),
         {:ok, frozen_operations} <- frozen_goal_provider_operations(scope, resource.id) do
      operations
      |> Enum.filter(&goal_action_allowed?(revision, &1))
      |> Enum.filter(&(&1 in frozen_operations))
    else
      _reason -> []
    end
  end

  defp goal_action_allowed?(revision, operation) do
    operation in goal_allowed_actions(revision.authority_policy) and
      operation in goal_allowed_actions(revision.execution_policy)
  end

  defp goal_allowed_actions(policy) when is_map(policy) do
    case Map.get(policy, "allowed_actions", Map.get(policy, :allowed_actions, [])) do
      actions when is_list(actions) -> actions
      _invalid -> []
    end
  end

  defp goal_allowed_actions(_policy), do: []

  defp goal_resource_allowed?(revision, resource_id) do
    case goal_allowed_resource_ids(revision) do
      [] -> true
      resource_ids when is_list(resource_ids) -> resource_id in resource_ids
      _invalid -> false
    end
  end

  defp goal_allowed_resource_ids(revision) do
    policy = revision.execution_policy || %{}

    case Map.get(policy, "allowed_resource_ids", Map.get(policy, :allowed_resource_ids, [])) do
      resource_ids when is_list(resource_ids) -> resource_ids
      _invalid -> nil
    end
  end

  defp capabilities_match?(available, required) when is_map(available) and is_map(required) do
    Enum.all?(required, fn {key, value} ->
      case Map.fetch(available, to_string(key)) do
        {:ok, available_value} ->
          capabilities_match?(available_value, value)

        :error ->
          case Map.fetch(available, key) do
            {:ok, available_value} -> capabilities_match?(available_value, value)
            :error -> false
          end
      end
    end)
  end

  defp capabilities_match?(available, required) when is_map(available) or is_map(required), do: false

  defp capabilities_match?(available, required), do: available == required

  defp bound_resource?(context) do
    case provider_resource_ids(context.task) do
      {:ok, provider_resource_ids} ->
        context.work_item.project_id == context.project.id and
          work_item_belongs_to_task?(context.work_item, context.task) and
          context.resource.project_id == context.project.id and
          context.resource.connection_id == context.connection.id and
          context.resource.id in bound_resource_ids(context.work_item) and
          context.resource.id in provider_resource_ids

      _reason ->
        false
    end
  end

  defp operation_allowed?(operation, resource, connection, task) do
    case grant_operations(resource, connection, task) do
      {:ok, operations} -> operation in operations
      {:error, _reason} -> false
    end
  end

  defp restrict_operations(operations, _resource_id, nil), do: operations

  defp restrict_operations(operations, resource_id, allowed_operations) when is_map(allowed_operations),
    do: Enum.filter(operations, &(&1 in Map.get(allowed_operations, resource_id, [])))

  defp require_grant(connection, capability, operations) do
    if capability in connection.capabilities,
      do: {:ok, operations},
      else: {:error, :provider_access_unavailable}
  end

  defp change_scope_configured?(task) do
    if goal_managed_task?(task) do
      case frozen_goal_provider_scope(task) do
        {:ok, scope} ->
          Enum.any?(scope.resource_ids, fn resource_id ->
            {:ok, operations} = frozen_goal_provider_operations(scope, resource_id)
            Enum.any?(operations, &(&1 in @change_operations))
          end)

        {:error, _reason} ->
          true
      end
    else
      legacy_change_scope_configured?(task)
    end
  end

  defp legacy_change_scope(task) do
    input = task_input(task)

    with source when is_binary(source) and source != "" <- present(input["source_branch"]),
         target when is_binary(target) and target != "" <- present(input["target_branch"]) do
      {:ok, source, target}
    else
      _ -> :error
    end
  end

  defp legacy_change_scope_configured?(task) do
    input = task_input(task)
    present(input["source_branch"]) != nil or present(input["target_branch"]) != nil
  end

  defp legacy_provider_resource_ids(task) do
    case task_input(task)["provider_resource_ids"] do
      resource_ids when is_list(resource_ids) and resource_ids != [] ->
        if Enum.all?(resource_ids, &valid_uuid?/1) and
             length(resource_ids) == length(Enum.uniq(resource_ids)),
           do: {:ok, resource_ids},
           else: {:error, :provider_access_unavailable}

      _resource_ids ->
        {:error, :provider_access_unavailable}
    end
  end

  defp normalize_frozen_goal_provider_operations(resource_ids, operations_by_resource) do
    Enum.reduce_while(resource_ids, {:ok, %{}}, fn resource_id, {:ok, normalized} ->
      case Map.fetch(operations_by_resource, resource_id) do
        {:ok, operations} when is_list(operations) and operations != [] ->
          if length(operations) == length(Enum.uniq(operations)) and
               Enum.all?(operations, &(&1 in @all_operations)) do
            {:cont, {:ok, Map.put(normalized, resource_id, operations)}}
          else
            {:halt, {:error, :provider_access_unavailable}}
          end

        _invalid ->
          {:halt, {:error, :provider_access_unavailable}}
      end
    end)
  end

  defp validate_frozen_goal_change_target(operations_by_resource, change_target) when is_map(operations_by_resource) do
    operations =
      operations_by_resource
      |> Map.values()
      |> List.flatten()
      |> Enum.uniq()

    validate_frozen_goal_change_target(operations, change_target)
  end

  defp validate_frozen_goal_change_target(["resource.sync"], nil), do: {:ok, nil}

  defp validate_frozen_goal_change_target(operations, %{
         "kind" => "branches",
         "source_branch" => source,
         "target_branch" => target
       })
       when is_binary(source) and is_binary(target) do
    if "change.upsert" in operations and Enum.all?(operations, &(&1 in @all_operations)) do
      with {:ok, source} <- frozen_goal_branch(source),
           {:ok, target} <- frozen_goal_branch(target),
           true <- source != target do
        {:ok, %{"kind" => "branches", "source_branch" => source, "target_branch" => target}}
      else
        _invalid -> {:error, :provider_access_unavailable}
      end
    else
      {:error, :provider_access_unavailable}
    end
  end

  defp validate_frozen_goal_change_target(operations, %{"kind" => "pull_request", "pull_request_url" => url})
       when is_binary(url) do
    if "change.update" in operations and "change.upsert" not in operations and
         Enum.all?(operations, &(&1 in @all_operations)) do
      if exact_present?(url) do
        {:ok, %{"kind" => "pull_request", "pull_request_url" => url}}
      else
        {:error, :provider_access_unavailable}
      end
    else
      {:error, :provider_access_unavailable}
    end
  end

  defp validate_frozen_goal_change_target(_operations, _change_target), do: {:error, :provider_access_unavailable}

  defp frozen_goal_branch(value) do
    case ChangeAction.normalize_branch(value) do
      {:ok, ^value} -> {:ok, value}
      _invalid -> {:error, :provider_access_unavailable}
    end
  end

  defp exact_present?(value), do: value != "" and value == String.trim(value)

  defp frozen_goal_provider_operations(scope, resource_id) do
    case Map.fetch(scope.operations_by_resource, resource_id) do
      {:ok, operations} -> {:ok, operations}
      :error -> {:error, :provider_access_unavailable}
    end
  end

  defp frozen_goal_change_scope(task) do
    case frozen_goal_provider_scope(task) do
      {:ok,
       %{
         change_target: %{
           "kind" => "branches",
           "source_branch" => source,
           "target_branch" => target
         }
       }} ->
        {:ok, source, target}

      _invalid ->
        :error
    end
  end
end
