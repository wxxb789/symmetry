defmodule SymmetryControl.Goals.ReadModel.Records do
  @moduledoc false

  alias SymmetryControl.Goals.ReadModel.Support

  @active_task_states [
    "queued",
    "assigned",
    "claimed",
    "running",
    "waiting_for_input",
    "paused",
    "cancelling"
  ]

  def lifecycle_projection(state) do
    %{
      state: state,
      terminal?: state in Support.terminal_goal_states(),
      scheduling_paused?: state != "active",
      immutable?: state in Support.terminal_goal_states()
    }
  end

  def revision_projection(nil), do: nil

  def revision_projection(revision) do
    context_limit = Support.context_limit()

    sanitize_field = fn key ->
      revision |> Support.map_value(key) |> Support.sanitize(context_limit)
    end

    %{
      revision: Support.map_value(revision, :revision),
      objective: Support.map_value(revision, :objective),
      non_goals: Support.list_value(revision, :non_goals),
      acceptance_contract: sanitize_field.(:acceptance_contract),
      authority_policy: sanitize_field.(:authority_policy),
      execution_policy: sanitize_field.(:execution_policy),
      context_manifest: sanitize_field.(:context_manifest),
      inserted_at: Support.map_value(revision, :inserted_at)
    }
  end

  def item_projection(projection, item) do
    id = Support.map_value(item, :id)
    receipt = Map.get(projection.accepted, id)
    item_execution = Map.get(projection.execution, id)
    node = Enum.find(projection.graph.nodes, &(&1.id == id))

    Support.maybe_put(
      %{
        id: id,
        number: Support.map_value(item, :number),
        title: Support.map_value(item, :title),
        description: Support.map_value(item, :description),
        status: Support.map_value(item, :status),
        board_status: Support.map_value(item, :status),
        required?: Support.map_value(item, :required, true),
        priority: Support.map_value(item, :priority),
        position: Support.map_value(item, :position),
        assignee_type: Support.map_value(item, :assignee_type),
        assignee_name: Support.map_value(item, :assignee_name),
        agent_profile: Support.map_value(item, :agent_profile),
        workspace: Support.map_value(item, :workspace),
        admitted_revision: Support.map_value(item, :admitted_revision),
        repository_resource_id: Support.map_value(item, :repository_resource_id),
        goal_revision: Support.map_value(item, :admitted_revision),
        baseline: baseline_projection(item),
        integration: Support.map_value(item, :integration, false) == true,
        change_target: item |> Support.map_value(:change_target) |> Support.sanitize(Support.context_limit()),
        accepted?: not is_nil(receipt),
        accepted_outcome: receipt && outcome_projection(receipt),
        execution: item_execution,
        blockers: if(node, do: node.blockers, else: [])
      },
      :current_revision,
      projection.current_revision
    )
  end

  def historical_work_item_projection(item) do
    %{
      id: Support.map_value(item, :id),
      number: Support.map_value(item, :number),
      title: Support.map_value(item, :title),
      status: Support.map_value(item, :status),
      board_status: Support.map_value(item, :status),
      required?: Support.map_value(item, :required, true),
      admitted_revision: Support.map_value(item, :admitted_revision),
      orchestration_task_id: Support.map_value(item, :orchestration_task_id),
      inserted_at: Support.map_value(item, :inserted_at),
      updated_at: Support.map_value(item, :updated_at),
      historical?: true
    }
  end

  def dependency_projection(dependency) do
    %{
      id: Support.map_value(dependency, :id),
      goal_id: Support.map_value(dependency, :goal_id),
      work_item_id: Support.map_value(dependency, :work_item_id),
      depends_on_id: Support.map_value(dependency, :depends_on_id),
      inserted_at: Support.map_value(dependency, :inserted_at),
      historical?: true
    }
  end

  def graph_projection(work_items, dependencies, accepted, current_revision) do
    nodes =
      Enum.map(work_items, fn item ->
        id = Support.map_value(item, :id)

        %{
          id: id,
          number: Support.map_value(item, :number),
          title: Support.map_value(item, :title),
          required?: Support.map_value(item, :required, true),
          board_status: Support.map_value(item, :status),
          accepted?: Map.has_key?(accepted, id),
          blockers: []
        }
      end)

    edges =
      Enum.map(dependencies, fn dependency ->
        work_item_id = Support.map_value(dependency, :work_item_id)
        depends_on_id = Support.map_value(dependency, :depends_on_id)
        satisfied? = Map.has_key?(accepted, depends_on_id)

        %{
          id: Support.map_value(dependency, :id),
          work_item_id: work_item_id,
          depends_on_id: depends_on_id,
          from: work_item_id,
          to: depends_on_id,
          satisfied?: satisfied?,
          blocker: if(satisfied?, do: nil, else: "waiting_dependency"),
          revision: current_revision
        }
      end)

    blocked_by_dependency =
      edges
      |> Enum.reject(& &1.satisfied?)
      |> Enum.group_by(& &1.work_item_id)

    nodes =
      Enum.map(nodes, fn node ->
        blockers =
          if Map.has_key?(blocked_by_dependency, node.id), do: ["waiting_dependency"], else: []

        %{node | blockers: blockers}
      end)

    %{nodes: nodes, edges: edges, cycle_detected?: cycle?(edges)}
  end

  def outcome_projection(outcome) do
    %{
      id: Support.map_value(outcome, :id),
      goal_id: Support.map_value(outcome, :goal_id),
      goal_revision: Support.map_value(outcome, :goal_revision),
      work_item_id: Support.map_value(outcome, :work_item_id),
      producing_task_id: Support.map_value(outcome, :producing_task_id),
      producing_run_id: Support.map_value(outcome, :producing_run_id),
      producing_result_id: Support.map_value(outcome, :producing_result_id),
      validation_task_id: Support.map_value(outcome, :validation_task_id),
      candidate_subject: Support.sanitize(Support.map_value(outcome, :candidate_subject), 4_000),
      subject_hash: Support.digest(Support.map_value(outcome, :subject_hash)),
      evidence_ids: Support.list_value(outcome, :evidence_ids),
      disposition: Support.map_value(outcome, :disposition),
      reason: Support.present(Support.map_value(outcome, :reason)),
      decision_id: Support.map_value(outcome, :decision_id),
      inserted_at: Support.map_value(outcome, :inserted_at)
    }
  end

  def decision_projection(decision, current_revision) do
    %{
      id: Support.map_value(decision, :id),
      goal_revision: Support.map_value(decision, :goal_revision),
      work_item_id: Support.map_value(decision, :work_item_id),
      kind: Support.map_value(decision, :kind),
      state: Support.map_value(decision, :state),
      open?:
        Support.map_value(decision, :state) == "open" and
          Support.map_value(decision, :goal_revision) == current_revision,
      question: Support.truncate(Support.map_value(decision, :question), 2_000),
      options: Support.sanitize(Support.map_value(decision, :options, []), 8_000),
      resolution: Support.sanitize(Support.map_value(decision, :resolution), 8_000),
      expires_at: Support.map_value(decision, :expires_at),
      inserted_at: Support.map_value(decision, :inserted_at),
      updated_at: Support.map_value(decision, :updated_at)
    }
  end

  def execution_by_work_item(work_items, tasks, runs, runtimes) do
    runtime_by_id = Map.new(runtimes, &{Support.map_value(&1, :id), &1})
    latest_tasks = latest_tasks_by_work_item(tasks)
    latest_runs = latest_runs_by_task(runs)

    Map.new(work_items, fn item ->
      item_id = Support.map_value(item, :id)
      task = Map.get(latest_tasks, item_id)
      run = task && Map.get(latest_runs, Support.map_value(task, :id))
      runtime = run && Map.get(runtime_by_id, Support.map_value(run, :runtime_id))
      {item_id, execution_projection(task, run, runtime, item)}
    end)
  end

  def goal_execution_projection(tasks, runs) do
    states = Enum.map(tasks, &Support.map_value(&1, :state))
    run_states = Enum.map(runs, &Support.map_value(&1, :state))
    nonterminal = Support.nonterminal_task_states()

    %{
      task_count: length(tasks),
      active_task_count: Enum.count(states, &(&1 in @active_task_states)),
      nonterminal_task_count: Enum.count(states, &(&1 in nonterminal)),
      terminal_task_count: Enum.count(states, &(&1 not in nonterminal)),
      run_count: length(runs),
      active_run_count: Enum.count(run_states, &(&1 in @active_task_states)),
      states: Enum.frequencies(states),
      run_states: Enum.frequencies(run_states)
    }
  end

  def planning_execution_projection(tasks, runs, runtimes) do
    task =
      tasks
      |> Enum.filter(&Support.planning_task?(&1, Support.map_value(&1, :goal_revision)))
      |> Enum.sort_by(fn row ->
        {Support.map_value(row, :inserted_at), Support.map_value(row, :id)}
      end)
      |> List.last()

    run =
      if task do
        runs
        |> Enum.filter(&(Support.map_value(&1, :task_id) == Support.map_value(task, :id)))
        |> Enum.sort_by(fn row ->
          {Support.map_value(row, :generation), Support.map_value(row, :id)}
        end)
        |> List.last()
      end

    runtime =
      if run do
        Enum.find(runtimes, &(Support.map_value(&1, :id) == Support.map_value(run, :runtime_id)))
      end

    execution_projection(task, run, runtime, nil)
  end

  def event_projection(event) do
    %{
      id: Support.map_value(event, :id),
      goal_id: Support.map_value(event, :goal_id),
      sequence: Support.map_value(event, :sequence),
      kind: Support.map_value(event, :kind),
      actor_ref: Support.map_value(event, :actor_ref),
      revision: Support.map_value(event, :revision),
      request_hash: Support.digest(Support.map_value(event, :request_hash)),
      request_hash_version: Support.map_value(event, :request_hash_version),
      payload: event_payload(Support.map_value(event, :payload)),
      response: event_response(Support.map_value(event, :response)),
      inserted_at: Support.map_value(event, :inserted_at)
    }
  end

  def external_wait_projection(wait) do
    context_limit = Support.context_limit()

    %{
      id: Support.map_value(wait, :id),
      goal_revision: Support.map_value(wait, :goal_revision),
      work_item_id: Support.map_value(wait, :work_item_id),
      task_id: Support.map_value(wait, :task_id),
      run_id: Support.map_value(wait, :run_id),
      generation: Support.map_value(wait, :run_generation),
      result_id: Support.map_value(wait, :result_id),
      state: Support.map_value(wait, :state),
      reason: if(Support.map_value(wait, :state) == "unsupported", do: "unsupported_external_check"),
      resource_id: Support.map_value(wait, :resource_id),
      external_ref: Support.map_value(wait, :external_ref),
      subject: Support.sanitize(Support.map_value(wait, :subject), context_limit),
      source_ref: Support.sanitize(Support.map_value(wait, :source_ref), context_limit),
      next_check_at: Support.map_value(wait, :next_check_at),
      check_seq: Support.map_value(wait, :check_seq),
      receipt_event_id: Support.map_value(wait, :receipt_event_id),
      inserted_at: Support.map_value(wait, :inserted_at),
      updated_at: Support.map_value(wait, :updated_at)
    }
  end

  def context_projection(snapshot, _opts) do
    %{
      id: Support.map_value(snapshot, :id),
      goal_id: Support.map_value(snapshot, :goal_id),
      work_item_id: Support.map_value(snapshot, :work_item_id),
      goal_revision: Support.map_value(snapshot, :goal_revision),
      schema_version: Support.map_value(snapshot, :schema_version),
      content_hash: Support.digest(Support.map_value(snapshot, :content_hash)),
      payload: Support.sanitize(Support.map_value(snapshot, :payload), Support.context_limit()),
      inserted_at: Support.map_value(snapshot, :inserted_at)
    }
  end

  defp baseline_projection(item) do
    cond do
      is_map(Support.map_value(item, :baseline_subject)) ->
        %{kind: "subject", subject: Support.map_value(item, :baseline_subject)}

      is_binary(Support.map_value(item, :baseline_dependency_id)) ->
        %{kind: "dependency", work_item_id: Support.map_value(item, :baseline_dependency_id)}

      true ->
        nil
    end
  end

  defp cycle?(edges) do
    adjacency = Enum.group_by(edges, & &1.from, & &1.to)

    Enum.any?(Map.keys(adjacency), fn node -> reachable?(node, node, adjacency, MapSet.new()) end)
  end

  defp reachable?(start, node, adjacency, seen) do
    node in MapSet.to_list(seen) or
      Enum.any?(Map.get(adjacency, node, []), fn next ->
        next == start or reachable?(start, next, adjacency, MapSet.put(seen, node))
      end)
  end

  defp execution_projection(nil, nil, nil, _work_item), do: nil

  defp execution_projection(task, run, runtime, work_item) do
    state = execution_state(task, run)

    %{
      task: task && task_projection(task),
      run: run && run_projection(run),
      runtime: runtime && runtime_projection(runtime),
      state: state,
      terminal?: terminal_execution?(state),
      pending_assignment: pending_assignment_projection(task, work_item),
      source: :task_run_records
    }
  end

  defp execution_state(task, run) do
    case Support.map_value(task, :state) do
      "queued" -> "queued"
      _ -> Support.map_value(run, :state) || Support.map_value(task, :state)
    end
  end

  defp pending_assignment_projection(task, work_item) do
    if Support.map_value(task, :state) == "queued" do
      %{
        repository_resource_id: pending_assignment_repository_resource_id(task, work_item),
        agent_profile: Support.map_value(task, :agent_profile),
        workspace: Support.map_value(task, :workspace),
        requested_session_id: Support.map_value(task, :requested_session_id),
        handoff_source_run_id: Support.map_value(task, :handoff_source_run_id),
        machine_affinity:
          if(is_nil(Support.map_value(task, :handoff_source_run_id)),
            do: nil,
            else: "handoff_source_machine"
          )
      }
    end
  end

  defp pending_assignment_repository_resource_id(_task, work_item) when is_map(work_item),
    do: Support.map_value(work_item, :repository_resource_id)

  defp pending_assignment_repository_resource_id(task, nil) do
    task
    |> Support.map_value(:input, %{})
    |> Support.map_value(:subject, %{})
    |> Support.map_value(:resource_id)
  end

  defp task_projection(task) do
    %{
      id: Support.map_value(task, :id),
      work_item_id: Support.map_value(task, :work_item_id),
      goal_id: Support.map_value(task, :goal_id),
      goal_revision: Support.map_value(task, :goal_revision),
      purpose: Support.map_value(task, :purpose),
      state: Support.map_value(task, :state),
      current_generation: Support.map_value(task, :current_generation),
      attempt_generation: Support.map_value(task, :attempt_generation),
      waiting_transition_id: Support.map_value(task, :waiting_transition_id),
      result: result_projection(Support.map_value(task, :result)),
      failure: failure_projection(Support.map_value(task, :failure)),
      inserted_at: Support.map_value(task, :inserted_at),
      updated_at: Support.map_value(task, :updated_at)
    }
  end

  defp run_projection(run) do
    %{
      id: Support.map_value(run, :id),
      task_id: Support.map_value(run, :task_id),
      generation: Support.map_value(run, :generation),
      state: Support.map_value(run, :state),
      runtime_id: Support.map_value(run, :runtime_id),
      harness_session_id: Support.map_value(run, :harness_session_id),
      result: result_projection(Support.map_value(run, :result)),
      failure: failure_projection(Support.map_value(run, :failure)),
      assigned_at: Support.map_value(run, :assigned_at),
      claimed_at: Support.map_value(run, :claimed_at),
      inserted_at: Support.map_value(run, :inserted_at),
      updated_at: Support.map_value(run, :updated_at)
    }
  end

  defp runtime_projection(runtime) do
    %{
      id: Support.map_value(runtime, :id),
      status: Support.map_value(runtime, :status),
      agent_profile: Support.map_value(runtime, :agent_profile),
      workspace: Support.map_value(runtime, :workspace),
      capabilities: Support.sanitize(Support.map_value(runtime, :capabilities, %{}), 4_000),
      last_heartbeat_at: Support.map_value(runtime, :last_heartbeat_at)
    }
  end

  defp result_projection(nil), do: nil

  defp result_projection(result) when is_map(result) do
    case Support.semantic_task_result(result) do
      nil ->
        nil

      semantic_result ->
        %{}
        |> Support.maybe_put(:kind, Support.value(semantic_result, :kind))
        |> Support.maybe_put(
          :summary,
          Support.truncate(
            Support.value(semantic_result, :summary) || Support.value(semantic_result, :message),
            2_000
          )
        )
        |> Support.maybe_put(
          :blocker,
          Support.blocker_projection(Support.value(semantic_result, :blocker))
        )
        |> Support.maybe_put(:subject_hash, Support.digest(Support.value(semantic_result, :subject_hash)))
        |> Support.maybe_put(:evidence_refs, Support.list_value(semantic_result, :evidence_refs))
        |> Support.maybe_put(
          :proposed_next_action,
          Support.truncate(Support.value(semantic_result, :proposed_next_action), 1_000)
        )
    end
  end

  defp result_projection(_result), do: nil

  defp failure_projection(nil), do: nil

  defp failure_projection(failure) when is_map(failure) do
    %{}
    |> Support.maybe_put(:kind, Support.value(failure, :kind))
    |> Support.maybe_put(
      :reason,
      Support.truncate(Support.value(failure, :reason) || Support.value(failure, :message), 2_000)
    )
  end

  defp failure_projection(_failure), do: nil

  defp terminal_execution?(state) do
    state not in Support.nonterminal_task_states() and not is_nil(state)
  end

  defp latest_tasks_by_work_item(tasks) do
    tasks
    |> Enum.filter(&(not is_nil(Support.map_value(&1, :work_item_id))))
    |> Enum.sort_by(fn task ->
      {Support.map_value(task, :inserted_at), Support.map_value(task, :id)}
    end)
    |> Map.new(fn task -> {Support.map_value(task, :work_item_id), task} end)
  end

  defp latest_runs_by_task(runs) do
    runs
    |> Enum.sort_by(fn run ->
      {
        Support.map_value(run, :generation),
        Support.map_value(run, :inserted_at),
        Support.map_value(run, :id)
      }
    end)
    |> Map.new(fn run -> {Support.map_value(run, :task_id), run} end)
  end

  defp event_payload(payload) when is_map(payload) do
    payload
    |> Support.pick(~w(
        kind reason summary blocker result_kind outcome_id work_item_id task_id run_id generation state goal_revision
        decision_id revision purpose source_identity candidate_identity deferred_identity admission_key
      ))
    |> Support.sanitize(Support.context_limit())
  end

  defp event_payload(_payload), do: %{}

  defp event_response(response) when is_map(response) do
    response
    |> Support.pick(~w(
        status code current_version current_revision allowed_actions details next_wake_at task_id run_id generation
        goal_revision settlement result_id result_kind reason blocker proposed_next_action
        proposed_next_action_status subject_hash evidence_refs
        disposition purpose candidate_identity
      ))
    |> Support.sanitize(Support.context_limit())
  end

  defp event_response(_response), do: %{}
end
