defmodule SymmetryControl.Orchestration.Transitions.Expiry do
  @moduledoc false

  import Ecto.Query
  import SymmetryControl.Goals.Eligibility, only: [valid_uuid?: 1, value: 2, value: 3]

  import SymmetryControl.Orchestration.Assignment,
    only: [
      mark_reserved_session_unavailable!: 2,
      release_reserved_session!: 2
    ]

  import SymmetryControl.Orchestration.Claims,
    only: [
      emit: 2,
      lock_chain: 1,
      lock_runtime: 1,
      now: 1,
      rollback: 1,
      stamp_update: 2
    ]

  import SymmetryControl.Orchestration.Registry,
    only: [
      snapshot_for: 2,
      valid_active_run?: 1
    ]

  import SymmetryControl.Orchestration.TaskReads, only: [share_runtime: 1]

  alias SymmetryControl.Goals.Workers.SettleTaskWorker
  alias SymmetryControl.Orchestration.Command
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Runtime
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo

  @supervisory_commands ["guidance", "pause", "resume"]

  @spec reconcile(Ecto.UUID.t(), integer(), [map()], keyword()) ::
          {:ok, map()} | {:error, atom()}
  def reconcile(runtime_id, runtime_epoch, journals, opts \\ [])

  def reconcile(runtime_id, runtime_epoch, journals, opts)
      when is_integer(runtime_epoch) and runtime_epoch > 0 and is_list(journals) do
    if valid_uuid?(runtime_id) and Enum.all?(journals, &valid_journal?/1),
      do: reconcile_runtime(runtime_id, runtime_epoch, journals, opts),
      else: {:error, :invalid_request}
  end

  def reconcile(_, _, _, _), do: {:error, :invalid_request}

  defp reconcile_runtime(runtime_id, runtime_epoch, journals, opts) do
    Repo.transaction(fn ->
      runtime = share_runtime(runtime_id)
      current = now(opts)
      if runtime.connection_epoch != runtime_epoch, do: rollback(:ownership_lost)

      run_ids = Enum.map(journals, &value(&1, :run_id))

      runs_by_id =
        from(run in Run, where: run.id in ^run_ids)
        |> Repo.all()
        |> Map.new(&{&1.id, &1})

      decisions =
        Enum.map(journals, fn journal ->
          run = Map.get(runs_by_id, value(journal, :run_id))

          %{
            run_id: value(journal, :run_id),
            generation: value(journal, :generation),
            decision: journal_decision(run, runtime, runtime_epoch, journal, current),
            lease_expires_at: run && run.lease_expires_at
          }
        end)

      Map.put(snapshot_for(runtime, current), :decisions, decisions)
    end)
  end

  defp journal_decision(nil, _runtime, _runtime_epoch, _journal, _current), do: "unknown_stop"

  defp journal_decision(run, runtime, runtime_epoch, journal, current) do
    cond do
      stale_journal_run?(run, runtime, runtime_epoch, journal) ->
        "stale_stop"

      run.state == "cancelling" ->
        "cancel"

      run.state in Run.terminal_states() ->
        "terminal"

      is_nil(run.lease_expires_at) or DateTime.compare(run.lease_expires_at, current) != :gt ->
        "stale_stop"

      true ->
        "continue"
    end
  end

  defp stale_journal_run?(run, runtime, runtime_epoch, journal) do
    run.runtime_id != runtime.id or run.generation != value(journal, :generation) or
      run.claimed_runtime_epoch != runtime_epoch or
      run.claim_id != value(journal, :claim_id) or
      run.lease_token != value(journal, :lease_token)
  end

  @spec expire(keyword()) :: %{
          expired_runs: non_neg_integer(),
          offline_runtimes: non_neg_integer()
        }
  def expire(opts \\ []) do
    current = now(opts)
    notify? = not Repo.in_transaction?()

    run_ids =
      Repo.all(
        from run in Run,
          where:
            (run.state == "assigned" and run.assignment_expires_at <= ^current) or
              (run.state in ["claimed", "running", "paused", "waiting_for_input", "cancelling"] and
                 run.lease_expires_at <= ^current),
          select: run.id
      )

    expired_runs =
      Enum.count(run_ids, fn run_id ->
        case expire_run(run_id, opts) do
          {:ok, {metadata, receipt}} ->
            emit([:run, :expired], metadata)
            notify_goal_task_terminal(receipt, opts, notify?)
            true

          :not_expired ->
            false
        end
      end)

    offline_runtimes = expire_offline_runtimes(opts)
    %{expired_runs: expired_runs, offline_runtimes: offline_runtimes}
  end

  defp expire_run(run_id, opts) do
    case Repo.transaction(fn -> expire_run_in_transaction(run_id, opts) end) do
      {:ok, result} -> {:ok, result}
      _ -> :not_expired
    end
  end

  defp expire_run_in_transaction(run_id, opts) do
    {task, run, _runtime} = lock_chain(run_id)
    current = now(opts)

    if not run_expired?(run, current), do: rollback(:not_expired)

    assigned_before_expiry? = run.state == "assigned"
    stopped? = run.state == "paused" or pending_pause?(run.id)
    terminal_state = expiry_terminal_state(run.state, stopped?)
    retryable_expiration? = terminal_state == "expired"

    attempt_limit_exhausted? =
      retryable_expiration? and goal_attempt_limit_exhausted?(task, run.generation + 1)

    persisted_run_state = if(attempt_limit_exhausted?, do: "failed", else: terminal_state)
    failure = expiry_failure(stopped?, attempt_limit_exhausted?)

    reject_pending_commands!(task, run.id, current)

    run =
      run
      |> Run.changeset(%{state: persisted_run_state, failure: failure})
      |> stamp_update(current)
      |> Repo.update!()

    release_or_taint_session!(run, assigned_before_expiry?, current)

    maybe_update_expired_task!(
      task,
      run,
      retryable_expiration?,
      persisted_run_state,
      failure,
      current
    )

    metadata = %{run_id: run.id, generation: run.generation, state: persisted_run_state}

    receipt =
      enqueue_expiry_settlement!(
        task,
        run,
        persisted_run_state,
        retryable_expiration?,
        attempt_limit_exhausted?,
        current
      )

    {metadata, receipt}
  end

  defp run_expired?(%Run{state: "assigned", assignment_expires_at: expires_at}, current) do
    DateTime.compare(expires_at, current) != :gt
  end

  defp run_expired?(%Run{state: state, lease_expires_at: %DateTime{} = expires_at}, current)
       when state in ["claimed", "running", "paused", "waiting_for_input", "cancelling"] do
    DateTime.compare(expires_at, current) != :gt
  end

  defp run_expired?(_run, _current), do: false

  defp expiry_terminal_state("cancelling", _stopped?), do: "cancelled"
  defp expiry_terminal_state(_state, true), do: "failed"
  defp expiry_terminal_state(_state, false), do: "expired"

  defp expiry_failure(true, _attempt_limit_exhausted?) do
    %{
      "reason" => "supervised_worker_lost",
      "message" => "Paused worker or pending pause lost its lease; explicit retry is required."
    }
  end

  defp expiry_failure(false, true), do: lease_expired_failure()
  defp expiry_failure(false, false), do: nil

  defp release_or_taint_session!(run, true, current), do: release_reserved_session!(run, current)

  defp release_or_taint_session!(run, false, current), do: mark_reserved_session_unavailable!(run, current)

  defp maybe_update_expired_task!(task, run, retryable_expiration?, persisted_run_state, failure, current) do
    if task.current_generation == run.generation do
      task_attrs =
        task_attrs_for_expiry(task, run, retryable_expiration?, persisted_run_state, failure)

      task
      |> Task.changeset(task_attrs)
      |> stamp_update(current)
      |> Repo.update!()
    end
  end

  defp enqueue_expiry_settlement!(task, run, persisted_run_state, _retryable?, true, current) do
    settlement_opts =
      if is_nil(run.lease_expires_at) do
        [now: current]
      else
        [now: current, scheduled_at: DateTime.add(current, Run.terminal_grace_ms(), :millisecond)]
      end

    enqueue_goal_task_terminal!(task, run, persisted_run_state, settlement_opts)
  end

  defp enqueue_expiry_settlement!(task, run, persisted_run_state, false, false, current) do
    enqueue_goal_task_terminal!(task, run, persisted_run_state, now: current)
  end

  defp enqueue_expiry_settlement!(_task, _run, _state, true, false, _current), do: nil

  defp expire_offline_runtimes(opts) do
    runtime_ids =
      Repo.all(
        from runtime in Runtime,
          where: runtime.status == "online",
          select: runtime.id
      )

    Enum.count(runtime_ids, &expire_offline_runtime?(&1, opts))
  end

  defp expire_offline_runtime?(runtime_id, opts) do
    case Repo.transaction(fn -> expire_offline_runtime_in_transaction(runtime_id, opts) end) do
      {:ok, %{runtime_id: _runtime_id} = metadata} ->
        emit([:runtime, :offline], metadata)
        true

      _ ->
        false
    end
  end

  defp expire_offline_runtime_in_transaction(runtime_id, opts) do
    runtime = lock_runtime(runtime_id)
    current = now(opts)
    cutoff = DateTime.add(current, -3 * runtime.heartbeat_interval_ms, :millisecond)

    if runtime.status == "online" and
         (is_nil(runtime.last_heartbeat_at) or
            DateTime.compare(runtime.last_heartbeat_at, cutoff) != :gt) do
      runtime
      |> Runtime.changeset(%{status: "offline"})
      |> stamp_update(current)
      |> Repo.update!()

      %{runtime_id: runtime.id}
    end
  end

  defp task_attrs_for_expiry(task, run, true, _persisted_run_state, _failure) do
    next_generation = run.generation + 1

    if goal_attempt_limit_exhausted?(task, next_generation) do
      %{
        state: "failed",
        attempt_generation: run.generation,
        waiting_transition_id: nil,
        result: nil,
        failure: attempt_limit_failure(task)
      }
    else
      %{
        state: "queued",
        attempt_generation: next_generation,
        waiting_transition_id: nil
      }
    end
  end

  defp task_attrs_for_expiry(_task, _run, false, terminal_state, failure) do
    %{state: terminal_state, waiting_transition_id: nil, failure: failure}
  end

  def next_retry_generation(%Task{goal_id: nil, attempt_generation: generation}), do: generation + 1

  def next_retry_generation(%Task{} = task) do
    case Repo.one(from run in Run, where: run.task_id == ^task.id, select: max(run.generation)) do
      nil -> 1
      generation -> generation + 1
    end
  end

  def goal_attempt_limit_exhausted?(%Task{goal_id: goal_id, max_run_attempts: maximum}, generation)
      when not is_nil(goal_id) and is_integer(maximum), do: generation > maximum

  def goal_attempt_limit_exhausted?(_task, _generation), do: false

  def fail_task_for_attempt_limit!(task, current) do
    task
    |> Task.changeset(%{
      state: "failed",
      attempt_generation: min(task.attempt_generation, task.max_run_attempts),
      waiting_transition_id: nil,
      result: nil,
      failure: attempt_limit_failure(task)
    })
    |> stamp_update(current)
    |> Repo.update!()
  end

  defp attempt_limit_failure(task) do
    %{
      "reason" => "attempt_limit",
      "message" => "The admitted run attempt limit has been exhausted.",
      "max_run_attempts" => task.max_run_attempts
    }
  end

  defp lease_expired_failure do
    %{
      "reason" => "lease_expired",
      "message" => "Worker lease expired before a terminal delivery was accepted."
    }
  end

  def enqueue_goal_task_terminal!(task, run, terminal_state, opts) do
    if terminal_state in Run.terminal_states() do
      case goal_task_terminal_receipt(task, run) do
        nil ->
          nil

        receipt ->
          receipt
          |> settlement_job_args()
          |> SettleTaskWorker.new(Keyword.take(opts, [:scheduled_at]))
          |> Oban.insert!()

          receipt
      end
    end
  end

  defp goal_task_terminal_receipt(%Task{goal_id: goal_id}, %Run{} = run) when not is_nil(goal_id) do
    %{task_id: run.task_id, run_id: run.id, generation: run.generation}
  end

  defp goal_task_terminal_receipt(_task, _run), do: nil

  defp settlement_job_args(%{task_id: task_id, run_id: run_id, generation: generation}) do
    %{"task_id" => task_id, "run_id" => run_id, "generation" => generation}
  end

  def notify_goal_task_terminal(_receipt, _opts, false), do: :ok
  def notify_goal_task_terminal(nil, _opts, true), do: :ok

  def notify_goal_task_terminal(receipt, opts, true) do
    case Keyword.get(opts, :on_goal_task_terminal) do
      hook when is_function(hook, 1) ->
        _ = hook.(receipt)
        :ok

      _ ->
        :ok
    end
  end

  def reject_pending_commands!(task, run_id, current) do
    kinds =
      if value(task.required_capabilities, :supervisory_control, false) == true,
        do: ["provide_input" | @supervisory_commands],
        else: @supervisory_commands

    Repo.update_all(
      from(command in Command,
        where: command.run_id == ^run_id and command.kind in ^kinds and command.state == "pending"
      ),
      set: [
        state: "acknowledged",
        acknowledgement_outcome: "rejected",
        acknowledged_at: current,
        updated_at: current
      ]
    )
  end

  defp pending_pause?(run_id) do
    Repo.exists?(
      from command in Command,
        where: command.run_id == ^run_id and command.kind == "pause" and command.state == "pending"
    )
  end

  defp valid_journal?(journal) when is_map(journal) do
    valid_active_run?(%{
      run_id: value(journal, :run_id),
      generation: value(journal, :generation),
      claimed_runtime_epoch: value(journal, :claimed_runtime_epoch),
      claim_id: value(journal, :claim_id),
      lease_token: value(journal, :lease_token),
      state: value(journal, :local_state)
    }) and
      is_integer(value(journal, :last_event_sequence)) and
      value(journal, :last_event_sequence) >= 0
  end

  defp valid_journal?(_), do: false
end
