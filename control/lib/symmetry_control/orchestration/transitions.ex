defmodule SymmetryControl.Orchestration.Transitions do
  @moduledoc false

  import Ecto.Query

  import SymmetryControl.Goals.Eligibility,
    only: [
      valid_uuid?: 1,
      value: 2,
      value: 3
    ]

  import SymmetryControl.Orchestration.Assignment,
    only: [
      mark_reserved_session_unavailable!: 2
    ]

  import SymmetryControl.Orchestration.Claims,
    only: [
      emit: 2,
      ensure_current_goal_execution!: 3,
      ensure_current_goal_execution_if_present!: 3,
      ensure_fence!: 5,
      ensure_static_fence!: 4,
      lock_chain: 1,
      lock_goal_chain: 1,
      lock_runtime: 1,
      now: 1,
      rollback: 1,
      static_fence_matches?: 3,
      stamp_insert: 2,
      stamp_update: 2,
      valid_fence?: 1
    ]

  import SymmetryControl.Orchestration.Registry,
    only: [
      jsonb_compatible?: 1,
      nonempty_text?: 1
    ]

  import SymmetryControl.Orchestration.TaskReads,
    only: [
      current_waiting_context: 2
    ]

  alias SymmetryControl.Goals.GoalEvent
  alias SymmetryControl.Orchestration.Command
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.RunEvent
  alias SymmetryControl.Orchestration.RunTransition
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Orchestration.Transitions.Expiry
  alias SymmetryControl.Repo
  alias SymmetryControl.RequestHash

  @terminal_targets ["completed", "failed", "cancelled"]
  @decision_reasons [
    "blocked",
    "consequential",
    "irreversible",
    "security",
    "business_policy",
    "expensive",
    "product_change"
  ]

  @doc false
  @spec emit_transition(Run.t(), String.t()) :: :ok
  def emit_transition(%Run{} = run, state) when is_binary(state) do
    emit([:run, :transition], %{
      run_id: run.id,
      generation: run.generation,
      state: state
    })
  end

  @spec append_events(Ecto.UUID.t(), map(), [map()], keyword()) ::
          {:ok, [RunEvent.t()]} | {:error, atom()}
  def append_events(run_id, fence, events, opts \\ [])

  def append_events(run_id, fence, events, opts) when is_map(fence) and is_list(events) do
    if valid_uuid?(run_id) and valid_fence?(fence) and Enum.all?(events, &valid_event?/1) do
      Repo.transaction(fn -> append_events_in_transaction(run_id, fence, events, opts) end)
    else
      {:error, :invalid_request}
    end
  end

  def append_events(_, _, _, _), do: {:error, :invalid_request}

  defp append_events_in_transaction(run_id, fence, events, opts) do
    {task, run, runtime, goal, item} = lock_goal_chain(run_id)
    current = now(opts)
    ensure_fence!(task, run, runtime, fence, current)

    event_ids = Enum.map(events, &value(&1, :event_id))

    existing_events =
      from(event in RunEvent, where: event.run_id == ^run.id and event.event_id in ^event_ids)
      |> Repo.all()
      |> Map.new(&{&1.event_id, &1})

    case event_replay(events, existing_events) do
      {:replayed, stored} ->
        stored

      :missing ->
        ensure_current_goal_execution_if_present!(goal, item, task)
        validate_waiting_events!(task, events)
        insert_missing_events!(run, events, existing_events, current)

      :conflict ->
        rollback(:idempotency_conflict)
    end
  end

  defp validate_waiting_events!(task, events) do
    Enum.each(events, fn event ->
      if value(event, :kind) == "waiting_for_input" do
        validate_decision_packet!(task, value(event, :payload, %{}))
      end
    end)
  end

  defp insert_missing_events!(run, events, existing_events, current) do
    {stored, _events_by_id} =
      Enum.map_reduce(events, existing_events, fn event, events_by_id ->
        event_id = value(event, :event_id)

        case Map.get(events_by_id, event_id) do
          nil ->
            {event_hash, event_hash_version} = event |> event_body() |> RequestHash.write()

            stored_event =
              %RunEvent{}
              |> RunEvent.changeset(%{
                run_id: run.id,
                event_id: event_id,
                request_hash: event_hash,
                request_hash_version: event_hash_version,
                sequence: value(event, :sequence),
                kind: value(event, :kind),
                payload: value(event, :payload, %{}),
                occurred_at: value(event, :occurred_at, current)
              })
              |> stamp_insert(current)
              |> Repo.insert!()

            {stored_event, Map.put(events_by_id, event_id, stored_event)}

          %RunEvent{} = existing ->
            {existing, events_by_id}
        end
      end)

    stored
  end

  @spec transition(Ecto.UUID.t(), map(), String.t(), map(), String.t(), keyword()) ::
          {:ok, Run.t()} | {:error, atom()}
  def transition(run_id, fence, target_state, payload, transition_id, opts \\ [])

  def transition(run_id, fence, target_state, payload, transition_id, opts)
      when is_map(fence) and is_binary(target_state) and is_map(payload) and is_binary(transition_id) do
    if valid_uuid?(run_id) and valid_fence?(fence) and valid_uuid?(transition_id) and
         jsonb_compatible?(payload) do
      execute_transition(run_id, fence, target_state, payload, transition_id, opts)
    else
      {:error, :invalid_request}
    end
  end

  def transition(_, _, _, _, _, _), do: {:error, :invalid_request}

  defp execute_transition(run_id, fence, target_state, payload, transition_id, opts) do
    if target_state == "paused" and goal_owned_run?(run_id) do
      {:error, :goal_authority_required}
    else
      body = %{state: target_state, payload: payload}
      {body_hash, body_hash_version} = RequestHash.write(body)
      notify? = not Repo.in_transaction?()

      result =
        Repo.transaction(fn ->
          transition_in_transaction(
            %{
              run_id: run_id,
              fence: fence,
              target_state: target_state,
              payload: payload,
              transition_id: transition_id,
              body: body,
              body_hash: body_hash,
              body_hash_version: body_hash_version
            },
            opts
          )
        end)

      handle_transition_result(result, target_state, opts, notify?)
    end
  end

  defp transition_in_transaction(params, opts) do
    %{
      run_id: run_id,
      fence: fence,
      target_state: target_state,
      payload: payload,
      transition_id: transition_id,
      body: body,
      body_hash: body_hash,
      body_hash_version: body_hash_version
    } = params

    {task, run, runtime, goal, item} = lock_transition_chain(run_id, target_state)
    current = now(opts)
    ensure_transition_static_fence!(task, run, runtime, fence, target_state)

    case Repo.get_by(RunTransition, run_id: run.id, transition_id: transition_id) do
      %RunTransition{} = transition ->
        replay_transition!(run, transition, body)

      nil ->
        ensure_current_goal_transition_authority!(goal, item, task, target_state)
        ensure_cancelled_transition_authority!(run, target_state)
        ensure_transition_fence!(task, run, runtime, fence, target_state, current)

        if target_state == "waiting_for_input",
          do: validate_decision_packet!(task, payload)

        {:created,
         transition_once!(%{
           task: task,
           run: run,
           target_state: target_state,
           payload: payload,
           transition_id: transition_id,
           body_hash: body_hash,
           body_hash_version: body_hash_version,
           current: current,
           goal: goal
         })}
    end
  end

  defp handle_transition_result({:ok, {:created, {run, receipt}}}, target_state, opts, notify?) do
    emit_transition(run, target_state)
    Expiry.notify_goal_task_terminal(receipt, opts, notify?)
    {:ok, run}
  end

  defp handle_transition_result({:ok, {:replayed, run}}, _target_state, _opts, _notify?), do: {:ok, run}

  defp handle_transition_result(error, _target_state, _opts, _notify?), do: error

  defp replay_transition!(run, transition, body) do
    if RequestHash.matches?(transition.request_hash, transition.request_hash_version, body),
      do: {:replayed, transition_response(run, transition)},
      else: rollback(:idempotency_conflict)
  end

  @doc false
  @spec apply_goal_pause_transition_in_transaction(
          Task.t(),
          Run.t(),
          map(),
          map(),
          Ecto.UUID.t(),
          keyword()
        ) ::
          {:created, {Run.t(), map() | nil}}
          | {:replayed, Run.t()}
          | {:error, term()}
  def apply_goal_pause_transition_in_transaction(task, run, fence, payload, transition_id, opts \\ [])

  def apply_goal_pause_transition_in_transaction(%Task{} = task, %Run{} = run, fence, payload, transition_id, opts)
      when is_map(fence) and is_map(payload) and is_binary(transition_id) and is_list(opts) do
    if Repo.in_transaction?() and valid_fence?(fence) and valid_uuid?(transition_id) and
         jsonb_compatible?(payload) do
      do_goal_pause_transition(task, run, fence, payload, transition_id, opts)
    else
      {:error, :invalid_request}
    end
  end

  def apply_goal_pause_transition_in_transaction(_, _, _, _, _, _), do: {:error, :invalid_request}

  defp do_goal_pause_transition(task, %Run{task_id: task_id} = run, fence, payload, transition_id, opts)
       when task_id == task.id do
    body = %{state: "paused", payload: payload}
    {body_hash, body_hash_version} = RequestHash.write(body)
    current = now(opts)
    runtime = lock_runtime(run.runtime_id)
    ensure_transition_static_fence!(task, run, runtime, fence, "paused")

    case Repo.get_by(RunTransition, run_id: run.id, transition_id: transition_id) do
      %RunTransition{} = transition ->
        replay_transition!(run, transition, body)

      nil ->
        ensure_transition_fence!(task, run, runtime, fence, "paused", current)

        {:created,
         transition_once!(%{
           task: task,
           run: run,
           target_state: "paused",
           payload: payload,
           transition_id: transition_id,
           body_hash: body_hash,
           body_hash_version: body_hash_version,
           current: current,
           goal: nil
         })}
    end
  end

  defp do_goal_pause_transition(_task, _run, _fence, _payload, _transition_id, _opts), do: {:error, :ownership_lost}

  @spec reconcile(Ecto.UUID.t(), integer(), [map()], keyword()) ::
          {:ok, map()} | {:error, atom()}
  defdelegate reconcile(runtime_id, runtime_epoch, journals, opts \\ []), to: Expiry

  @spec expire(keyword()) :: %{
          expired_runs: non_neg_integer(),
          offline_runtimes: non_neg_integer()
        }
  defdelegate expire(opts \\ []), to: Expiry

  defp transition_once!(%{
         task: task,
         run: run,
         target_state: target_state,
         payload: payload,
         transition_id: transition_id,
         body_hash: body_hash,
         body_hash_version: body_hash_version,
         current: current,
         goal: goal
       }) do
    validate_transition!(transition_origin_state(run), target_state)
    ensure_expired_run_can_settle_task!(task, run)
    apply_supervisory_transition!(task, run, target_state, payload, current, goal)
    if target_state in @terminal_targets, do: Expiry.reject_pending_commands!(task, run.id, current)

    run_attrs =
      case target_state do
        "completed" -> %{state: target_state, result: payload, failure: nil}
        "failed" -> %{state: target_state, failure: payload}
        "cancelled" -> %{state: target_state, result: nil, failure: nil}
        _ -> %{state: target_state}
      end

    task_attrs =
      target_state
      |> task_attrs_for_transition(payload, transition_id)
      |> restore_expired_attempt_generation(run)

    run = run |> Run.changeset(run_attrs) |> stamp_update(current) |> Repo.update!()
    if target_state in @terminal_targets, do: mark_reserved_session_unavailable!(run, current)
    task |> Task.changeset(task_attrs) |> stamp_update(current) |> Repo.update!()

    %RunTransition{}
    |> RunTransition.changeset(%{
      run_id: run.id,
      transition_id: transition_id,
      request_hash: body_hash,
      request_hash_version: body_hash_version,
      state: target_state,
      payload: payload
    })
    |> stamp_insert(current)
    |> Repo.insert!()

    receipt = Expiry.enqueue_goal_task_terminal!(task, run, target_state, now: current)
    {run, receipt}
  end

  defp task_attrs_for_transition("completed", payload, _transition_id),
    do: %{state: "completed", waiting_transition_id: nil, result: payload, failure: nil}

  defp task_attrs_for_transition("failed", payload, _transition_id),
    do: %{state: "failed", waiting_transition_id: nil, result: nil, failure: payload}

  defp task_attrs_for_transition("cancelled", _payload, _transition_id),
    do: %{state: "cancelled", waiting_transition_id: nil, result: nil, failure: nil}

  defp task_attrs_for_transition("waiting_for_input", _payload, transition_id),
    do: %{state: "waiting_for_input", waiting_transition_id: transition_id}

  defp task_attrs_for_transition(target_state, _payload, _transition_id),
    do: %{state: target_state, waiting_transition_id: nil}

  defp restore_expired_attempt_generation(task_attrs, %Run{state: "expired", generation: generation}),
    do: Map.put(task_attrs, :attempt_generation, generation)

  defp restore_expired_attempt_generation(task_attrs, %Run{
         state: "failed",
         failure: %{"reason" => "lease_expired"},
         generation: generation
       }), do: Map.put(task_attrs, :attempt_generation, generation)

  defp restore_expired_attempt_generation(task_attrs, _run), do: task_attrs

  defp ensure_expired_run_can_settle_task!(%Task{state: "queued"}, %Run{state: "expired"}), do: :ok

  defp ensure_expired_run_can_settle_task!(%Task{state: "queued"}, %Run{
         state: "failed",
         failure: %{"reason" => "lease_expired"}
       }), do: :ok

  defp ensure_expired_run_can_settle_task!(
         %Task{state: "failed", current_generation: generation, failure: %{"reason" => "attempt_limit"}},
         %Run{state: "expired", generation: generation}
       ), do: :ok

  defp ensure_expired_run_can_settle_task!(
         %Task{state: "failed", current_generation: generation, failure: %{"reason" => "attempt_limit"}},
         %Run{state: "failed", failure: %{"reason" => "lease_expired"}, generation: generation}
       ), do: :ok

  defp ensure_expired_run_can_settle_task!(_task, %Run{state: "expired"}), do: rollback(:ownership_lost)

  defp ensure_expired_run_can_settle_task!(_task, _run), do: :ok

  defp transition_origin_state(%Run{state: "failed", failure: %{"reason" => "lease_expired"}}), do: "expired"

  defp transition_origin_state(%Run{state: state}), do: state

  defp ensure_cancelled_transition_authority!(%Run{state: "cancelled"} = run, target_state) do
    if target_state in @terminal_targets and
         not Repo.exists?(
           from transition in RunTransition,
             where: transition.run_id == ^run.id and transition.state == "cancelled"
         ) do
      rollback(:ownership_lost)
    end
  end

  defp ensure_cancelled_transition_authority!(_run, _target_state), do: :ok

  defp valid_transition?("claimed", state) when state in ["running", "completed", "failed"], do: true

  defp valid_transition?("running", state) when state in ["paused", "waiting_for_input", "completed", "failed"], do: true

  defp valid_transition?("paused", state) when state in ["running", "failed"], do: true

  defp valid_transition?("waiting_for_input", state) when state in ["running", "completed", "failed"], do: true

  defp valid_transition?("cancelling", "cancelled"), do: true
  defp valid_transition?(_, _), do: false

  defp validate_transition!(current_state, target_state) do
    cond do
      target_state not in ["running", "paused", "waiting_for_input" | @terminal_targets] ->
        rollback(:invalid_transition)

      current_state == "expired" and target_state in @terminal_targets ->
        :ok

      valid_transition?(current_state, target_state) ->
        :ok

      current_state == target_state or current_state in Run.terminal_states() ->
        rollback(:state_conflict)

      true ->
        rollback(:invalid_transition)
    end
  end

  defp transition_response(run, transition) do
    attrs =
      case transition.state do
        "completed" -> %{state: transition.state, result: transition.payload, failure: nil}
        "failed" -> %{state: transition.state, result: nil, failure: transition.payload}
        _ -> %{state: transition.state, result: nil, failure: nil}
      end

    struct(run, attrs)
  end

  defp apply_supervisory_transition!(task, run, target_state, payload, current, goal) do
    case supervisory_command_kind(task, run.state, target_state) do
      nil ->
        :ok

      kind ->
        consume_supervisory_command!(task, run, kind, payload, current, goal)
    end
  end

  defp supervisory_command_kind(_task, "running", "paused"), do: "pause"
  defp supervisory_command_kind(_task, "paused", "running"), do: "resume"

  defp supervisory_command_kind(task, "waiting_for_input", "running") do
    if value(task.required_capabilities, :supervisory_control, false) == true,
      do: "provide_input"
  end

  defp supervisory_command_kind(_task, _state, _target_state), do: nil

  defp consume_supervisory_command!(task, run, kind, payload, current, goal) do
    command_id = value(payload, :command_id)
    if !valid_uuid?(command_id), do: rollback(:invalid_request)

    command =
      Repo.one(
        from command in Command,
          where:
            command.id == ^command_id and command.run_id == ^run.id and
              command.generation == ^run.generation and command.kind == ^kind and
              command.state == "pending",
          lock: "FOR UPDATE"
      )

    if is_nil(command), do: rollback(:state_conflict)

    ensure_goal_pause_command_current!(goal, task, command, kind)

    command
    |> Command.changeset(%{state: "applied", applied_at: current})
    |> stamp_update(current)
    |> Repo.update!()
  end

  defp ensure_goal_pause_command_current!(nil, _task, _command, _kind), do: :ok
  defp ensure_goal_pause_command_current!(_goal, _task, _command, kind) when kind != "pause", do: :ok

  defp ensure_goal_pause_command_current!(goal, task, command, "pause") do
    action_id =
      case String.split(command.idempotency_key, ":", parts: 4) do
        ["goal-control", action_id, "pause", task_id] when task_id == task.id ->
          if valid_uuid?(action_id), do: action_id, else: rollback(:goal_authority_required)

        _ ->
          rollback(:goal_authority_required)
      end

    ensure_current_goal_control_action!(goal, goal.current_revision, action_id, "pause")
  end

  @doc false
  def goal_control_idempotency_key(action_id, kind, task_id), do: "goal-control:#{action_id}:#{kind}:#{task_id}"

  defp validate_decision_packet!(task, payload) do
    decision = value(payload, :decision)
    required? = value(task.required_capabilities, :supervisory_control, false) == true

    if (required? or not is_nil(decision)) and
         not (nonempty_text?(value(payload, :question)) and valid_decision?(decision)),
       do: rollback(:invalid_request)
  end

  defp valid_decision?(decision) when is_map(decision) do
    options = value(decision, :options)
    recommendation = value(decision, :recommended_option_id)

    value(decision, :reason) in @decision_reasons and
      nonempty_text?(value(decision, :context)) and is_list(options) and length(options) >= 2 and
      Enum.all?(options, &valid_decision_option?/1) and
      length(Enum.uniq_by(options, &value(&1, :id))) == length(options) and
      (is_nil(recommendation) or Enum.any?(options, &(value(&1, :id) == recommendation)))
  end

  defp valid_decision?(_), do: false

  defp valid_decision_option?(option) do
    is_map(option) and nonempty_text?(value(option, :id)) and
      nonempty_text?(value(option, :label)) and nonempty_text?(value(option, :consequence))
  end

  @doc false
  def validate_decision_choice!(task, run, payload, opts) do
    waiting = current_waiting_context(task, run)

    if waiting && waiting.decision do
      if Keyword.get(opts, :expected_waiting_transition_id) != task.waiting_transition_id,
        do: rollback(:invalid_request)

      option_id = value(payload, :option_id)

      if !Enum.any?(value(waiting.decision, :options, []), &(value(&1, :id) == option_id)),
        do: rollback(:invalid_request)
    end
  end

  defp ensure_transition_fence!(task, run, runtime, fence, target_state, current) do
    if target_state in @terminal_targets do
      ensure_terminal_fence!(task, run, runtime, fence, current)
    else
      ensure_fence!(task, run, runtime, fence, current)
    end
  end

  defp ensure_transition_static_fence!(task, run, runtime, fence, target_state) do
    if target_state in @terminal_targets do
      ensure_terminal_static_fence!(task, run, fence)
    else
      ensure_static_fence!(task, run, runtime, fence)
    end
  end

  @doc false
  def ensure_terminal_fence!(task, run, _runtime, fence, current) do
    ensure_terminal_static_fence!(task, run, fence)

    valid? =
      (run.state in ["claimed", "running", "paused", "waiting_for_input", "cancelling"] and
         not is_nil(run.lease_expires_at) and
         DateTime.after?(run.lease_expires_at, current)) or
        within_terminal_grace?(run, current)

    if !valid?, do: rollback(:terminal_grace_expired)
  end

  defp within_terminal_grace?(%Run{lease_expires_at: %DateTime{} = lease_expires_at}, current) do
    DateTime.compare(
      DateTime.add(lease_expires_at, Run.terminal_grace_ms(), :millisecond),
      current
    ) != :lt
  end

  defp within_terminal_grace?(_run, _current), do: false

  @doc false
  def ensure_terminal_static_fence!(task, run, fence) do
    if !static_fence_matches?(task, run, fence), do: rollback(:ownership_lost)
  end

  # A Goal pause transition consumes a Goal-issued control action and keeps the
  # Goal -> WorkItem -> Task -> Run lock order; its paused Goal state is the authority.
  defp lock_transition_chain(run_id, "paused") do
    {task, run, runtime, goal, _item} = lock_goal_chain(run_id)
    {task, run, runtime, goal, nil}
  end

  # A terminal receipt can still settle an already-started Goal run after its
  # Goal changes. All other progress requires current Goal authority.
  defp lock_transition_chain(run_id, target_state) when target_state in @terminal_targets do
    {task, run, runtime} = lock_chain(run_id)
    {task, run, runtime, nil, nil}
  end

  defp lock_transition_chain(run_id, _target_state), do: lock_goal_chain(run_id)

  defp goal_owned_run?(run_id) do
    Repo.exists?(
      from run in Run,
        join: task in Task,
        on: task.id == run.task_id,
        where: run.id == ^run_id and not is_nil(task.goal_id)
    )
  end

  defp ensure_current_goal_transition_authority!(nil, _item, _task, _target_state), do: :ok

  defp ensure_current_goal_transition_authority!(_goal, _item, _task, target_state)
       when target_state in @terminal_targets or target_state == "paused", do: :ok

  defp ensure_current_goal_transition_authority!(goal, item, task, _target_state) do
    ensure_current_goal_execution!(goal, item, task)
  end

  defp event_replay([], _existing_events), do: :missing

  defp event_replay(events, existing_events) do
    {all_present?, conflict?, stored, _request_hashes} =
      Enum.reduce(events, {true, false, [], %{}}, fn event, acc ->
        accumulate_event_replay(event, existing_events, acc)
      end)

    cond do
      conflict? -> :conflict
      all_present? -> {:replayed, Enum.reverse(stored)}
      true -> :missing
    end
  end

  defp accumulate_event_replay(event, existing_events, {all_present?, conflict?, stored, hashes}) do
    event_id = value(event, :event_id)
    body = event_body(event)
    request_hash = RequestHash.write(body)
    batch_conflict? = batch_hash_conflict?(Map.get(hashes, event_id), request_hash)
    hashes = Map.put_new(hashes, event_id, request_hash)

    case Map.get(existing_events, event_id) do
      nil ->
        {false, conflict? or batch_conflict?, stored, hashes}

      existing ->
        matches? =
          RequestHash.matches?(existing.request_hash, existing.request_hash_version, body)

        {all_present?, conflict? or batch_conflict? or not matches?, [existing | stored], hashes}
    end
  end

  defp batch_hash_conflict?(nil, _request_hash), do: false
  defp batch_hash_conflict?(same, same), do: false
  defp batch_hash_conflict?(_other, _request_hash), do: true

  defp ensure_current_goal_control_action!(goal, revision, action_id, command_kind) do
    action =
      Repo.one(
        from event in GoalEvent,
          where: event.id == ^action_id and event.goal_id == ^goal.id,
          lock: "FOR UPDATE"
      )

    latest_lifecycle_action =
      Repo.one(
        from event in GoalEvent,
          where: event.goal_id == ^goal.id and event.kind in ["pause", "resume", "cancel", "amend"],
          order_by: [desc: event.sequence],
          limit: 1,
          lock: "FOR UPDATE"
      )

    current? =
      current_lifecycle_action?(
        action,
        latest_lifecycle_action,
        goal,
        revision,
        action_id,
        command_kind
      )

    if !current?, do: rollback(:stale_revision)
  end

  defp current_lifecycle_action?(action, latest, goal, revision, action_id, command_kind) do
    not is_nil(action) and action.revision == revision and
      goal.current_revision == revision and
      not is_nil(latest) and latest.id == action_id and
      lifecycle_action_matches?(action.kind, command_kind, goal.state)
  end

  defp lifecycle_action_matches?("pause", "pause", "paused"), do: true
  defp lifecycle_action_matches?("cancel", "cancel", "cancelled"), do: true
  defp lifecycle_action_matches?("amend", kind, "paused") when kind in ["pause", "cancel"], do: true
  defp lifecycle_action_matches?(_action_kind, _command_kind, _goal_state), do: false

  defp valid_event?(event) when is_map(event) do
    valid_uuid?(value(event, :event_id)) and
      is_integer(value(event, :sequence)) and value(event, :sequence) >= 0 and
      is_binary(value(event, :kind)) and is_map(value(event, :payload, %{})) and
      match?(%DateTime{}, value(event, :occurred_at)) and
      jsonb_compatible?(value(event, :payload, %{}))
  end

  defp valid_event?(_), do: false

  defp event_body(event) do
    %{
      sequence: value(event, :sequence),
      kind: value(event, :kind),
      payload: value(event, :payload, %{}),
      occurred_at: value(event, :occurred_at)
    }
  end
end
