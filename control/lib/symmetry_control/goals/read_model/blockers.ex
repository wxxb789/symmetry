defmodule SymmetryControl.Goals.ReadModel.Blockers do
  @moduledoc false

  alias SymmetryControl.Goals.ReadModel.Accounting
  alias SymmetryControl.Goals.ReadModel.Completion
  alias SymmetryControl.Goals.ReadModel.Support

  @runtime_bound_states ["assigned", "claimed", "running"]
  @settlement_attention_states [
    "awaiting_validation",
    "no_verified_progress",
    "repair_required",
    "replan_required",
    "failed",
    "invalid_task_result",
    "missing_result"
  ]

  def blockers(projection) do
    []
    |> add_blocker(waiting_decision_blocker(projection.decisions, projection.current_revision))
    |> add_blocker(waiting_dependency_blocker(projection))
    |> add_blocker(automatic_baseline_missing_blocker(projection))
    |> add_blocker(automatic_baseline_dependency_blocker(projection))
    |> add_blocker(validation_failed_blocker(projection))
    |> add_blocker(stale_context_blocker(projection.current_tasks, projection.current_revision))
    |> add_blocker(runtime_unavailable_blocker(projection))
    |> add_blocker(automatic_admission_blocked_blocker(projection))
    |> add_blocker(automatic_reconciliation_deferred_blocker(projection))
    |> add_blocker(unsupported_external_check_blocker(projection))
    |> add_blocker(waiting_external_blocker(projection))
    |> add_blocker(Completion.integration_outcome_required_blocker(projection))
    |> add_blocker(Completion.final_acceptance_readiness_blocker(projection))
    |> add_blocker(Accounting.budget_blocker(projection))
    |> Enum.sort_by(& &1.reason)
  end

  # Settlement receipts gate attention and receipt-derived external blockers,
  # but never directly become completion blockers. Currentness is tied to the
  # WorkItem's latest admitted Task, not event order: a terminal receipt may
  # arrive after a replacement admission is durable.
  def current_task_settlements(projection) do
    if Support.map_value(projection.goal, :state) in Support.terminal_goal_states() do
      []
    else
      projection.task_settled_events
      |> Enum.sort_by(fn event ->
        {Support.map_value(event, :sequence), Support.map_value(event, :id)}
      end)
      |> Enum.reduce(%{}, fn event, attention ->
        case current_task_settlement_entry(projection, event) do
          nil -> attention
          entry -> Map.put_new(attention, {entry.task_id, entry.run_id, entry.generation}, entry)
        end
      end)
      |> Map.values()
      |> Enum.sort_by(&{&1.event_sequence, &1.event_id})
    end
  end

  def settlement_attention(projection) do
    if Support.map_value(projection.goal, :state) in Support.terminal_goal_states() do
      []
    else
      open_decision_ids =
        projection.decisions
        |> Enum.filter(
          &(Support.map_value(&1, :goal_revision) == projection.current_revision and
              Support.map_value(&1, :state) == "open")
        )
        |> MapSet.new(&Support.map_value(&1, :id))

      Enum.filter(projection.settled_receipts, fn receipt ->
        settlement_attention?(
          receipt.settlement,
          receipt.blocker,
          open_decision_ids,
          receipt.decision_id
        )
      end)
    end
  end

  defp waiting_decision_blocker(decisions, current_revision) do
    rows =
      Enum.filter(
        decisions,
        &(Support.map_value(&1, :goal_revision) == current_revision and
            Support.map_value(&1, :state) == "open")
      )

    if rows == [] do
      nil
    else
      blocker("waiting_decision", rows, :id, fn row ->
        %{
          decision_id: Support.map_value(row, :id),
          kind: Support.map_value(row, :kind),
          work_item_id: Support.map_value(row, :work_item_id)
        }
      end)
    end
  end

  defp waiting_dependency_blocker(projection) do
    required_rows =
      projection.current_dependencies
      |> Enum.filter(
        &MapSet.member?(
          Completion.completion_relevant_item_ids(projection),
          Support.map_value(&1, :work_item_id)
        )
      )
      |> Enum.reject(&Map.has_key?(projection.accepted, Support.map_value(&1, :depends_on_id)))

    integration_rows = waiting_integration_dependency_rows(projection)

    rows = Enum.uniq_by(required_rows ++ integration_rows, &dependency_key/1)

    if rows == [] do
      nil
    else
      blocker("waiting_dependency", rows, :work_item_id, fn row ->
        %{
          work_item_id: Support.map_value(row, :work_item_id),
          depends_on_id: Support.map_value(row, :depends_on_id),
          revision: projection.current_revision
        }
      end)
    end
  end

  defp waiting_integration_dependency_rows(projection) do
    candidates = Completion.accepted_integration_outcomes(projection)

    if candidates != [] and
         not Enum.any?(candidates, fn candidate ->
           Completion.integration_item_dependencies_satisfied?(projection, candidate.work_item_id)
         end) do
      candidates
      |> Enum.flat_map(fn candidate ->
        relevant_ids = Completion.completion_relevant_item_ids(projection, candidate.work_item_id)

        Enum.filter(
          projection.current_dependencies,
          &(MapSet.member?(relevant_ids, Support.map_value(&1, :work_item_id)) and
              not Map.has_key?(projection.accepted, Support.map_value(&1, :depends_on_id)))
        )
      end)
      |> Enum.uniq_by(&dependency_key/1)
    else
      []
    end
  end

  defp dependency_key(row) do
    {Support.map_value(row, :work_item_id), Support.map_value(row, :depends_on_id)}
  end

  defp automatic_baseline_missing_blocker(projection) do
    if automatic_execution?(projection.revision) do
      rows =
        projection.current_work_items
        |> Enum.filter(&unstarted_current_item?(projection, &1))
        |> Enum.filter(fn item ->
          is_nil(Support.map_value(item, :baseline_subject)) and
            is_nil(Support.map_value(item, :baseline_dependency_id))
        end)

      if rows == [] do
        nil
      else
        blocker("automatic_baseline_missing", rows, :id, fn row ->
          %{
            work_item_id: Support.map_value(row, :id),
            reason: "missing_explicit_baseline"
          }
        end)
      end
    end
  end

  defp automatic_baseline_dependency_blocker(projection) do
    if automatic_execution?(projection.revision) do
      rows =
        projection.current_work_items
        |> Enum.filter(&unstarted_current_item?(projection, &1))
        |> Enum.filter(fn item ->
          dependency_id = Support.map_value(item, :baseline_dependency_id)
          not is_nil(dependency_id) and not Map.has_key?(projection.accepted, dependency_id)
        end)

      if rows == [] do
        nil
      else
        blocker("automatic_baseline_dependency", rows, :id, fn row ->
          %{
            work_item_id: Support.map_value(row, :id),
            baseline_dependency_id: Support.map_value(row, :baseline_dependency_id),
            reason: "baseline_dependency_not_accepted"
          }
        end)
      end
    end
  end

  defp automatic_execution?(revision) do
    Support.value(Support.map_value(revision, :execution_policy, %{}), :automatic_execution, false) ==
      true
  end

  defp unstarted_current_item?(projection, item) do
    item_id = Support.map_value(item, :id)

    not Map.has_key?(projection.accepted, item_id) and
      not Enum.any?(
        projection.current_tasks,
        &(Support.map_value(&1, :work_item_id) == item_id and
            Support.map_value(&1, :goal_revision) == projection.current_revision)
      )
  end

  defp validation_failed_blocker(projection) do
    rows =
      Enum.filter(
        projection.current_outcomes,
        &(Support.map_value(&1, :goal_revision) == projection.current_revision and
            Support.map_value(&1, :disposition) == "rejected" and
            not Map.has_key?(projection.accepted, Support.map_value(&1, :work_item_id)))
      )

    if rows == [] do
      nil
    else
      blocker("validation_failed", rows, :work_item_id, fn row ->
        %{
          outcome_id: Support.map_value(row, :id),
          work_item_id: Support.map_value(row, :work_item_id),
          reason: Support.present(Support.map_value(row, :reason))
        }
      end)
    end
  end

  defp stale_context_blocker(tasks, current_revision) do
    rows =
      Enum.filter(tasks, fn task ->
        Support.map_value(task, :state) in Support.nonterminal_task_states() and
          (Support.map_value(task, :goal_revision) not in [nil, current_revision] or
             (Support.goal_task?(task) and is_nil(Support.map_value(task, :context_snapshot_id))))
      end)

    if rows == [] do
      nil
    else
      blocker("stale_context", rows, :id, fn row ->
        %{
          task_id: Support.map_value(row, :id),
          task_revision: Support.map_value(row, :goal_revision),
          revision: current_revision
        }
      end)
    end
  end

  defp runtime_unavailable_blocker(projection) do
    runtimes_by_id = Map.new(projection.runtimes, &{Support.map_value(&1, :id), &1})

    runs_by_task_generation =
      Map.new(projection.current_runs, fn run ->
        {{Support.map_value(run, :task_id), Support.map_value(run, :generation)}, run}
      end)

    rows =
      projection.current_tasks
      |> Enum.filter(fn task ->
        Support.map_value(task, :goal_revision) == projection.current_revision and
          Support.map_value(task, :state) in @runtime_bound_states
      end)
      |> Enum.flat_map(fn task ->
        run =
          Map.get(
            runs_by_task_generation,
            {Support.map_value(task, :id), Support.map_value(task, :current_generation)}
          )

        runtime = run && Map.get(runtimes_by_id, Support.map_value(run, :runtime_id))

        if current_runtime_run?(task, run) and is_map(runtime) and
             Support.map_value(runtime, :status) not in ["online", nil],
           do: [run],
           else: []
      end)

    if rows == [] do
      nil
    else
      blocker("runtime_unavailable", rows, :id, fn row ->
        %{
          run_id: Support.map_value(row, :id),
          runtime_id: Support.map_value(row, :runtime_id)
        }
      end)
    end
  end

  defp current_runtime_run?(task, run) when is_map(task) and is_map(run) do
    Support.map_value(run, :generation) == Support.map_value(task, :current_generation) and
      Support.map_value(run, :state) in @runtime_bound_states
  end

  defp current_runtime_run?(_task, _run), do: false

  defp automatic_admission_blocked_blocker(projection) do
    rows =
      Enum.filter(
        projection.automatic_admission_blocked_events,
        &automatic_admission_blocked_event_relevant?(projection, &1)
      )

    if rows == [] do
      nil
    else
      blocker("automatic_admission_blocked", rows, :id, fn event ->
        payload = Support.map_value(event, :payload, %{})
        response = Support.map_value(event, :response, %{})

        %{
          event_id: Support.map_value(event, :id),
          work_item_id: Support.value(payload, :work_item_id),
          purpose: Support.value(payload, :purpose),
          candidate_identity: Support.value(payload, :candidate_identity),
          source_identity: Support.value(payload, :source_identity),
          reason: Support.value(response, :reason, Support.value(payload, :reason))
        }
      end)
    end
  end

  defp automatic_admission_blocked_event_relevant?(projection, event) do
    payload = Support.map_value(event, :payload, %{})
    work_item_id = Support.value(payload, :work_item_id)
    admission_key = Support.value(payload, :admission_key)

    base? =
      Support.map_value(projection.goal, :state) not in Support.terminal_goal_states() and
        Support.map_value(event, :revision) == projection.current_revision and
        Support.map_value(event, :kind) == "automatic_admission_blocked"

    if is_nil(work_item_id) do
      base? and
        Enum.any?(
          projection.current_work_items,
          &(not Map.has_key?(projection.accepted, Support.map_value(&1, :id)))
        )
    else
      base? and
        not Map.has_key?(projection.accepted, work_item_id) and
        not Enum.any?(projection.current_tasks, fn task ->
          automatic_admission_blocker_replaced?(
            task,
            event,
            work_item_id,
            admission_key,
            projection.current_revision
          )
        end)
    end
  end

  defp automatic_admission_blocker_replaced?(task, event, work_item_id, admission_key, current_revision) do
    Support.map_value(task, :goal_revision) == current_revision and
      Support.map_value(task, :work_item_id) == work_item_id and
      (Support.map_value(task, :admission_key) == admission_key or
         (Support.map_value(task, :purpose) ==
            Support.value(Support.map_value(event, :payload, %{}), :purpose) and
            inserted_after?(
              Support.map_value(task, :inserted_at),
              Support.map_value(event, :inserted_at)
            )))
  end

  defp inserted_after?(%DateTime{} = task_inserted_at, %DateTime{} = event_inserted_at),
    do: DateTime.compare(task_inserted_at, event_inserted_at) != :lt

  defp inserted_after?(%NaiveDateTime{} = task_inserted_at, %NaiveDateTime{} = event_inserted_at),
    do: NaiveDateTime.compare(task_inserted_at, event_inserted_at) != :lt

  defp inserted_after?(_task_inserted_at, _event_inserted_at), do: false

  defp automatic_reconciliation_deferred_blocker(projection) do
    event =
      projection.automatic_reconciliation_deferred_events
      |> Enum.filter(fn event ->
        Support.map_value(projection.goal, :state) == "active" and
          not is_nil(Support.map_value(projection.goal, :next_wake_at)) and
          Support.map_value(event, :revision) == projection.current_revision and
          Support.map_value(event, :kind) == "automatic_reconciliation_deferred"
      end)
      |> List.last()

    if is_nil(event) do
      nil
    else
      payload = Support.map_value(event, :payload, %{})
      response = Support.map_value(event, :response, %{})

      blocker("automatic_reconciliation_deferred", [event], :id, fn _event ->
        %{
          event_id: Support.map_value(event, :id),
          reason: Support.value(response, :reason, Support.value(payload, :reason)),
          next_wake_at: Support.map_value(projection.goal, :next_wake_at)
        }
      end)
    end
  end

  defp unsupported_external_check_blocker(projection) do
    rows =
      Enum.filter(projection.external_waits, fn wait ->
        Support.map_value(wait, :goal_revision) == projection.current_revision and
          Support.map_value(wait, :state) == "unsupported" and
          not Map.has_key?(projection.accepted, Support.map_value(wait, :work_item_id))
      end)

    if rows == [] do
      nil
    else
      blocker("unsupported_external_check", rows, :id, fn row ->
        %{
          external_wait_id: Support.map_value(row, :id),
          work_item_id: Support.map_value(row, :work_item_id),
          task_id: Support.map_value(row, :task_id),
          run_id: Support.map_value(row, :run_id),
          generation: Support.map_value(row, :run_generation),
          result_id: Support.map_value(row, :result_id),
          resource_id: Support.map_value(row, :resource_id),
          external_ref: Support.map_value(row, :external_ref),
          state: "unsupported"
        }
      end)
    end
  end

  defp waiting_external_blocker(projection) do
    unsupported_work_item_ids =
      projection.external_waits
      |> Enum.filter(&(Support.map_value(&1, :state) == "unsupported"))
      |> MapSet.new(&Support.map_value(&1, :work_item_id))

    rows =
      Enum.filter(projection.current_work_items, fn item ->
        external_available = Support.map_value(item, :external_available, true)

        not Map.has_key?(projection.accepted, Support.map_value(item, :id)) and
          not MapSet.member?(unsupported_work_item_ids, Support.map_value(item, :id)) and
          (external_available == false or
             Enum.any?(projection.settled_receipts, fn receipt ->
               receipt.work_item_id == Support.map_value(item, :id) and
                 receipt.settlement == "blocked" and
                 Support.external_blocker?(receipt.blocker)
             end))
      end)

    if rows == [] do
      nil
    else
      blocker("waiting_external", rows, :id, fn row ->
        %{
          work_item_id: Support.map_value(row, :id),
          external_id: Support.map_value(row, :external_id)
        }
      end)
    end
  end

  defp blocker(reason, rows, key, detail_fun) do
    %{
      reason: reason,
      count: length(rows),
      ids: rows |> Enum.map(&Support.map_value(&1, key)) |> Enum.reject(&is_nil/1) |> Enum.uniq(),
      details: Enum.map(rows, detail_fun)
    }
  end

  defp add_blocker(blockers, nil), do: blockers
  defp add_blocker(blockers, blocker), do: [blocker | blockers]

  defp current_task_settlement_entry(projection, event) do
    current_revision = projection.current_revision
    goal_id = Support.map_value(projection.goal, :id)
    payload = Support.map_value(event, :payload)
    response = Support.map_value(event, :response)

    with "task_settled" <- Support.map_value(event, :kind),
         ^current_revision <- Support.map_value(event, :revision),
         {:ok, ^current_revision} <-
           Support.matching_receipt_field(payload, response, :goal_revision),
         {:ok, task_id} <- Support.matching_receipt_field(payload, response, :task_id),
         {:ok, run_id} <- Support.matching_receipt_field(payload, response, :run_id),
         {:ok, generation} <- Support.matching_receipt_field(payload, response, :generation),
         %{} = task <- Map.get(projection.tasks_by_id, task_id),
         %{} = run <- Map.get(projection.runs_by_id, run_id),
         ^goal_id <- Support.map_value(task, :goal_id),
         ^current_revision <- Support.map_value(task, :goal_revision),
         ^generation <- Support.map_value(task, :current_generation),
         ^task_id <- Support.map_value(run, :task_id),
         ^generation <- Support.map_value(run, :generation),
         true <- Support.map_value(payload, :state) == Support.map_value(run, :state),
         true <- Support.map_value(task, :state) in Support.terminal_task_states(),
         true <- Support.map_value(run, :state) in Support.terminal_task_states(),
         settlement when is_binary(settlement) <- Support.value(response, :settlement) do
      task_settlement_entry(projection, event, response, task, run, settlement)
    else
      _ -> nil
    end
  end

  defp task_settlement_entry(projection, event, response, task, run, settlement) do
    if is_nil(Support.map_value(task, :work_item_id)) do
      if Support.planning_task?(task, projection.current_revision) and
           latest_planning_task_id(projection.tasks_by_id, projection.current_revision) ==
             Support.map_value(task, :id) do
        settlement_entry(projection, event, response, task, run, settlement, nil, false)
      end
    else
      work_item_task_settlement_entry(projection, event, response, task, run, settlement)
    end
  end

  defp work_item_task_settlement_entry(projection, event, response, task, run, settlement) do
    work_item_id = Support.map_value(task, :work_item_id)
    task_id = Support.map_value(task, :id)

    with %{} = item <- Map.get(projection.current_work_items_by_id, work_item_id),
         true <- Support.map_value(item, :orchestration_task_id) == task_id,
         false <- Map.has_key?(projection.accepted, work_item_id) do
      settlement_entry(projection, event, response, task, run, settlement, item, true)
    else
      _ -> nil
    end
  end

  defp latest_planning_task_id(tasks_by_id, current_revision) do
    tasks_by_id
    |> Map.values()
    |> Enum.filter(&Support.planning_task?(&1, current_revision))
    |> Enum.sort_by(fn task ->
      {Support.map_value(task, :inserted_at), Support.map_value(task, :id)}
    end)
    |> List.last()
    |> Support.map_value(:id)
  end

  defp settlement_entry(projection, event, response, task, run, settlement, item, work_item?) do
    %{
      event_id: Support.map_value(event, :id),
      event_sequence: Support.map_value(event, :sequence),
      goal_revision: projection.current_revision,
      work_item_id: if(work_item?, do: Support.map_value(task, :work_item_id)),
      task_id: Support.map_value(task, :id),
      run_id: Support.map_value(run, :id),
      generation: Support.map_value(run, :generation),
      required?: if(work_item?, do: Support.map_value(item, :required, true), else: false),
      settlement: settlement,
      reason: Support.present(Support.value(response, :reason)),
      result_id: Support.value(response, :result_id),
      result_kind: Support.value(response, :result_kind),
      decision_id: Support.value(response, :decision_id),
      purpose: Support.map_value(task, :purpose),
      blocker: Support.blocker_projection(Support.value(response, :blocker)),
      proposed_next_action: Support.sanitize(Support.value(response, :proposed_next_action), 4_000),
      proposed_next_action_status: Support.value(response, :proposed_next_action_status),
      subject_hash: Support.digest(Support.value(response, :subject_hash)),
      evidence_refs: Support.list_value(response, :evidence_refs)
    }
  end

  defp settlement_attention?(settlement, _blocker, _open_decision_ids, _decision_id)
       when settlement in @settlement_attention_states, do: true

  defp settlement_attention?("blocked", blocker, open_decision_ids, _decision_id),
    do: disposition_required_blocker?(blocker, open_decision_ids)

  defp settlement_attention?(_settlement, _blocker, _open_decision_ids, _decision_id), do: false

  defp disposition_required_blocker?(blocker, open_decision_ids) when is_map(blocker) do
    case Support.value(blocker, :kind) do
      "environment" -> true
      "decision" -> MapSet.member?(open_decision_ids, Support.value(blocker, :decision_id))
      _ -> false
    end
  end

  defp disposition_required_blocker?(_blocker, _open_decision_ids), do: false
end
