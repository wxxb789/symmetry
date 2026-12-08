defmodule SymmetryControl.Goals.Settlement do
  @moduledoc false

  import Ecto.Query

  import SymmetryControl.Goals.EventsReceipts,
    only: [append_event!: 8, nullable_datetime: 1, replay_command: 3]

  import SymmetryControl.Goals.HarnessSessions, only: [mark_harness_session_unavailable!: 2]

  import SymmetryControl.Goals.Internal,
    only: [
      lock_goal!: 1,
      lock_task!: 1,
      lock_work_item!: 1,
      mutation_id: 2,
      now: 1,
      plan_task?: 1,
      required_string: 2,
      rollback: 1,
      settlement_mutation_id: 3,
      stamp_insert: 2,
      stamp_update: 2,
      valid_uuid: 1,
      valid_uuid?: 1,
      value: 2
    ]

  alias SymmetryControl.Goals.Budget
  alias SymmetryControl.Goals.ContextSnapshot
  alias SymmetryControl.Goals.GoalBudgetReservation
  alias SymmetryControl.Goals.GoalEvent
  alias SymmetryControl.Goals.GoalExternalWait
  alias SymmetryControl.Goals.Reconciliation.Candidates
  alias SymmetryControl.Goals.Recovery
  alias SymmetryControl.Goals.Settlement.ResultEvaluation
  alias SymmetryControl.Goals.ValidationOutcome
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo
  alias SymmetryControl.RequestHash

  @terminal_run_states ["completed", "failed", "cancelled"]

  def settle_task(task_id, run_id, generation, opts \\ [])

  def settle_task(task_id, run_id, generation, opts)
      when is_binary(task_id) and is_binary(run_id) and is_integer(generation) and generation >= 0 and is_list(opts) do
    with :ok <- valid_uuid(task_id), :ok <- valid_uuid(run_id) do
      fn -> settle_task_in_transaction(task_id, run_id, generation, opts) end
      |> Repo.transaction()
      |> case do
        {:ok, {_disposition, response}} -> {:ok, response}
        {:error, reason} -> {:error, reason}
      end
    end
  end

  def settle_task(_, _, _, _), do: {:error, :invalid_request}

  def reconcile_validation_outcome(task_id, run_id, generation, opts \\ [])

  def reconcile_validation_outcome(task_id, run_id, generation, opts)
      when is_binary(task_id) and is_binary(run_id) and is_integer(generation) and generation >= 0 and is_list(opts) do
    with :ok <- valid_uuid(task_id), :ok <- valid_uuid(run_id) do
      fn -> reconcile_validation_in_transaction(task_id, run_id, generation, opts) end
      |> Repo.transaction()
      |> case do
        {:ok, response} -> {:ok, response}
        {:error, reason} -> {:error, reason}
      end
    end
  end

  def reconcile_validation_outcome(_, _, _, _), do: {:error, :invalid_request}

  defp reconcile_validation_in_transaction(task_id, run_id, generation, opts) do
    case Repo.get(Task, task_id) do
      %Task{goal_id: goal_id} = task_locator when not is_nil(goal_id) ->
        reconcile_goal_validation!(task_locator, task_id, run_id, generation, opts)

      _ ->
        %{task_id: task_id, run_id: run_id, generation: generation}
    end
  end

  defp reconcile_goal_validation!(task_locator, task_id, run_id, generation, opts) do
    %{
      goal: goal,
      item: item,
      task: task,
      run: run,
      producer: producer,
      producing_run: producing_run
    } = lock_fenced_terminal_settlement!(task_locator, task_id, run_id, generation)

    ensure_awaiting_validation_settlement!(goal, task, run, generation)

    late_mutation_id = late_validation_outcome_mutation_id(task.id, run.id, run.generation)

    late_event =
      Repo.one(
        from(event in GoalEvent,
          where: event.id == ^late_mutation_id,
          lock: "FOR UPDATE"
        )
      )

    outcome = ValidationOutcome.existing_validation_outcome(task.id)

    if late_event do
      if !(late_event.kind == "validation_outcome_settled" and outcome),
        do: rollback(:internal_error)

      late_validation_outcome_receipt!(goal, task, run, outcome, opts)
    else
      # Re-run the complete frozen Subject/revision/evidence validation before
      # creating the independent reconciliation receipt. The existing outcome is
      # only sufficient for exact replay.
      ResultEvaluation.terminal_settlement!(
        goal,
        item,
        task,
        run,
        producer,
        producing_run,
        opts
      )

      case ValidationOutcome.existing_validation_outcome(task.id) do
        nil -> rollback(:validation_pending)
        reconciled -> late_validation_outcome_receipt!(goal, task, run, reconciled, opts)
      end
    end
  end

  defp ensure_awaiting_validation_settlement!(goal, task, run, generation) do
    original_mutation_id = settlement_mutation_id(task.id, run.id, generation)

    original_body = %{
      task_id: task.id,
      run_id: run.id,
      generation: generation,
      state: run.state,
      goal_revision: task.goal_revision
    }

    original_receipt =
      case replay_command(goal.id, original_mutation_id, original_body) do
        {:ok, receipt} -> receipt
        :missing -> rollback(:validation_reconciliation_not_pending)
        {:error, reason} -> rollback(reason)
      end

    if value(original_receipt.response, "settlement") != "awaiting_validation",
      do: rollback(:validation_reconciliation_not_pending)
  end

  defp late_validation_outcome_receipt!(goal, task, run, outcome, opts) do
    mutation_id = late_validation_outcome_mutation_id(task.id, run.id, run.generation)

    settlement =
      if outcome.reason == "historical_result", do: "historical_result", else: outcome.disposition

    body = %{
      task_id: task.id,
      run_id: run.id,
      generation: run.generation,
      outcome_id: outcome.id,
      disposition: outcome.disposition,
      goal_revision: task.goal_revision
    }

    case replay_command(goal.id, mutation_id, body) do
      {:ok, receipt} ->
        Map.put(receipt.response, "event_sequence", receipt.event.sequence)

      :missing ->
        wake_at = if(settlement == "accepted", do: :immediate)
        next_wake_at = terminal_next_wake_at(goal, task, %{wake_at: wake_at}, opts)

        response = %{
          "goal_id" => goal.id,
          "goal_revision" => task.goal_revision,
          "mutation_id" => mutation_id,
          "task_id" => task.id,
          "run_id" => run.id,
          "generation" => run.generation,
          "settlement" => settlement,
          "reason" => outcome.reason,
          "outcome_id" => outcome.id,
          "next_wake_at" => nullable_datetime(next_wake_at)
        }

        event =
          append_event!(
            goal,
            mutation_id,
            "validation_outcome_settled",
            "system:settlement",
            body,
            response,
            opts
            |> Keyword.put(:event_revision, task.goal_revision)
            |> Keyword.put(:settlement_next_wake_at, next_wake_at),
            false
          )

        Map.put(response, "event_sequence", event.sequence)

      {:error, reason} ->
        rollback(reason)
    end
  end

  defp settle_task_in_transaction(task_id, run_id, generation, opts) do
    case Repo.get(Task, task_id) do
      %Task{goal_id: goal_id} = task_locator when not is_nil(goal_id) ->
        settle_goal_task!(task_locator, task_id, run_id, generation, opts)

      _ ->
        {:ignored, %{task_id: task_id, run_id: run_id, generation: generation}}
    end
  end

  defp settle_goal_task!(task_locator, task_id, run_id, generation, opts) do
    locked = lock_fenced_terminal_settlement!(task_locator, task_id, run_id, generation)
    %{goal: goal, task: task, run: run} = locked
    mutation_id = settlement_mutation_id(task.id, run.id, generation)

    body = %{
      task_id: task.id,
      run_id: run.id,
      generation: generation,
      state: run.state,
      goal_revision: task.goal_revision
    }

    case replay_command(goal.id, mutation_id, body) do
      {:ok, receipt} ->
        {:replayed, Map.put(receipt.response, "event_sequence", receipt.event.sequence)}

      :missing ->
        commit_task_settlement!(
          Map.merge(locked, %{mutation_id: mutation_id, body: body}),
          opts
        )

      {:error, reason} ->
        rollback(reason)
    end
  end

  defp lock_fenced_terminal_settlement!(task_locator, task_id, run_id, generation) do
    goal = lock_goal!(task_locator.goal_id)

    # Keep settlement compatible with commands that take a WorkItem
    # lock: Goal -> WorkItem -> Tasks (sorted) -> Runs (sorted).
    item =
      if task_locator.work_item_id,
        do: lock_work_item!(task_locator.work_item_id)

    {task, producer} =
      lock_settlement_tasks!(task_id, task_locator.validation_of_task_id)

    if !(settlement_task_owned_by_goal?(task, goal, item) and
           task.work_item_id == task_locator.work_item_id and
           task.validation_of_task_id == task_locator.validation_of_task_id),
       do: rollback(:stale_run)

    {run, producing_run} = lock_settlement_runs!(run_id, task_id, producer)

    if !terminal_attempt_matches?(task, run, generation), do: rollback(:stale_run)

    %{
      goal: goal,
      item: item,
      task: task,
      run: run,
      producer: producer,
      producing_run: producing_run
    }
  end

  defp terminal_attempt_matches?(task, run, generation) do
    not is_nil(run) and run.generation == generation and
      run.state in @terminal_run_states and task.current_generation == generation and
      task.state in @terminal_run_states
  end

  defp commit_task_settlement!(
         %{
           goal: goal,
           item: item,
           task: task,
           run: run,
           producer: producer,
           producing_run: producing_run,
           mutation_id: mutation_id,
           body: body
         },
         opts
       ) do
    Budget.reconcile_reservation!(goal, task, opts)
    mark_harness_session_unavailable!(run, opts)

    terminal =
      if plan_task?(task) do
        ResultEvaluation.terminal_plan_settlement!(goal, task, run, opts)
      else
        ResultEvaluation.terminal_settlement!(
          goal,
          item,
          task,
          run,
          producer,
          producing_run,
          opts
        )
      end

    external_wait =
      if plan_task?(task),
        do: nil,
        else: prepare_external_wait!(goal, item, task, run, terminal, opts)

    terminal = unsupported_external_wait_terminal(terminal, external_wait)

    next_wake_at = terminal_next_wake_at(goal, task, terminal, opts)
    terminal = Map.put(terminal, :next_wake_at, next_wake_at)
    response = settlement_response(goal, task, run, mutation_id, terminal, next_wake_at)

    event =
      append_event!(
        goal,
        mutation_id,
        "task_settled",
        "system:settlement",
        body,
        response,
        opts
        |> Keyword.put(:event_revision, task.goal_revision)
        |> Keyword.put(:settlement_next_wake_at, next_wake_at),
        false
      )

    finalize_external_wait!(external_wait, event, goal, item, task, run, terminal, opts)
    {:created, Map.put(response, "event_sequence", event.sequence)}
  end

  defp settlement_response(goal, task, run, mutation_id, terminal, next_wake_at) do
    %{
      "goal_id" => goal.id,
      "goal_revision" => task.goal_revision,
      "mutation_id" => mutation_id,
      "task_id" => task.id,
      "run_id" => run.id,
      "generation" => run.generation,
      "settlement" => terminal.settlement,
      "result_id" => terminal.result_id,
      "result_kind" => terminal.result_kind,
      "reason" => terminal.reason,
      "blocker" => terminal.blocker,
      "decision_id" => terminal.decision_id,
      "proposed_next_action" => terminal.proposed_next_action,
      "proposed_next_action_status" => if(is_nil(terminal.proposed_next_action), do: nil, else: "proposal_only"),
      "subject_hash" => terminal.subject_hash,
      "evidence_refs" => terminal.evidence_refs,
      "next_wake_at" => nullable_datetime(next_wake_at)
    }
  end

  @doc false
  defdelegate terminal_settlement!(goal, item, task, run, producer, producing_run, opts),
    to: ResultEvaluation

  defp prepare_external_wait!(goal, item, task, _run, terminal, _opts) do
    active_wait =
      if task.purpose == "observe" do
        external_wait_for_observation(goal, item, task)
      else
        Repo.one(
          from(wait in GoalExternalWait,
            where:
              wait.goal_id == ^goal.id and wait.goal_revision == ^task.goal_revision and
                wait.work_item_id == ^item.id and wait.state in ^GoalExternalWait.active_states(),
            lock: "FOR UPDATE"
          )
        )
      end

    case active_wait do
      %GoalExternalWait{} = wait ->
        # A pre-existing active wait cannot be observed without a server-owned
        # checker receipt. Terminalize it rather than rearming model polling.
        {:unsupported, wait}

      nil ->
        case {task.purpose, terminal.result_kind, terminal.blocker} do
          {_purpose, "blocked", %{"kind" => "external"} = blocker} ->
            {:new, blocker}

          _ ->
            nil
        end
    end
  end

  defp external_wait_for_observation(_goal, _item, %Task{purpose: purpose}) when purpose != "observe", do: nil

  defp external_wait_for_observation(goal, item, task) do
    case Repo.one(
           from(wait in GoalExternalWait,
             where:
               wait.goal_id == ^goal.id and wait.goal_revision == ^task.goal_revision and
                 wait.work_item_id == ^item.id and wait.state == "unsupported",
             lock: "FOR UPDATE"
           )
         ) do
      nil ->
        nil

      %GoalExternalWait{} = wait ->
        if external_observation_admission_matches_wait?(goal, item, task, wait),
          do: wait,
          else: rollback(:external_wait_stale)
    end
  end

  defp external_observation_admission_matches_wait?(goal, item, task, wait) do
    expected_action = %{
      "kind" => "observe",
      "resource_id" => wait.resource_id,
      "external_ref" => wait.external_ref
    }

    with true <-
           task.admission_key ==
             Candidates.automatic_admission_mutation_id(
               goal,
               item,
               "observe",
               external_wait_identity(wait)
             ),
         true <- value(task.input || %{}, "purpose") == "observe",
         true <- value(task.input || %{}, "subject") == wait.subject,
         %ContextSnapshot{} = snapshot <- Repo.get(ContextSnapshot, task.context_snapshot_id),
         payload when is_map(payload) <- snapshot.payload,
         true <- snapshot.goal_id == goal.id,
         true <- snapshot.goal_revision == task.goal_revision,
         true <- snapshot.work_item_id == item.id,
         true <- value(payload, "subject") == wait.subject,
         true <- value(payload, "next_action") == expected_action do
      true
    else
      _ -> false
    end
  end

  # External checks require a server-derived Integration receipt contract. The
  # current adapters do not expose that capability, so retain the model result
  # as durable history without turning its selector into a model observation.
  defp create_external_wait!(goal, item, task, run, terminal, blocker, event, opts) do
    task_result = value(run.result || %{}, "task_result")
    subject = value(task_result, "subject")

    %GoalExternalWait{id: Ecto.UUID.generate()}
    |> GoalExternalWait.changeset(%{
      goal_id: goal.id,
      goal_revision: task.goal_revision,
      work_item_id: item.id,
      task_id: task.id,
      run_id: run.id,
      run_generation: run.generation,
      source_ref: %{
        "kind" => "task_result",
        "task_id" => task.id,
        "run_id" => run.id,
        "generation" => run.generation,
        "result_id" => terminal.result_id
      },
      result_id: terminal.result_id,
      result: task_result,
      resource_id: blocker["resource_id"],
      external_ref: blocker["external_ref"],
      subject: subject,
      subject_hash: RequestHash.canonical(subject),
      next_check_at: nil,
      state: "unsupported",
      receipt_event_id: event.id
    })
    |> stamp_insert(now(opts))
    |> Repo.insert!()
  end

  defp finalize_external_wait!(nil, _event, _goal, _item, _task, _run, _terminal, _opts), do: :ok

  defp finalize_external_wait!({:new, blocker}, event, goal, item, task, run, terminal, opts) do
    create_external_wait!(goal, item, task, run, terminal, blocker, event, opts)
    :ok
  end

  defp finalize_external_wait!({:unsupported, _wait}, _event, _goal, _item, _task, _run, _terminal, _opts) do
    # Existing unsupported waits are terminal historical records. Their first
    # settlement event is immutable, so a later Task cannot attach a new one.
    :ok
  end

  defp unsupported_external_wait_terminal(%{result_kind: "progress"} = terminal, {:unsupported, %GoalExternalWait{}}) do
    %{
      terminal
      | settlement: "no_verified_progress",
        reason: "unsupported_external_check",
        wake_at: nil,
        proposed_next_action: nil
    }
  end

  defp unsupported_external_wait_terminal(terminal, {:new, %{"kind" => "external"}}) do
    %{
      terminal
      | reason: "unsupported_external_check",
        wake_at: nil,
        proposed_next_action: nil
    }
  end

  defp unsupported_external_wait_terminal(terminal, {:unsupported, %GoalExternalWait{}}) do
    %{
      terminal
      | reason: "unsupported_external_check",
        wake_at: nil,
        proposed_next_action: nil
    }
  end

  defp unsupported_external_wait_terminal(terminal, _external_wait), do: terminal

  @doc false
  def terminal_next_wake_at(goal, task, terminal, opts) do
    current = now(opts)

    next_wake_at =
      if task.goal_revision == goal.current_revision and goal.state == "active" do
        case terminal.wake_at do
          :immediate -> current
          %DateTime{} = requested -> earliest_future_wake(goal.next_wake_at, requested, current)
          nil -> existing_future_wake(goal.next_wake_at, current)
        end
      else
        existing_future_wake(goal.next_wake_at, current)
      end

    external_wait_wake_at =
      if goal.state == "active", do: external_wait_wake_at(goal, current)

    if next_wake_at == current do
      current
    else
      earliest_future_wake(next_wake_at, external_wait_wake_at, current)
    end
  end

  @doc false
  def external_wait_wake_at(_goal, _current), do: nil

  defp earliest_future_wake(existing, requested, current) do
    case existing_future_wake(existing, current) do
      nil -> requested
      existing when is_nil(requested) -> existing
      existing -> if(DateTime.before?(existing, requested), do: existing, else: requested)
    end
  end

  defp existing_future_wake(%DateTime{} = wake_at, current) do
    if DateTime.after?(wake_at, current), do: wake_at
  end

  defp existing_future_wake(_wake_at, _current), do: nil

  def settle_unstarted_task(task_id, reason, opts \\ [])

  def settle_unstarted_task(task_id, reason, opts) when is_binary(task_id) and is_binary(reason) and is_list(opts) do
    with :ok <- valid_uuid(task_id),
         {:ok, reason} <- required_string(%{reason: reason}, :reason) do
      if reason == "cancelled",
        do: settle_unstarted_cancelled(task_id, reason, opts),
        else: {:error, :invalid_request}
    end
  end

  def settle_unstarted_task(_, _, _), do: {:error, :invalid_request}

  defp settle_unstarted_cancelled(task_id, reason, opts) do
    fn ->
      untrusted_task = Repo.get(Task, task_id) || rollback(:not_found)
      goal = lock_goal!(untrusted_task.goal_id || rollback(:not_found))
      mutation_id = unstarted_settlement_mutation_id(task_id, reason)

      body = %{
        task_id: task_id,
        state: "cancelled",
        reason: reason,
        goal_revision: untrusted_task.goal_revision
      }

      case replay_command(goal.id, mutation_id, body) do
        {:ok, receipt} ->
          {:replayed, receipt.response}

        :missing ->
          release_unstarted_cancelled!(
            goal,
            untrusted_task,
            task_id,
            reason,
            mutation_id,
            body,
            opts
          )

        {:error, error} ->
          rollback(error)
      end
    end
    |> Repo.transaction()
    |> case do
      {:ok, {_disposition, response}} -> {:ok, response}
      {:error, error} -> {:error, error}
    end
  end

  defp release_unstarted_cancelled!(goal, untrusted_task, task_id, reason, mutation_id, body, opts) do
    item = if untrusted_task.work_item_id, do: lock_work_item!(untrusted_task.work_item_id)
    task = lock_task!(task_id)

    if !(settlement_task_owned_by_goal?(task, goal, item) and task.state == "cancelled" and
           not Repo.exists?(from(run in Run, where: run.task_id == ^task.id))) do
      rollback(:invalid_unstarted_settlement)
    end

    if !Recovery.recoverable_historical_unstarted_cancellation?(goal, task.id),
      do: rollback(:invalid_unstarted_settlement)

    reservation =
      Repo.one(
        from(reservation in GoalBudgetReservation,
          where: reservation.goal_id == ^goal.id and reservation.task_id == ^task.id,
          lock: "FOR UPDATE"
        )
      ) || rollback(:not_found)

    if reservation.state != "held", do: rollback(:invalid_unstarted_settlement)

    reservation
    |> GoalBudgetReservation.settle_changeset("released")
    |> stamp_update(now(opts))
    |> Repo.update!()

    response = %{
      "goal_id" => goal.id,
      "goal_revision" => task.goal_revision,
      "task_id" => task.id,
      "reason" => reason,
      "settlement" => "released_without_run"
    }

    event =
      append_event!(
        goal,
        mutation_id,
        "task_unstarted_settled",
        "system:goal_control",
        body,
        response,
        Keyword.put(opts, :event_revision, task.goal_revision),
        false
      )

    {:created, Map.put(response, "event_sequence", event.sequence)}
  end

  @doc false
  def lock_settlement_tasks!(task_id, validation_of_task_id) do
    ids =
      [task_id, validation_of_task_id]
      |> Enum.filter(&valid_uuid?/1)
      |> Enum.uniq()
      |> Enum.sort()

    tasks =
      from(task in Task,
        where: task.id in ^ids,
        order_by: [asc: task.id],
        lock: "FOR UPDATE"
      )
      |> Repo.all()
      |> Map.new(&{&1.id, &1})

    task = Map.get(tasks, task_id) || rollback(:not_found)
    {task, Map.get(tasks, task.validation_of_task_id)}
  end

  @doc false
  def lock_settlement_runs!(run_id, task_id, producer) do
    producing_run_id =
      case producer do
        %Task{} ->
          Repo.one(
            from(run in Run,
              where:
                run.task_id == ^producer.id and run.generation == ^producer.current_generation and
                  run.state == "completed",
              select: run.id
            )
          )

        _ ->
          nil
      end

    ids =
      [run_id, producing_run_id]
      |> Enum.filter(&valid_uuid?/1)
      |> Enum.uniq()
      |> Enum.sort()

    runs =
      from(run in Run,
        where: run.id in ^ids,
        order_by: [asc: run.id],
        lock: "FOR UPDATE"
      )
      |> Repo.all()
      |> Map.new(&{&1.id, &1})

    run = Map.get(runs, run_id)

    if is_nil(run) or run.task_id != task_id do
      {nil, nil}
    else
      {run, Map.get(runs, producing_run_id)}
    end
  end

  @doc false
  def settlement_task_owned_by_goal?(task, goal, nil) do
    plan_task?(task) and task.goal_id == goal.id
  end

  def settlement_task_owned_by_goal?(task, goal, item) do
    task.goal_id == goal.id and task.work_item_id == item.id and item.goal_id == goal.id
  end

  defp unstarted_settlement_mutation_id(task_id, reason) do
    mutation_id("unstarted-settlement", [task_id, reason])
  end

  defp late_validation_outcome_mutation_id(task_id, run_id, generation) do
    mutation_id("late-validation-outcome", [task_id, run_id, Integer.to_string(generation)])
  end

  @doc false
  defdelegate external_wait_identity(wait), to: GoalExternalWait
end
