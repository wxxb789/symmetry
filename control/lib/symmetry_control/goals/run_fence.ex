defmodule SymmetryControl.Goals.RunFence do
  @moduledoc false

  import Ecto.Query
  import SymmetryControl.Goals.ContractValidation, only: [validate_contract: 3]

  import SymmetryControl.Goals.Internal,
    only: [
      lock_context_snapshot!: 2,
      lock_goal!: 1,
      lock_project!: 1,
      lock_run!: 1,
      lock_task!: 1,
      lock_work_item!: 1,
      now: 1,
      parse_subject!: 1,
      plan_task?: 1,
      rollback: 1,
      valid_uuid: 1,
      valid_uuid?: 1,
      value: 2
    ]

  alias SymmetryControl.Goals.ContextAssembly
  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Goals.HarnessSession
  alias SymmetryControl.Goals.RunFence.Evidence
  alias SymmetryControl.Goals.RunFence.Usage
  alias SymmetryControl.Goals.Settlement
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Runtime
  alias SymmetryControl.Orchestration.Scheduler
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo
  alias SymmetryControl.Workspaces.Project
  alias SymmetryControl.Workspaces.WorkItem

  @nonterminal_task_states [
    "queued",
    "assigned",
    "claimed",
    "running",
    "waiting_for_input",
    "paused",
    "cancelling"
  ]

  @typedoc false
  @type new_claim_authority_envelope :: %{
          required(:project) => Project.t(),
          required(:goal) => Goal.t(),
          required(:work_item) => WorkItem.t() | nil,
          required(:task) => Task.t(),
          required(:run) => Run.t(),
          required(:ownership) => map()
        }

  @spec new_claim_authority(new_claim_authority_envelope()) ::
          :ok | {:error, :state_conflict | :ownership_lost}
  defp new_claim_authority(%{
         project: %Project{id: project_id, status: status},
         goal: %Goal{project_id: goal_project_id} = goal,
         work_item: work_item,
         task: %Task{} = task,
         run: %Run{} = run,
         ownership: ownership
       }) do
    cond do
      status != "active" ->
        {:error, :state_conflict}

      project_id != goal_project_id ->
        {:error, :ownership_lost}

      not claim_identity_current?(ownership, task, run) ->
        {:error, :ownership_lost}

      not claim_work_item_owned?(project_id, goal, work_item, task) ->
        {:error, :ownership_lost}

      not claim_task_current?(goal, task) ->
        {:error, :ownership_lost}

      true ->
        :ok
    end
  end

  defp new_claim_authority(_), do: {:error, :ownership_lost}

  def claim(run_id, request, opts \\ []) do
    notify? = not Repo.in_transaction?()

    case claim_with_disposition(run_id, request, opts) do
      {:ok, run, :created} ->
        if notify?, do: SymmetryControl.Orchestration.emit_claimed(run)
        {:ok, run}

      {:ok, run, :replayed} ->
        {:ok, run}

      error ->
        error
    end
  end

  def claim_with_disposition(run_id, request, opts \\ [])

  def claim_with_disposition(run_id, request, opts) when is_binary(run_id) and is_map(request) and is_list(opts) do
    if valid_uuid?(run_id) do
      result =
        if Repo.in_transaction?() do
          {:ok, claim_with_disposition_in_transaction(run_id, request, opts)}
        else
          Repo.transaction(fn -> claim_with_disposition_in_transaction(run_id, request, opts) end)
        end

      case result do
        {:ok, {:created, run}} -> {:ok, run, :created}
        {:ok, {:replayed, run}} -> {:ok, run, :replayed}
        {:error, reason} -> {:error, reason}
      end
    else
      {:error, :invalid_request}
    end
  end

  def claim_with_disposition(_, _, _), do: {:error, :invalid_request}

  defp claim_with_disposition_in_transaction(run_id, request, opts) do
    ownership =
      Repo.one(
        from run in Run,
          join: task in Task,
          on: task.id == run.task_id,
          left_join: goal in Goal,
          on: goal.id == task.goal_id,
          where: run.id == ^run_id,
          select: %{
            task_id: task.id,
            goal_id: task.goal_id,
            project_id: goal.project_id,
            work_item_id: task.work_item_id
          }
      ) || rollback(:not_found)

    notify_claim_authority_routed(opts, ownership)

    if is_nil(ownership.goal_id), do: rollback(:goal_authority_required)

    project = lock_project!(ownership.project_id)
    goal = lock_goal!(ownership.goal_id)
    item = if ownership.work_item_id, do: lock_work_item!(ownership.work_item_id)

    case SymmetryControl.Orchestration.prepare_claim_in_transaction(
           run_id,
           request,
           opts,
           item
         ) do
      {:replayed, %{run: run, task: task}} ->
        if claim_identity_current?(ownership, task, run) do
          {:replayed, run}
        else
          rollback(:ownership_lost)
        end

      {:new, %{run: run, task: task} = claim_context} ->
        case new_claim_authority(%{
               project: project,
               goal: goal,
               work_item: item,
               task: task,
               run: run,
               ownership: ownership
             }) do
          :ok ->
            case SymmetryControl.Orchestration.commit_new_claim_in_transaction(
                   claim_context,
                   opts
                 ) do
              {:created, claimed_run} -> {:created, claimed_run}
              {:error, reason} -> rollback(reason)
            end

          {:error, reason} ->
            rollback(reason)
        end

      {:error, reason} ->
        rollback(reason)
    end
  end

  def append_evidence(machine_id, run_id, fence, evidence, opts \\ [])

  def append_evidence(machine_id, run_id, fence, evidence, opts)
      when is_binary(machine_id) and is_binary(run_id) and is_map(fence) and is_map(evidence) and is_list(opts) do
    with :ok <- valid_uuid(machine_id),
         :ok <- valid_uuid(run_id),
         :ok <- valid_fence(fence),
         :ok <- ContextAssembly.safe_evidence_document(evidence),
         {:ok, evidence_attrs} <- Evidence.parse_attrs(evidence, run_id) do
      fn ->
        {goal, task, item, run, runtime} =
          lock_goal_run!(machine_id, run_id, fence, opts, :delivery_replay)

        Evidence.append_locked!(goal, task, item, run, runtime, evidence, evidence_attrs, opts)
      end
      |> Repo.transaction()
      |> machine_write_result()
    end
  end

  def append_evidence(_, _, _, _, _), do: {:error, :invalid_request}

  def append_evidence_batch(machine_id, run_id, fence, batch, opts \\ [])

  def append_evidence_batch(machine_id, run_id, fence, batch, opts)
      when is_binary(machine_id) and is_binary(run_id) and is_map(fence) and is_map(batch) and is_list(opts) do
    with :ok <- valid_uuid(machine_id),
         :ok <- valid_uuid(run_id),
         :ok <- valid_fence(fence),
         :ok <- ContextAssembly.safe_evidence_document(batch),
         {:ok, evidence_items} <- Evidence.parse_batch_attrs(batch, run_id) do
      fn ->
        {goal, task, item, run, runtime} =
          lock_goal_run!(machine_id, run_id, fence, opts, :delivery_replay)

        Evidence.append_batch_locked!(goal, task, item, run, runtime, evidence_items, opts)
      end
      |> Repo.transaction()
      |> machine_write_result()
    end
  end

  def append_evidence_batch(_, _, _, _, _), do: {:error, :invalid_request}

  def record_usage(machine_id, run_id, fence, usage, opts \\ [])

  def record_usage(machine_id, run_id, fence, usage, opts)
      when is_binary(machine_id) and is_binary(run_id) and is_map(fence) and is_map(usage) and is_list(opts) do
    with :ok <- valid_uuid(machine_id),
         :ok <- valid_uuid(run_id),
         :ok <- valid_fence(fence),
         {:ok, usage_attrs} <- Usage.parse_attrs(usage, run_id),
         :ok <- validate_contract(:usage, usage, opts) do
      fn ->
        {goal, task, _item, run, _runtime} =
          lock_goal_run!(machine_id, run_id, fence, opts, :late_accounting)

        Usage.record_locked!(goal, task, run, usage_attrs, opts)
      end
      |> Repo.transaction()
      |> machine_write_result()
    end
  end

  def record_usage(_, _, _, _, _), do: {:error, :invalid_request}

  def fetch_run_context(machine_id, run_id, fence) when is_binary(machine_id) and is_binary(run_id) and is_map(fence) do
    with :ok <- valid_uuid(machine_id), :ok <- valid_uuid(run_id), :ok <- valid_fence(fence) do
      fn ->
        {goal, task, item, run, _runtime} =
          lock_goal_run!(machine_id, run_id, fence, [], :current)

        session_id =
          if task.purpose == "validate" and not is_nil(task.validation_of_task_id) and
               is_nil(run.harness_session_id) do
            # Deterministic validation is daemon-owned: fence required, no handle.
            nil
          else
            from(session in HarnessSession,
              where:
                session.id == ^run.harness_session_id and session.machine_id == ^machine_id and
                  session.active_run_id == ^run.id and
                  session.binding_id == ^run.harness_binding_id,
              lock: "FOR UPDATE"
            )
            |> Repo.one()
            |> case do
              %HarnessSession{id: id} -> id
              nil -> rollback(:ownership_lost)
            end
          end

        snapshot_id = task.context_snapshot_id || rollback(:not_found)
        snapshot = lock_context_snapshot!(goal.id, snapshot_id)

        %{
          goal_id: goal.id,
          task_id: task.id,
          run_id: run.id,
          generation: run.generation,
          session_id: session_id,
          context: context_wire_envelope!(snapshot, goal, item, task)
        }
      end
      |> Repo.transaction()
      |> case do
        {:ok, context} -> {:ok, context}
        {:error, reason} -> {:error, reason}
      end
    end
  end

  def fetch_run_context(_, _, _), do: {:error, :invalid_request}

  @doc false
  def lock_goal_run!(machine_id, run_id, fence, opts, mode) do
    task_id =
      Repo.one(from(run in Run, where: run.id == ^run_id, select: run.task_id)) ||
        rollback(:not_found)

    untrusted_task = Repo.get(Task, task_id) || rollback(:not_found)
    goal_id = untrusted_task.goal_id || rollback(:not_found)

    goal = lock_goal!(goal_id)
    item = if untrusted_task.work_item_id, do: lock_work_item!(untrusted_task.work_item_id)
    task = lock_task!(task_id)
    run = lock_run!(run_id)

    runtime =
      Repo.one(from(runtime in Runtime, where: runtime.id == ^run.runtime_id, lock: "FOR UPDATE")) ||
        rollback(:not_found)

    if !Settlement.settlement_task_owned_by_goal?(task, goal, item) do
      rollback(:ownership_lost)
    end

    if mode == :current and
         (task.goal_revision != goal.current_revision or
            not ((goal.state == "draft" and plan_task?(task)) or
                   (goal.state == "active" and task.purpose != "plan"))) do
      rollback(:ownership_lost)
    end

    ensure_machine_fence!(machine_id, task, run, runtime, fence, mode, now(opts))
    {goal, task, item, run, runtime}
  end

  @doc false
  def ensure_machine_fence!(machine_id, task, run, runtime, fence, mode, current) do
    static? =
      runtime.machine_id == machine_id and
        run.runtime_id == value(fence, :runtime_id) and
        run.claimed_runtime_epoch == value(fence, :runtime_epoch) and
        run.generation == value(fence, :generation) and
        run.claim_id == value(fence, :claim_id) and
        run.lease_token == value(fence, :lease_token)

    if !static?, do: rollback(:ownership_lost)

    if mode not in [:late_accounting, :attach_replay, :delivery_replay, :session_stop] and
         task.current_generation != value(fence, :generation),
       do: rollback(:ownership_lost)

    if mode == :current do
      current? =
        runtime.connection_epoch == value(fence, :runtime_epoch) and
          run.state in @nonterminal_task_states and not is_nil(run.lease_expires_at) and
          DateTime.after?(run.lease_expires_at, current)

      if !current?, do: rollback(:ownership_lost)
    end
  end

  @doc false
  def valid_fence(fence) do
    fields = [:runtime_id, :claim_id, :lease_token]

    if Enum.all?(fields, &valid_uuid?(value(fence, &1))) and
         is_integer(value(fence, :runtime_epoch)) and value(fence, :runtime_epoch) > 0 and
         is_integer(value(fence, :generation)) and value(fence, :generation) > 0 do
      :ok
    else
      {:error, :invalid_request}
    end
  end

  defdelegate context_wire_envelope!(snapshot, goal, item, task), to: Evidence

  @doc false
  def machine_write_result(result) do
    case result do
      {:ok, {disposition, receipt}} when disposition in [:created, :replayed] ->
        {:ok, receipt, disposition}

      {:error, reason} ->
        {:error, reason}
    end
  end

  @doc false
  def machine_session_stop_result(result) do
    case machine_write_result(result) do
      {:ok, _receipt, :created} = created ->
        Scheduler.wake()
        created

      result ->
        result
    end
  end

  @doc false
  def task_repository_resource_id!(%Task{} = task, nil) do
    if plan_task?(task) do
      task.input
      |> value("subject")
      |> parse_subject!()
      |> Map.fetch!("resource_id")
    else
      rollback(:ownership_lost)
    end
  end

  def task_repository_resource_id!(_task, item) when not is_nil(item), do: item.repository_resource_id

  defp claim_task_current?(goal, task) do
    task.goal_id == goal.id and task.goal_revision == goal.current_revision and
      ((goal.state == "draft" and claim_planning_task?(task)) or
         (goal.state == "active" and task.purpose != "plan"))
  end

  defp claim_planning_task?(%Task{purpose: "plan", work_item_id: nil, validation_of_task_id: nil}), do: true

  defp claim_planning_task?(_task), do: false

  defp claim_identity_current?(ownership, %Task{} = task, %Run{} = run) do
    task.id == ownership.task_id and run.task_id == task.id and
      task.goal_id == ownership.goal_id and task.work_item_id == ownership.work_item_id and
      task.current_generation == run.generation
  end

  defp notify_claim_authority_routed(opts, ownership) do
    case Keyword.get(opts, :on_goal_claim_routed) do
      hook when is_function(hook, 1) -> hook.(ownership)
      _ -> :ok
    end
  end

  defp claim_work_item_owned?(project_id, goal, nil, %Task{} = task) do
    claim_planning_task?(task) and task.goal_id == goal.id and goal.project_id == project_id
  end

  defp claim_work_item_owned?(project_id, goal, %WorkItem{} = work_item, %Task{} = task) do
    task.goal_id == goal.id and task.work_item_id == work_item.id and
      work_item.project_id == project_id and work_item.goal_id == goal.id and
      work_item.admitted_revision == task.goal_revision
  end

  defp claim_work_item_owned?(_project_id, _goal, _work_item, _task), do: false
end
