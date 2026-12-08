defmodule SymmetryControl.Integrations.ProviderAccess.IntentReconciliation do
  @moduledoc false

  alias SymmetryControl.Integrations
  alias SymmetryControl.Integrations.ProviderAccess.IntentContext
  alias SymmetryControl.Integrations.ProviderAccess.Policy
  alias SymmetryControl.Integrations.ProviderActionIntent
  alias SymmetryControl.Repo

  def execute_owned(context, request_hash, dispatch_token) do
    case dispatch(context) do
      {:ok, result} ->
        finalize_success(context, request_hash, dispatch_token, result)

      {:error, reason} ->
        finalize_failure(context, request_hash, dispatch_token, reason)
    end
  rescue
    _error -> mark_dispatch_unknown(context.intent.id, dispatch_token)
  catch
    _kind, _reason -> mark_dispatch_unknown(context.intent.id, dispatch_token)
  end

  def reconcile_unknown_intent(context) do
    # Every caller holds the dispatch lock, but its context may predate a
    # competing reconciliation's terminal commit while acquiring that lock.
    case Repo.get(ProviderActionIntent, context.intent.id) do
      nil ->
        {:error, :not_found}

      intent ->
        if intent.action_binding != context.intent.action_binding or
             intent.request_hash != context.intent.request_hash do
          {:error, :idempotency_conflict}
        else
          case intent.state do
            "succeeded" -> {:ok, intent.result}
            "failed" -> {:error, Policy.stored_failure(intent.failure)}
            "unknown" -> readback_unknown_intent(%{context | intent: intent})
            _state -> {:error, :state_conflict}
          end
        end
    end
  end

  def recover_dispatch(intent_id) do
    case recover_dispatch_context(intent_id) do
      {:ok, {:execute, context, request_hash, dispatch_token}} ->
        execute_owned(context, request_hash, dispatch_token)

      {:ok, {:interrupted, dispatch_token}} ->
        mark_dispatch_unknown(intent_id, dispatch_token)

      {:ok, {:readback, context}} ->
        reconcile_unknown_intent(context)

      {:ok, :done} ->
        :ok

      {:error, reason} ->
        {:error, reason}
    end
  end

  def recover_dispatch_context(intent_id) do
    Repo.transaction(fn ->
      intent = Repo.get(ProviderActionIntent, intent_id) || Repo.rollback(:not_found)

      case intent.state do
        "accepted" ->
          context = IntentContext.lock_intent_context(intent)
          intent = IntentContext.lock_record(ProviderActionIntent, intent.id) || Repo.rollback(:not_found)

          case Policy.unstarted_goal_recovery_status(intent, context, intent.operation) do
            :paused ->
              :done

            :ownership_lost ->
              fail_unstarted_goal_intent(intent, :ownership_lost)
              :done

            :revoked ->
              fail_unstarted_goal_intent(intent, :provider_access_unavailable)
              :done

            :authorized ->
              if IntentContext.goal_managed_intent?(intent),
                do: Policy.validate_goal_dispatch!(intent, context)

              case intent.state do
                "accepted" ->
                  dispatch_token = Ecto.UUID.generate()

                  case intent
                       |> ProviderActionIntent.dispatch_changeset(dispatch_token)
                       |> Repo.update() do
                    {:ok, executing} ->
                      authorized = Policy.authorized_context(context, executing)
                      {:execute, authorized, executing.request_hash, dispatch_token}

                    {:error, reason} ->
                      Repo.rollback(reason)
                  end

                "executing" ->
                  {:interrupted, intent.dispatch_token}

                _state ->
                  :done
              end
          end

        "executing" ->
          {:interrupted, intent.dispatch_token}

        "unknown" ->
          if IntentContext.goal_managed_intent?(intent) do
            context = IntentContext.lock_intent_context(intent)
            intent = IntentContext.lock_record(ProviderActionIntent, intent.id) || Repo.rollback(:not_found)

            case intent.state do
              "unknown" ->
                Policy.validate_goal_readback_target!(intent, context)
                {:readback, Policy.immutable_readback_context(context, intent)}

              _state ->
                :done
            end
          else
            :done
          end

        _state ->
          :done
      end
    end)
  end

  def claim_dispatch(intent_id, request_hash) do
    intent = Repo.get(ProviderActionIntent, intent_id)
    goal_managed? = IntentContext.goal_managed_intent?(intent)

    Repo.transaction(fn ->
      context = if goal_managed?, do: IntentContext.lock_intent_context(intent)
      intent = lock_intent!(intent_id)
      if intent.request_hash != request_hash, do: Repo.rollback(:idempotency_conflict)

      # A legacy claim has no Goal authority rows to re-check.
      if goal_managed?, do: Policy.validate_goal_dispatch!(intent, context)

      case intent.state do
        "accepted" ->
          dispatch_token = Ecto.UUID.generate()

          case intent
               |> ProviderActionIntent.dispatch_changeset(dispatch_token)
               |> Repo.update() do
            {:ok, executing} ->
              claimed =
                if goal_managed? do
                  Policy.authorized_context(context, executing)
                else
                  executing
                end

              {:execute, claimed, dispatch_token}

            {:error, reason} ->
              Repo.rollback(reason)
          end

        "succeeded" ->
          {:replay, intent.result}

        "failed" ->
          {:failed, Policy.stored_failure(intent.failure)}

        state when state in ["executing", "unknown"] ->
          Repo.rollback(:state_conflict)
      end
    end)
  end

  def mark_dispatch_unknown(intent_id, dispatch_token) do
    fn ->
      intent = lock_intent!(intent_id)

      if intent.state == "executing" and intent.dispatch_token == dispatch_token do
        failure = %{"code" => "provider_failure"}

        case intent
             |> ProviderActionIntent.complete_changeset("unknown", failure, Policy.now())
             |> Repo.update() do
          {:ok, _intent} -> {:error, :provider_failure}
          {:error, reason} -> Repo.rollback(reason)
        end
      else
        Repo.rollback(:state_conflict)
      end
    end
    |> Repo.transaction()
    |> case do
      {:ok, result} -> result
      {:error, reason} -> {:error, reason}
    end
  end

  def fail_unstarted_goal_intent(intent, reason) do
    case intent
         |> ProviderActionIntent.complete_changeset(
           "failed",
           %{"code" => Atom.to_string(reason)},
           Policy.now()
         )
         |> Repo.update() do
      {:ok, _failed} -> :ok
      {:error, reason} -> Repo.rollback(reason)
    end
  end

  defp dispatch(%{intent: %{operation: "resource.sync"}} = context) do
    Integrations.execute_accepted_resource_sync_unprojected(context.connection, context.resource)
  end

  defp dispatch(%{intent: %{operation: operation, input: input}} = context) do
    if Policy.change_operation?(operation) do
      if Policy.goal_managed_task?(context.task) and context.intent.provider == "github" and
           is_nil(context.intent.action_binding) do
        {:error, :provider_access_unavailable}
      else
        Integrations.execute_unprojected_provider_action(
          context.connection,
          context.resource,
          context.work_item,
          operation,
          input,
          context.intent.action_binding
        )
      end
    else
      {:error, :invalid_request}
    end
  end

  defp readback_unknown_intent(%{intent: %{action_binding: binding}} = context) when is_map(binding) do
    case Integrations.readback_provider_action(
           context.connection,
           context.resource,
           context.intent.operation,
           binding
         ) do
      {:ok, %{status: :confirmed, delivery: delivery}} ->
        finalize_readback_success(context, delivery)

      {:ok, %{status: :unconfirmed}} ->
        with :ok <- mark_readback_observed(context.intent.id, :unconfirmed) do
          {:ok,
           %{
             operation: context.intent.operation,
             resource_id: context.resource.id,
             outcome: "unknown",
             readback_status: "unconfirmed",
             projected: false
           }}
        end

      {:error, reason} ->
        _ = mark_readback_observed(context.intent.id, :unconfirmed, reason)
        {:error, reason}
    end
  end

  defp readback_unknown_intent(context) do
    case Integrations.execute_accepted_resource_sync_unprojected(
           context.connection,
           context.resource
         ) do
      {:ok, observation} ->
        # Generic resource sync does not bind an observation to the original
        # change action, input, branches, or pull request. It is therefore
        # useful diagnostic evidence but cannot settle or retry an unknown action.
        with :ok <- mark_readback_observed(context.intent.id, :unconfirmed) do
          readback = Integrations.unprojected_resource_sync_result(context.resource, observation)

          {:ok,
           %{
             operation: context.intent.operation,
             resource_id: context.resource.id,
             outcome: "unknown",
             readback_status: "unconfirmed",
             projected: false,
             readback: readback
           }}
        end

      {:error, reason} ->
        _ = mark_readback_observed(context.intent.id, :unconfirmed, reason)
        {:error, reason}
    end
  end

  defp finalize_readback_success(context, delivery) do
    Repo.transaction(fn ->
      intent = Repo.get(ProviderActionIntent, context.intent.id) || Repo.rollback(:not_found)
      current = IntentContext.lock_intent_context(intent)
      intent = IntentContext.lock_record(ProviderActionIntent, intent.id) || Repo.rollback(:not_found)

      if !(intent.action_binding == context.intent.action_binding and
             intent.request_hash == context.intent.request_hash),
         do: Repo.rollback(:idempotency_conflict)

      case intent.state do
        "succeeded" ->
          intent.result

        "unknown" ->
          Policy.validate_goal_readback_target!(intent, current)

          outcome =
            intent
            |> project_network_success(current, delivery)
            |> Map.put(:readback_status, "confirmed")
            |> Policy.normalize_json()

          case intent
               |> ProviderActionIntent.complete_changeset("succeeded", outcome, Policy.now())
               |> Repo.update() do
            {:ok, completed} -> completed.result
            {:error, reason} -> Repo.rollback(reason)
          end

        _state ->
          Repo.rollback(:state_conflict)
      end
    end)
  end

  defp mark_readback_observed(intent_id, outcome, reason \\ nil) do
    fn ->
      intent = lock_intent!(intent_id)

      if intent.state == "unknown" do
        if_result = if(is_map(intent.failure), do: intent.failure, else: %{})

        failure =
          if_result
          |> Map.merge(%{
            "readback_observed_at" => DateTime.to_iso8601(Policy.now()),
            "readback_status" => Atom.to_string(outcome)
          })
          |> maybe_put_readback_error(reason)

        case intent
             |> ProviderActionIntent.complete_changeset("unknown", failure, Policy.now())
             |> Repo.update() do
          {:ok, _observed} -> :ok
          {:error, reason} -> Repo.rollback(reason)
        end
      else
        Repo.rollback(:state_conflict)
      end
    end
    |> Repo.transaction()
    |> case do
      {:ok, :ok} -> :ok
      {:error, reason} -> {:error, reason}
    end
  end

  defp maybe_put_readback_error(failure, nil), do: failure

  defp maybe_put_readback_error(failure, reason) when is_atom(reason),
    do: Map.put(failure, "readback_error", Atom.to_string(reason))

  defp maybe_put_readback_error(failure, _reason), do: Map.put(failure, "readback_error", "provider_failure")

  defp finalize_success(context, request_hash, dispatch_token, result) do
    Repo.transaction(fn ->
      intent = Repo.get(ProviderActionIntent, context.intent.id) || Repo.rollback(:not_found)
      current = IntentContext.lock_intent_context(intent)
      intent = IntentContext.lock_record(ProviderActionIntent, intent.id) || Repo.rollback(:not_found)
      if intent.request_hash != request_hash, do: Repo.rollback(:idempotency_conflict)

      case intent.state do
        "succeeded" ->
          intent.result

        "executing" when intent.dispatch_token == dispatch_token ->
          outcome =
            intent
            |> project_network_success(current, result)
            |> Policy.normalize_json()

          case intent
               |> ProviderActionIntent.complete_changeset("succeeded", outcome, Policy.now())
               |> Repo.update() do
            {:ok, completed} -> completed.result
            {:error, reason} -> Repo.rollback(reason)
          end

        _state ->
          Repo.rollback(:state_conflict)
      end
    end)
  end

  defp finalize_failure(context, request_hash, dispatch_token, reason) do
    {code, outcome} = provider_failure(reason)

    fn ->
      intent = Repo.get(ProviderActionIntent, context.intent.id) || Repo.rollback(:not_found)
      current = IntentContext.lock_intent_context(intent)
      intent = IntentContext.lock_record(ProviderActionIntent, intent.id) || Repo.rollback(:not_found)
      if intent.request_hash != request_hash, do: Repo.rollback(:idempotency_conflict)

      case intent.state do
        "succeeded" ->
          {:replayed, intent.result}

        "executing" when intent.dispatch_token == dispatch_token ->
          if Policy.projection_authorized?(intent, current),
            do:
              Integrations.project_provider_action_failure(
                Policy.authorized_context(current, intent).resource,
                reason
              )

          failure = %{"code" => Atom.to_string(code)}
          state = failure_state(intent.operation, outcome)

          case intent
               |> ProviderActionIntent.complete_changeset(state, failure, Policy.now())
               |> Repo.update() do
            {:ok, _completed} -> {:failed, code}
            {:error, update_reason} -> Repo.rollback(update_reason)
          end

        _state ->
          Repo.rollback(:state_conflict)
      end
    end
    |> Repo.transaction()
    |> case do
      {:ok, {:replayed, result}} -> {:ok, result}
      {:ok, {:failed, error}} -> {:error, error}
      {:error, update_reason} -> {:error, update_reason}
    end
  end

  defp project_network_success(intent, current, result) do
    if Policy.projection_authorized?(intent, current) do
      current = Policy.authorized_context(current, intent)

      case intent.operation do
        "resource.sync" ->
          {:ok, projected} =
            Integrations.project_accepted_resource_sync(
              current.connection,
              current.resource,
              result
            )

          projected

        operation ->
          true = Policy.change_operation?(operation)

          case Integrations.project_provider_action_delivery(
                 current.connection,
                 current.resource,
                 current.work_item,
                 operation,
                 result
               ) do
            {:ok, projected} ->
              projected

            {:error, _reason} ->
              Integrations.unprojected_provider_action_result(
                current.resource,
                current.work_item,
                operation,
                result
              )
          end
      end
    else
      current = Policy.authorized_context(current, intent)

      case intent.operation do
        "resource.sync" ->
          Integrations.unprojected_resource_sync_result(current.resource, result)

        operation ->
          true = Policy.change_operation?(operation)

          Integrations.unprojected_provider_action_result(
            current.resource,
            current.work_item,
            operation,
            result
          )
      end
    end
  end

  defp provider_failure({:provider_action_failure, code, outcome, message})
       when is_atom(code) and outcome in [:definite, :ambiguous] and is_binary(message), do: {code, outcome}

  defp provider_failure({:http, status, _body}) when status in 400..499, do: {:provider_failure, :definite}

  defp provider_failure(:invalid_provider_success), do: {:provider_failure, :ambiguous}
  defp provider_failure(reason) when is_atom(reason), do: {reason, :definite}
  defp provider_failure(_reason), do: {:provider_failure, :ambiguous}

  defp failure_state(operation, :ambiguous) do
    if Policy.change_operation?(operation), do: "unknown", else: "failed"
  end

  defp failure_state(_operation, _outcome), do: "failed"

  defp lock_intent!(intent_id) do
    IntentContext.lock_record(ProviderActionIntent, intent_id) || Repo.rollback(:not_found)
  end
end
