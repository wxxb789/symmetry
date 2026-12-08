defmodule SymmetryControl.Goals.Reconciliation do
  @moduledoc false

  import Ecto.Query
  import SymmetryControl.Goals.EventsReceipts, only: [append_event!: 8, enqueue_wakeup!: 2]

  import SymmetryControl.Goals.Internal,
    only: [
      admission_enabled?: 1,
      current_revision!: 1,
      lock_goal!: 1,
      mutation_id: 2,
      now: 1,
      policy_integer: 2,
      policy_integer: 3,
      stamp_update: 2,
      try_lock_active_goal_project: 1,
      valid_uuid?: 1,
      value: 3
    ]

  alias SymmetryControl.Goals.Admission
  alias SymmetryControl.Goals.Budget
  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Goals.GoalEvent
  alias SymmetryControl.Goals.Reconciliation.Candidates
  alias SymmetryControl.Goals.Settlement
  alias SymmetryControl.Orchestration.Scheduler
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo
  alias SymmetryControl.Workspaces.Project

  @nonterminal_task_states [
    "queued",
    "assigned",
    "claimed",
    "running",
    "waiting_for_input",
    "paused",
    "cancelling"
  ]
  @default_max_parallel_tasks 1
  @automatic_reconciliation_backoff_seconds 60

  @doc false
  defdelegate accepted_work_item?(goal, work_item_id), to: Candidates

  @doc false
  defdelegate automatic_admission_mutation_id(goal, item, purpose, source_id), to: Candidates

  @doc false
  defdelegate automatic_baseline_subject(goal, item), to: Candidates

  @doc false
  defdelegate automatic_progress_subject(goal, item, source_task, opts), to: Candidates

  def reconcile_due_goals(opts \\ [])

  def reconcile_due_goals(opts) when is_list(opts) do
    current = now(opts)
    requested_goal_ids = Keyword.get(opts, :goal_ids)

    if is_nil(requested_goal_ids) or
         (is_list(requested_goal_ids) and Enum.all?(requested_goal_ids, &valid_uuid?/1)) do
      reconcile_due_goal_rows(current, requested_goal_ids, opts)
    else
      {:error, :invalid_request}
    end
  rescue
    error in [Ecto.Query.CastError] -> {:error, error}
  end

  def reconcile_due_goals(_), do: {:error, :invalid_request}

  defp reconcile_automatic_goal!(goal, current, opts) do
    case automatic_reconciliation_next(goal, opts) do
      {:admit, item, purpose, model_profile, payload, source_identity} ->
        {:candidate,
         %{
           goal_id: goal.id,
           revision: goal.current_revision,
           item: item,
           purpose: purpose,
           model_profile: model_profile,
           payload: payload,
           source_identity: source_identity,
           identity: Candidates.automatic_candidate_identity(item, purpose, source_identity)
         }}

      {:deferred, reason, deferred_identity} ->
        defer_automatic_reconciliation!(goal, current, opts, reason, deferred_identity)

      {:goal_blocked, reason} ->
        append_automatic_goal_blocker!(goal, current, opts, reason)

      {:policy_blocked, item, purpose, source_identity, reason} ->
        append_automatic_admission_blocker!(
          goal,
          current,
          opts,
          item,
          purpose,
          source_identity,
          reason
        )

      :quiescent ->
        next_wake_at = Settlement.external_wait_wake_at(goal, current)

        updated =
          goal
          |> Goal.transition_changeset(%{state: "active", next_wake_at: next_wake_at})
          |> stamp_update(current)
          |> Repo.update!()

        enqueue_wakeup!(updated, current)

        %{goal_id: updated.id, revision: updated.current_revision, disposition: :noop}
    end
  end

  defp automatic_reconciliation_next(goal, opts) do
    revision = current_revision!(goal)

    cond do
      value(revision.execution_policy || %{}, "automatic_execution", false) != true ->
        :quiescent

      not admission_enabled?(opts) ->
        {:deferred, "goal_admission_disabled", "goal:goal_admission_disabled"}

      true ->
        case automatic_admission_capacity_status(goal, revision) do
          :ok ->
            automatic_reconciliation_after_capacity(goal, revision, opts)

          :quiescent ->
            :quiescent

          {:blocked, reason} ->
            if automatic_goal_blocked?(goal, reason),
              do: :quiescent,
              else: {:goal_blocked, reason}

          {:deferred, reason} ->
            {:deferred, reason, "goal:" <> reason}
        end
    end
  end

  defp automatic_reconciliation_after_capacity(goal, revision, opts) do
    case automatic_budget_status(goal, revision) do
      :ok ->
        case Candidates.automatic_next_admission(goal, opts) do
          {:admit, _item, _purpose, _model_profile, _payload, _source_identity} = admission ->
            admission

          :none ->
            case Candidates.automatic_policy_blocked_candidate(goal, opts) do
              {item, purpose, _model_profile, _payload, source_identity} ->
                {:policy_blocked, item, purpose, source_identity, "action_not_allowed"}

              nil ->
                cond do
                  Candidates.automatic_admission_candidates(goal, opts) != [] ->
                    :quiescent

                  Candidates.automatic_recoverable_pending_work?(goal) ->
                    {:deferred, "waiting_for_admission_condition", "goal:waiting_for_admission_condition"}

                  true ->
                    :quiescent
                end
            end
        end

      {:error, :budget_exhausted} ->
        if automatic_budget_may_change?(goal) do
          {:deferred, "budget_exhausted", "goal:budget_exhausted"}
        else
          :quiescent
        end

      {:error, reason} ->
        reason = automatic_deferred_reason(reason)
        {:deferred, reason, "goal:" <> reason}
    end
  end

  defp attempt_automatic_admission!(goal, current, opts, item, purpose, model_profile, payload, source_identity) do
    task = Admission.admit_authorized_task!(goal, item, purpose, model_profile, payload, opts)

    mutation_id =
      Candidates.automatic_admission_mutation_id(goal, item, purpose, source_identity)

    event =
      append_event!(
        goal,
        mutation_id,
        "automatic_task_admitted",
        "system:wakeup",
        %{
          work_item_id: item.id,
          task_id: task.id,
          purpose: purpose,
          source_task_id: automatic_source_task_id(source_identity),
          source_result_id: automatic_source_result_id(source_identity),
          source_identity: source_identity,
          admission_key: task.admission_key
        },
        %{
          "goal_id" => goal.id,
          "goal_revision" => goal.current_revision,
          "disposition" => "admitted",
          "task_id" => task.id,
          "work_item_id" => item.id,
          "purpose" => purpose,
          "source_identity" => source_identity
        },
        Keyword.merge(opts, now: current, settlement_next_wake_at: current),
        false
      )

    %{
      goal_id: goal.id,
      revision: goal.current_revision,
      disposition: :admitted,
      task_id: task.id,
      work_item_id: item.id,
      purpose: purpose,
      event_sequence: event.sequence
    }
  end

  defp automatic_goal_blocked?(goal, reason) do
    candidate_identity = "goal:" <> reason

    Repo.exists?(
      from(event in GoalEvent,
        where:
          event.goal_id == ^goal.id and event.revision == ^goal.current_revision and
            event.kind == "automatic_admission_blocked" and
            fragment("? ->> 'candidate_identity' = ?", event.payload, ^candidate_identity)
      )
    )
  end

  defp automatic_admission_blocker_reason(reason)
       when reason in [
              :context_budget_exceeded,
              :required_context_source_missing,
              :model_not_allowed,
              :resource_not_allowed,
              :invalid_plan,
              :invalid_validation,
              :invalid_subject
            ], do: {:ok, Atom.to_string(reason)}

  defp automatic_admission_blocker_reason(_reason), do: :retry

  defp automatic_admission_disposition(reason) do
    case automatic_admission_blocker_reason(reason) do
      {:ok, blocker_reason} ->
        {:blocked, blocker_reason}

      :retry
      when reason in [
             :unsupported_capability,
             :strict_budget_requires_reservation,
             :validation_runtime_not_allowed
           ] ->
        {:deferred, Atom.to_string(reason)}

      :retry when reason in [:budget_exhausted, :budget_unknown] ->
        {:deferred, Atom.to_string(reason)}

      :retry ->
        case reason do
          {:invalid_validation_profile, _profile_reason} ->
            {:deferred, "invalid_validation_profile"}

          _ ->
            :retry
        end
    end
  end

  defp automatic_budget_status(goal, revision) do
    with {:ok, amount} <- Budget.server_reservation_amount(revision) do
      Budget.budget_status(goal, revision, amount)
    end
  end

  defp automatic_admission_capacity_status(goal, revision) do
    task_count = Repo.aggregate(from(task in Task, where: task.goal_id == ^goal.id), :count)
    max_admissions = policy_integer(revision.execution_policy, "max_task_admissions")

    active_count =
      Repo.aggregate(
        from(task in Task,
          where: task.goal_id == ^goal.id and task.state in ^@nonterminal_task_states
        ),
        :count
      )

    max_parallel_tasks =
      policy_integer(
        revision.execution_policy,
        "max_parallel_tasks",
        @default_max_parallel_tasks
      )

    cond do
      task_count >= max_admissions ->
        if Candidates.automatic_pending_work?(goal),
          do: {:blocked, "admission_limit_reached"},
          else: :quiescent

      active_count >= max_parallel_tasks ->
        {:deferred, "admission_capacity_unavailable"}

      true ->
        :ok
    end
  end

  defp automatic_budget_may_change?(goal) do
    Repo.exists?(
      from(task in Task,
        where: task.goal_id == ^goal.id and task.state in ^@nonterminal_task_states
      )
    )
  end

  defp automatic_deferred_reason(reason) when is_atom(reason), do: Atom.to_string(reason)

  defp defer_automatic_reconciliation!(goal, current, opts, reason, deferred_identity) do
    next_wake_at = DateTime.shift(current, second: @automatic_reconciliation_backoff_seconds)
    event_id = automatic_reconciliation_deferred_mutation_id(goal, deferred_identity, reason)

    {updated, event_sequence} =
      case Repo.get(GoalEvent, event_id) do
        nil ->
          event =
            append_event!(
              goal,
              event_id,
              "automatic_reconciliation_deferred",
              "system:wakeup",
              %{deferred_identity: deferred_identity, reason: reason},
              %{
                "goal_id" => goal.id,
                "goal_revision" => goal.current_revision,
                "disposition" => "deferred",
                "reason" => reason,
                "next_wake_at" => DateTime.to_iso8601(next_wake_at)
              },
              Keyword.merge(opts, now: current, settlement_next_wake_at: next_wake_at),
              false
            )

          {Repo.get!(Goal, goal.id), event.sequence}

        event ->
          updated =
            goal
            |> Goal.transition_changeset(%{state: "active", next_wake_at: next_wake_at})
            |> stamp_update(current)
            |> Repo.update!()

          enqueue_wakeup!(updated, current)
          {updated, event.sequence}
      end

    %{
      goal_id: updated.id,
      revision: updated.current_revision,
      disposition: :deferred,
      reason: reason,
      next_wake_at: next_wake_at,
      event_sequence: event_sequence
    }
  end

  defp reconcile_due_goal_rows(current, requested_goal_ids, opts) do
    limit = Keyword.get(opts, :limit, 100)

    if is_integer(limit) and limit > 0 do
      due =
        from(goal in Goal,
          where:
            goal.state == "active" and not is_nil(goal.next_wake_at) and
              goal.next_wake_at <= ^current,
          order_by: [asc: goal.next_wake_at, asc: goal.id],
          select: goal.id,
          limit: ^limit
        )

      due =
        if is_list(requested_goal_ids),
          do: where(due, [goal], goal.id in ^requested_goal_ids),
          else: due

      goal_ids = Repo.all(due)

      results = Enum.map(goal_ids, &reconcile_due_goal(&1, current, opts))

      case Enum.find(results, fn result -> match?({:error, _}, result) end) do
        {:error, reason} ->
          {:error, reason}

        nil ->
          reconciled = Enum.flat_map(results, fn {:ok, result} -> List.wrap(result) end)

          if Enum.any?(reconciled, &(&1.disposition == :admitted)), do: Scheduler.wake()
          {:ok, reconciled}
      end
    else
      {:error, :invalid_request}
    end
  end

  # Each admission candidate commits in its own Goal transaction. A durable
  # business blocker therefore survives a later candidate's retryable failure.
  defp reconcile_due_goal(goal_id, current, opts), do: reconcile_due_goal(goal_id, current, opts, true, [])

  defp reconcile_due_goal(goal_id, current, opts, require_due?, reconciled) do
    case reconcile_due_goal_once(goal_id, current, opts, require_due?) do
      {:ok, {:candidate, candidate}} ->
        reconcile_automatic_candidate(goal_id, current, opts, candidate, reconciled)

      {:ok, %{disposition: disposition} = reconciliation}
      when disposition in [:admitted, :blocked] ->
        reconcile_due_goal(goal_id, current, opts, false, [reconciliation | reconciled])

      {:ok, nil} ->
        {:ok, Enum.reverse(reconciled)}

      {:ok, %{disposition: disposition}}
      when reconciled != [] and disposition in [:noop, :deferred] ->
        {:ok, Enum.reverse(reconciled)}

      {:ok, reconciliation} ->
        {:ok, Enum.reverse([reconciliation | reconciled])}

      {:error, reason} ->
        {:error, reason}
    end
  end

  defp reconcile_automatic_candidate(goal_id, current, opts, candidate, reconciled) do
    case attempt_automatic_candidate(goal_id, current, opts, candidate) do
      {:error, :already_accepted} ->
        reconcile_due_goal(goal_id, current, opts, false, reconciled)

      {:ok, nil} ->
        reconcile_due_goal(goal_id, current, opts, false, reconciled)

      {:ok, reconciliation} ->
        reconcile_due_goal(goal_id, current, opts, false, [reconciliation | reconciled])

      {:error, reason} ->
        case automatic_admission_disposition(reason) do
          {:blocked, blocker_reason} ->
            case record_automatic_admission_blocker(
                   goal_id,
                   current,
                   opts,
                   candidate,
                   blocker_reason
                 ) do
              {:ok, nil} ->
                reconcile_due_goal(goal_id, current, opts, false, reconciled)

              {:ok, reconciliation} ->
                reconcile_due_goal(goal_id, current, opts, false, [reconciliation | reconciled])

              {:error, error} ->
                {:error, error}
            end

          {:deferred, deferred_reason} ->
            case defer_automatic_candidate(goal_id, current, opts, candidate, deferred_reason) do
              {:ok, nil} ->
                reconcile_due_goal(goal_id, current, opts, false, reconciled)

              {:ok, reconciliation} ->
                {:ok, Enum.reverse([reconciliation | reconciled])}

              {:error, error} ->
                {:error, error}
            end

          :retry ->
            {:error, reason}
        end
    end
  end

  defp with_locked_automatic_candidate(goal_id, candidate, opts, action) do
    Repo.transaction(fn ->
      with %Project{status: "active"} <- try_lock_active_goal_project(goal_id),
           %Goal{} = goal <- lock_goal!(goal_id),
           true <- goal.state == "active" and goal.current_revision == candidate.revision,
           {:admit, item, purpose, model_profile, payload, source_identity} <-
             Candidates.automatic_next_admission(goal, opts),
           true <-
             Candidates.automatic_candidate_identity(item, purpose, source_identity) ==
               candidate.identity do
        action.(goal, item, purpose, model_profile, payload, source_identity)
      else
        _ -> nil
      end
    end)
  end

  defp attempt_automatic_candidate(goal_id, current, opts, candidate) do
    with_locked_automatic_candidate(
      goal_id,
      candidate,
      opts,
      fn goal, item, purpose, model_profile, payload, source_identity ->
        attempt_automatic_admission!(
          goal,
          current,
          opts,
          item,
          purpose,
          model_profile,
          payload,
          source_identity
        )
      end
    )
  end

  defp record_automatic_admission_blocker(goal_id, current, opts, candidate, blocker_reason) do
    with_locked_automatic_candidate(
      goal_id,
      candidate,
      opts,
      fn goal, item, purpose, _model_profile, _payload, source_identity ->
        append_automatic_admission_blocker!(
          goal,
          current,
          opts,
          item,
          purpose,
          source_identity,
          blocker_reason
        )
      end
    )
  end

  defp defer_automatic_candidate(goal_id, current, opts, candidate, deferred_reason) do
    with_locked_automatic_candidate(
      goal_id,
      candidate,
      opts,
      fn goal, _item, _purpose, _model_profile, _payload, _source_identity ->
        defer_automatic_reconciliation!(goal, current, opts, deferred_reason, candidate.identity)
      end
    )
  end

  defp append_automatic_admission_blocker!(goal, current, opts, item, purpose, source_identity, blocker_reason) do
    candidate_identity = Candidates.automatic_candidate_identity(item, purpose, source_identity)

    admission_key =
      Candidates.automatic_admission_mutation_id(goal, item, purpose, source_identity)

    event =
      append_event!(
        goal,
        automatic_admission_blocked_mutation_id(goal, candidate_identity),
        "automatic_admission_blocked",
        "system:wakeup",
        %{
          candidate_identity: candidate_identity,
          work_item_id: item.id,
          purpose: purpose,
          source_identity: source_identity,
          admission_key: admission_key,
          reason: blocker_reason
        },
        %{
          "goal_id" => goal.id,
          "goal_revision" => goal.current_revision,
          "disposition" => "blocked",
          "work_item_id" => item.id,
          "purpose" => purpose,
          "candidate_identity" => candidate_identity,
          "reason" => blocker_reason
        },
        Keyword.merge(opts, now: current, settlement_next_wake_at: current),
        false
      )

    %{
      goal_id: goal.id,
      revision: goal.current_revision,
      disposition: :blocked,
      work_item_id: item.id,
      purpose: purpose,
      reason: blocker_reason,
      event_sequence: event.sequence
    }
  end

  defp append_automatic_goal_blocker!(goal, current, opts, blocker_reason) do
    candidate_identity = "goal:" <> blocker_reason

    event =
      append_event!(
        goal,
        automatic_admission_blocked_mutation_id(goal, candidate_identity),
        "automatic_admission_blocked",
        "system:wakeup",
        %{candidate_identity: candidate_identity, reason: blocker_reason, scope: "goal"},
        %{
          "goal_id" => goal.id,
          "goal_revision" => goal.current_revision,
          "disposition" => "blocked",
          "candidate_identity" => candidate_identity,
          "reason" => blocker_reason
        },
        Keyword.merge(opts, now: current, settlement_next_wake_at: current),
        false
      )

    %{
      goal_id: goal.id,
      revision: goal.current_revision,
      disposition: :blocked,
      reason: blocker_reason,
      event_sequence: event.sequence
    }
  end

  defp reconcile_due_goal_once(goal_id, current, opts, require_due?) do
    Repo.transaction(fn ->
      with %Project{status: "active"} <- try_lock_active_goal_project(goal_id),
           %Goal{} = goal <- lock_goal!(goal_id) do
        due? =
          goal.state == "active" and not is_nil(goal.next_wake_at) and
            goal.next_wake_at <= current

        if goal.state == "active" and (due? or not require_due?) do
          automatic? =
            value(
              current_revision!(goal).execution_policy || %{},
              "automatic_execution",
              false
            )

          if automatic? do
            reconcile_automatic_goal!(goal, current, opts)
          else
            updated =
              goal
              |> Goal.transition_changeset(%{state: "active", next_wake_at: nil})
              |> stamp_update(current)
              |> Repo.update!()

            %{
              goal_id: updated.id,
              revision: updated.current_revision,
              disposition: :noop
            }
          end
        end
      else
        _ -> nil
      end
    end)
  end

  defp automatic_admission_blocked_mutation_id(goal, candidate_identity) do
    mutation_id("automatic-admission-blocked", [
      goal.id,
      Integer.to_string(goal.current_revision),
      candidate_identity
    ])
  end

  defp automatic_reconciliation_deferred_mutation_id(goal, deferred_identity, reason) do
    mutation_id("automatic-reconciliation-deferred", [
      goal.id,
      Integer.to_string(goal.current_revision),
      deferred_identity,
      reason
    ])
  end

  defp automatic_source_task_id(source_identity) when is_binary(source_identity) do
    case String.split(source_identity, ":") do
      ["progress", task_id, _run_id, _generation, _result_id] ->
        if valid_uuid?(task_id), do: task_id

      ["repair", task_id, _result_id] ->
        if valid_uuid?(task_id), do: task_id

      ["external", _wait_id, task_id, _run_id, _result_id, _check_seq] ->
        if valid_uuid?(task_id), do: task_id

      [task_id] ->
        if valid_uuid?(task_id), do: task_id

      _ ->
        nil
    end
  end

  defp automatic_source_result_id(source_identity) when is_binary(source_identity) do
    case String.split(source_identity, ":") do
      ["progress", _task_id, _run_id, _generation, result_id] ->
        if valid_uuid?(result_id), do: result_id

      ["repair", _task_id, result_id] ->
        if valid_uuid?(result_id), do: result_id

      ["external", _wait_id, _task_id, _run_id, result_id, _check_seq] ->
        if valid_uuid?(result_id), do: result_id

      _ ->
        nil
    end
  end
end
