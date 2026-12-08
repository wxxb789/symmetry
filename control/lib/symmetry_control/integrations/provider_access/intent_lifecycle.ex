defmodule SymmetryControl.Integrations.ProviderAccess.IntentLifecycle do
  @moduledoc false

  import Ecto.Query

  alias SymmetryControl.Integrations.ProviderAccess.IntentContext
  alias SymmetryControl.Integrations.ProviderAccess.IntentReconciliation
  alias SymmetryControl.Integrations.ProviderAccess.Policy
  alias SymmetryControl.Integrations.ProviderActionIntent
  alias SymmetryControl.Integrations.Providers.GitHub
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Runtime
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo
  alias SymmetryControl.RequestHash
  alias SymmetryControl.Workspaces.WorkItem

  def execute_dispatch_job(
        {:request, {claims, action_id, resource_id, operation, caller_input, request_hash, request_body}},
        with_lock
      ) do
    request =
      {claims, action_id, resource_id, operation, caller_input, request_hash, request_body}

    case accept_intent(
           claims,
           action_id,
           resource_id,
           operation,
           caller_input,
           request_hash,
           request_body
         ) do
      {:ok, {:execute, context}} ->
        with_lock.(context.intent.id, fn ->
          claim_and_execute(context, context.intent.request_hash)
        end)

      {:ok, {:readback, context}} ->
        with_lock.(context.intent.id, fn ->
          IntentReconciliation.reconcile_unknown_intent(context)
        end)

      {:ok, {:recover, intent_id}} ->
        case with_lock.(intent_id, fn ->
               recover_and_retry(intent_id, request)
             end) do
          {:error, :state_conflict} ->
            active_dispatch_conflict(claims, intent_id, request_body)

          result ->
            result
        end

      {:ok, {:replay, result}} ->
        {:ok, result}

      {:ok, {:failed, reason}} ->
        {:error, reason}

      {:error, reason} ->
        {:error, reason}
    end
  end

  def execute_dispatch_job({:recover, intent_id}, with_lock) do
    with_lock.(intent_id, fn ->
      IntentReconciliation.recover_dispatch(intent_id)
    end)
  end

  defp accept_intent(claims, action_id, resource_id, operation, caller_input, request_hash, request_body) do
    Repo.transaction(fn ->
      case find_intent(claims["run"], action_id) do
        %ProviderActionIntent{} = intent ->
          existing_intent_decision(intent, request_hash, request_body, claims)

        nil ->
          context = lock_new_intent_context(claims, resource_id)

          case lock_intent(claims["run"], action_id) do
            %ProviderActionIntent{} = intent ->
              existing_intent_decision(intent, request_hash, request_body, claims)

            nil ->
              accept_new_intent(
                context,
                claims,
                action_id,
                operation,
                caller_input,
                request_hash
              )
          end
      end
    end)
  end

  defp existing_intent_decision(intent, request_hash, request_body, claims) do
    if !RequestHash.matches?(intent.request_hash, intent.request_hash_version, request_body),
      do: Repo.rollback(:idempotency_conflict)

    case intent.state do
      "accepted" ->
        resume_accepted_intent(intent, request_hash, request_body, claims)

      "executing" ->
        recover_executing_intent(intent, request_hash, request_body, claims)

      "unknown" ->
        retry_unknown_intent(intent, request_hash, request_body, claims)

      _state ->
        intent |> lock_existing_intent(request_body, claims) |> completed_intent_decision()
    end
  end

  defp recover_executing_intent(intent, _request_hash, request_body, claims) do
    context = IntentContext.lock_intent_context(intent)
    Policy.validate_intent_claims!(intent, claims)
    intent = IntentContext.lock_record(ProviderActionIntent, intent.id) || Repo.rollback(:not_found)

    if !RequestHash.matches?(intent.request_hash, intent.request_hash_version, request_body),
      do: Repo.rollback(:idempotency_conflict)

    Policy.validate_intent_claims!(intent, claims)

    if IntentContext.goal_managed_intent?(intent) do
      Policy.validate_public_goal_execution_binding!(context)
      Policy.validate_live_execution!(claims, context)
      Policy.validate_bound_resource!(context)
      Policy.validate_operation!(intent.operation, context.resource, context.connection, context.task)
      Policy.validate_goal_provider_authority!(context, intent.operation)
    end

    case intent.state do
      "executing" -> {:recover, intent.id}
      _state -> Repo.rollback(:state_conflict)
    end
  end

  defp completed_intent_decision(intent) do
    case intent.state do
      "succeeded" -> {:replay, intent.result}
      "failed" -> {:failed, Policy.stored_failure(intent.failure)}
      "accepted" -> Repo.rollback(:state_conflict)
      "executing" -> Repo.rollback(:state_conflict)
      "unknown" -> Repo.rollback(:state_conflict)
    end
  end

  defp resume_accepted_intent(intent, _request_hash, request_body, claims) do
    context = IntentContext.lock_intent_context(intent)
    Policy.validate_intent_claims!(intent, claims)

    intent = IntentContext.lock_record(ProviderActionIntent, intent.id) || Repo.rollback(:not_found)

    if !RequestHash.matches?(intent.request_hash, intent.request_hash_version, request_body),
      do: Repo.rollback(:idempotency_conflict)

    case intent.state do
      "accepted" ->
        if IntentContext.goal_managed_intent?(intent) and
             not Policy.persisted_intent_execution_live?(intent, context) do
          IntentReconciliation.fail_unstarted_goal_intent(intent, :ownership_lost)
          {:failed, :ownership_lost}
        else
          Policy.validate_live_execution!(claims, context)
          Policy.validate_bound_resource!(context)

          Policy.validate_operation!(
            intent.operation,
            context.resource,
            context.connection,
            context.task
          )

          Policy.validate_goal_provider_authority!(context, intent.operation)
          {:execute, Policy.authorized_context(context, intent)}
        end

      _state ->
        completed_intent_decision(intent)
    end
  end

  defp retry_unknown_intent(intent, _request_hash, request_body, claims) do
    context = IntentContext.lock_intent_context(intent)
    Policy.validate_intent_claims!(intent, claims)

    intent = IntentContext.lock_record(ProviderActionIntent, intent.id) || Repo.rollback(:not_found)

    if !RequestHash.matches?(intent.request_hash, intent.request_hash_version, request_body),
      do: Repo.rollback(:idempotency_conflict)

    if IntentContext.goal_managed_intent?(intent) do
      Policy.validate_goal_readback_target!(intent, context)
      Policy.validate_public_goal_execution_binding!(context)
      Policy.validate_live_execution!(claims, context)
      Policy.validate_bound_resource!(context)

      Policy.validate_operation!(
        intent.operation,
        context.resource,
        context.connection,
        context.task
      )

      Policy.validate_goal_provider_authority!(context, intent.operation)

      case intent.state do
        "unknown" -> {:readback, Policy.immutable_readback_context(context, intent)}
        _state -> completed_intent_decision(intent)
      end
    else
      Policy.validate_live_execution!(claims, context)
      Policy.validate_bound_resource!(context)
      Policy.validate_operation!(intent.operation, context.resource, context.connection, context.task)
      Policy.validate_goal_provider_authority!(context, intent.operation)

      case intent.state do
        "unknown" ->
          case intent |> ProviderActionIntent.retry_changeset() |> Repo.update() do
            {:ok, accepted} -> {:execute, Policy.authorized_context(context, accepted)}
            {:error, reason} -> Repo.rollback(reason)
          end

        _state ->
          completed_intent_decision(intent)
      end
    end
  end

  defp accept_new_intent(context, claims, action_id, operation, caller_input, {request_hash, request_hash_version}) do
    Policy.validate_live_execution!(claims, context)
    Policy.validate_bound_resource!(context)

    scoped_input = scoped_input!(operation, caller_input, context)
    Policy.validate_operation!(operation, context.resource, context.connection, context.task)
    Policy.validate_goal_provider_authority!(context, operation)

    if lock_active_resource_intent(context.run.id, context.resource.id),
      do: Repo.rollback(:state_conflict)

    attrs = %{
      run_id: context.run.id,
      task_id: context.task.id,
      runtime_id: context.runtime.id,
      project_id: context.project.id,
      work_item_id: context.work_item.id,
      resource_id: context.resource.id,
      connection_id: context.connection.id,
      action_id: action_id,
      runtime_epoch: claims["runtime_epoch"],
      generation: claims["generation"],
      claim_id: claims["claim"],
      operation: operation,
      request_hash: request_hash,
      request_hash_version: request_hash_version,
      input: scoped_input,
      action_binding: new_action_binding!(context, action_id, operation, scoped_input),
      state: "accepted",
      provider: context.connection.provider,
      account_ref: context.connection.account_ref,
      resource_kind: context.resource.kind,
      resource_external_ref: context.resource.external_ref,
      resource_lock_version: context.resource.lock_version,
      connection_lock_version: context.connection.lock_version,
      work_item_lock_version: context.work_item.lock_version
    }

    case %ProviderActionIntent{}
         |> ProviderActionIntent.accept_changeset(attrs)
         |> Repo.insert(log: false) do
      {:ok, intent} ->
        {:execute, Policy.authorized_context(context, intent)}

      {:error, reason} ->
        if Keyword.has_key?(reason.errors, :resource_id),
          do: Repo.rollback(:state_conflict),
          else: Repo.rollback(reason)
    end
  end

  defp new_action_binding!(context, action_id, operation, input) do
    if Policy.goal_managed_task?(context.task) and context.connection.provider == "github" and
         Policy.change_operation?(operation) do
      with {:ok, scope} <- Policy.frozen_goal_provider_scope(context.task),
           {:ok, binding} <-
             GitHub.action_binding(
               context.resource,
               action_id,
               Policy.task_input(context.task)["subject"],
               operation,
               input,
               scope.change_target,
               %{"run_id" => context.run.id, "task_id" => context.task.id}
             ) do
        binding
      else
        _unprovable -> Repo.rollback(:provider_access_unavailable)
      end
    end
  end

  defp lock_new_intent_context(claims, resource_id) do
    ids = locate_intent_context(claims) || Repo.rollback(:ownership_lost)
    expected = claim_ids(ids, claims, resource_id)

    case ids do
      %{goal_id: goal_id} when is_binary(goal_id) ->
        IntentContext.goal_lock(
          %{expected | goal_id: goal_id},
          Map.drop(expected, [:resource_id, :connection_id])
        )

      _legacy ->
        IntentContext.legacy_lock(expected)
    end
  end

  defp claim_ids(ids, claims, resource_id) do
    %{
      goal_id: nil,
      project_id: ids.project_id,
      resource_id: resource_id,
      connection_id: :from_resource,
      work_item_id: ids.work_item_id,
      task_id: claims["task"],
      run_id: claims["run"],
      runtime_id: claims["runtime"]
    }
  end

  defp locate_intent_context(claims) do
    task =
      Repo.one(
        from run in Run,
          join: task in Task,
          on: task.id == run.task_id,
          where: run.id == ^claims["run"] and task.id == ^claims["task"],
          select: task
      )

    case task do
      %Task{goal_id: goal_id} = task when is_binary(goal_id) ->
        %{
          goal_id: goal_id,
          project_id: IntentContext.goal_project_id(goal_id),
          work_item_id: Map.get(task, :work_item_id)
        }

      %Task{} ->
        case Policy.task_work_item(task) do
          %WorkItem{} = work_item ->
            %{project_id: work_item.project_id, work_item_id: work_item.id}

          _missing ->
            nil
        end

      _missing ->
        nil
    end
  end

  defp lock_existing_intent(intent, request_body, claims) do
    Policy.validate_intent_claims!(intent, claims)

    task = IntentContext.lock_record(Task, intent.task_id) || Repo.rollback(:ownership_lost)
    run = IntentContext.lock_record(Run, intent.run_id) || Repo.rollback(:ownership_lost)
    runtime = lock_runtime!(intent.runtime_id)
    intent = lock_intent!(intent.id)

    if !RequestHash.matches?(intent.request_hash, intent.request_hash_version, request_body),
      do: Repo.rollback(:idempotency_conflict)

    Policy.validate_intent_claims!(intent, claims)

    if !Policy.live_execution?(claims, run, task, runtime), do: Repo.rollback(:ownership_lost)
    intent
  end

  defp scoped_input!("resource.sync", %{}, _context), do: %{}

  defp scoped_input!("change.upsert", caller_input, context) do
    case Policy.change_scope(context.task) do
      {:ok, source_branch, target_branch} ->
        caller_input
        |> Map.put("source_branch", source_branch)
        |> Map.put("target_branch", target_branch)

      :error ->
        Repo.rollback(:provider_access_unavailable)
    end
  end

  defp scoped_input!("change.update", caller_input, context) do
    case authorized_update_url(context) do
      nil -> Repo.rollback(:provider_access_unavailable)
      pull_request_url -> Map.put(caller_input, "pull_request_url", pull_request_url)
    end
  end

  defp authorized_update_url(context) do
    if Policy.goal_managed_task?(context.task) do
      case Policy.frozen_goal_provider_scope(context.task) do
        {:ok, %{change_target: %{"kind" => "pull_request", "pull_request_url" => url}}} ->
          Policy.present(url)

        {:ok, %{change_target: %{"kind" => "branches"}}} ->
          successful_upsert_url(context.run.id, context.resource.id)

        _scope ->
          nil
      end
    else
      Policy.present(Policy.task_input(context.task)["pull_request_url"]) ||
        successful_upsert_url(context.run.id, context.resource.id)
    end
  end

  defp successful_upsert_url(run_id, resource_id) do
    from(intent in ProviderActionIntent,
      where:
        intent.run_id == ^run_id and intent.resource_id == ^resource_id and
          intent.operation == "change.upsert" and intent.state == "succeeded",
      order_by: [desc: intent.completed_at, desc: intent.id],
      limit: 1,
      select: intent.result
    )
    |> Repo.one()
    |> case do
      %{"delivery" => %{"pull_request_url" => url}} -> Policy.present(url)
      _result -> nil
    end
  end

  defp claim_and_execute(context, request_hash) do
    case IntentReconciliation.claim_dispatch(context.intent.id, request_hash) do
      {:ok, {:execute, %ProviderActionIntent{} = intent, dispatch_token}} ->
        updated = %{context | intent: intent}
        IntentReconciliation.execute_owned(updated, request_hash, dispatch_token)

      {:ok, {:execute, authorized, dispatch_token}} ->
        IntentReconciliation.execute_owned(authorized, request_hash, dispatch_token)

      {:ok, {:replay, result}} ->
        {:ok, result}

      {:ok, {:failed, reason}} ->
        {:error, reason}

      {:error, reason} ->
        {:error, reason}
    end
  end

  defp recover_and_retry(intent_id, {claims, action_id, resource_id, operation, caller_input, request_hash, request_body}) do
    case IntentReconciliation.recover_dispatch_context(intent_id) do
      {:ok, {:interrupted, dispatch_token}} ->
        with {:error, :provider_failure} <-
               IntentReconciliation.mark_dispatch_unknown(intent_id, dispatch_token),
             {:ok, {:execute, context}} <-
               accept_intent(
                 claims,
                 action_id,
                 resource_id,
                 operation,
                 caller_input,
                 request_hash,
                 request_body
               ) do
          claim_and_execute(context, context.intent.request_hash)
        else
          {:ok, {:replay, result}} -> {:ok, result}
          {:ok, {:failed, reason}} -> {:error, reason}
          {:ok, {:readback, context}} -> IntentReconciliation.reconcile_unknown_intent(context)
          {:error, reason} -> {:error, reason}
        end

      {:ok, :done} ->
        replay_after_recovery(
          claims,
          action_id,
          resource_id,
          operation,
          caller_input,
          request_hash,
          request_body
        )

      {:ok, {:execute, context, _stored_hash, dispatch_token}} ->
        IntentReconciliation.execute_owned(context, context.intent.request_hash, dispatch_token)

      {:ok, {:readback, context}} ->
        IntentReconciliation.reconcile_unknown_intent(context)

      {:error, reason} ->
        {:error, reason}
    end
  end

  defp replay_after_recovery(claims, action_id, resource_id, operation, caller_input, request_hash, request_body) do
    case accept_intent(
           claims,
           action_id,
           resource_id,
           operation,
           caller_input,
           request_hash,
           request_body
         ) do
      {:ok, {:execute, context}} -> claim_and_execute(context, context.intent.request_hash)
      {:ok, {:replay, result}} -> {:ok, result}
      {:ok, {:failed, reason}} -> {:error, reason}
      {:ok, {:recover, _intent_id}} -> {:error, :state_conflict}
      {:ok, {:readback, context}} -> IntentReconciliation.reconcile_unknown_intent(context)
      {:error, reason} -> {:error, reason}
    end
  end

  defp active_dispatch_conflict(claims, intent_id, request_body) do
    fn ->
      intent = Repo.get(ProviderActionIntent, intent_id) || Repo.rollback(:not_found)
      intent |> lock_existing_intent(request_body, claims) |> completed_intent_decision()
    end
    |> Repo.transaction()
    |> case do
      {:ok, {:replay, result}} -> {:ok, result}
      {:ok, {:failed, reason}} -> {:error, reason}
      {:error, reason} -> {:error, reason}
    end
  end

  defp lock_intent(run_id, action_id) do
    Repo.one(
      from intent in ProviderActionIntent,
        where: intent.run_id == ^run_id and intent.action_id == ^action_id,
        lock: "FOR UPDATE"
    )
  end

  defp find_intent(run_id, action_id) do
    Repo.get_by(ProviderActionIntent, run_id: run_id, action_id: action_id)
  end

  defp lock_active_resource_intent(run_id, resource_id) do
    Repo.one(
      from intent in ProviderActionIntent,
        where:
          intent.run_id == ^run_id and intent.resource_id == ^resource_id and
            intent.state in ["accepted", "executing", "unknown"],
        lock: "FOR UPDATE"
    )
  end

  defp lock_runtime!(runtime_id) do
    IntentContext.lock_record(Runtime, runtime_id) || Repo.rollback(:ownership_lost)
  end

  defp lock_intent!(intent_id) do
    IntentContext.lock_record(ProviderActionIntent, intent_id) || Repo.rollback(:not_found)
  end
end
