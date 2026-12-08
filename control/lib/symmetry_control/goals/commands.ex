defmodule SymmetryControl.Goals.Commands do
  @moduledoc false

  import Ecto.Query
  import SymmetryControl.Goals.ContractValidation, only: [validate_contract: 3]

  import SymmetryControl.Goals.EventsReceipts,
    only: [
      append_event!: 8,
      enqueue_goal_control!: 2,
      ensure_preconditions!: 2,
      receipt!: 2,
      replay_command: 3,
      replay_command_after_conflict: 3,
      replay_create: 2,
      replay_event: 2
    ]

  import SymmetryControl.Goals.Internal,
    only: [
      ensure_project_active!: 1,
      goal_project_id!: 1,
      lock_command_goal!: 2,
      lock_project!: 1,
      normalize_map: 1,
      now: 1,
      rollback: 1,
      stamp_insert: 2,
      valid_uuid: 1
    ]

  alias SymmetryControl.Goals.Commands.Envelope
  alias SymmetryControl.Goals.Commands.Handlers
  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Goals.GoalControl
  alias SymmetryControl.Goals.GoalEvent
  alias SymmetryControl.Goals.GoalRevision
  alias SymmetryControl.Goals.Workers.WakeupWorker
  alias SymmetryControl.Orchestration.Scheduler
  alias SymmetryControl.Repo

  def create_goal(project_id, attrs, actor_ref, opts \\ [])

  def create_goal(project_id, attrs, actor_ref, opts)
      when is_binary(project_id) and is_map(attrs) and is_binary(actor_ref) and is_list(opts) do
    attrs = normalize_map(attrs)

    with :ok <- valid_uuid(project_id),
         :ok <- Envelope.valid_actor(actor_ref),
         {:ok, %{mutation_id: mutation_id, title: title, initial_revision: initial_revision}} <-
           Envelope.parse_create_envelope(attrs) do
      body = %{project_id: project_id, title: title, initial_revision: initial_revision}

      create_or_replay_goal(
        project_id,
        attrs,
        title,
        initial_revision,
        mutation_id,
        actor_ref,
        body,
        opts
      )
    end
  end

  def create_goal(_, _, _, _), do: {:error, :invalid_request}

  defp create_or_replay_goal(project_id, attrs, title, initial_revision, mutation_id, actor_ref, body, opts) do
    case replay_create(mutation_id, body) do
      {:ok, receipt} ->
        {:ok, receipt, :replayed}

      :missing ->
        with :ok <- Envelope.validate_goal_contract(:goal_create, attrs, opts),
             :ok <- Envelope.valid_initial_revision(initial_revision, opts) do
          create_new_goal(
            project_id,
            title,
            initial_revision,
            mutation_id,
            actor_ref,
            body,
            opts
          )
        end

      {:error, reason} ->
        {:error, reason}
    end
  end

  def command(goal_id, command, actor_ref, opts \\ [])

  def command(goal_id, command, actor_ref, opts)
      when is_binary(goal_id) and is_map(command) and is_binary(actor_ref) and is_list(opts) do
    command = normalize_map(command)

    with :ok <- valid_uuid(goal_id),
         :ok <- Envelope.valid_actor(actor_ref),
         {:ok, parsed} <- Envelope.parse_command(command, opts) do
      body = Map.take(parsed, [:expected_version, :expected_revision, :kind, :payload])

      fn ->
        case replay_command(goal_id, parsed.mutation_id, body) do
          {:ok, receipt} -> {:replayed, receipt}
          :missing -> execute_command(goal_id, parsed, actor_ref, body, opts)
          {:error, reason} -> rollback(reason)
        end
      end
      |> Repo.transaction()
      |> unwrap_command_transaction(goal_id, parsed.mutation_id, body)
      |> maybe_wake_command(parsed.kind)
    end
  end

  def command(_, _, _, _), do: {:error, :invalid_request}

  defp unwrap_command_transaction({:ok, {:created, receipt}}, _goal_id, _mutation_id, _body), do: {:ok, receipt, :created}

  defp unwrap_command_transaction({:ok, {:replayed, receipt}}, _goal_id, _mutation_id, _body),
    do: {:ok, receipt, :replayed}

  defp unwrap_command_transaction({:error, :idempotency_conflict}, goal_id, mutation_id, body) do
    case replay_command_after_conflict(goal_id, mutation_id, body) do
      {:ok, receipt} -> {:ok, receipt, :replayed}
      {:error, :internal_error} -> {:error, :internal_error}
      _ -> {:error, :idempotency_conflict}
    end
  end

  defp unwrap_command_transaction({:error, reason}, _goal_id, _mutation_id, _body), do: {:error, reason}

  defp maybe_wake_command({:ok, _receipt, _disposition} = result, kind) when kind in ["request_plan", "admit_task"] do
    if !Repo.in_transaction?(), do: Scheduler.wake()
    result
  end

  defp maybe_wake_command(result, _kind), do: result

  defp create_new_goal(project_id, title, initial_revision, mutation_id, actor_ref, body, opts) do
    current = now(opts)

    fn ->
      project = lock_project!(project_id)

      case Repo.one(from(event in GoalEvent, where: event.id == ^mutation_id, lock: "FOR UPDATE")) do
        nil ->
          insert_new_goal!(
            %{
              project: project,
              project_id: project_id,
              title: title,
              initial_revision: initial_revision,
              mutation_id: mutation_id,
              actor_ref: actor_ref,
              body: body,
              current: current
            },
            opts
          )

        event ->
          case replay_event(event, body) do
            {:ok, receipt} -> {:replayed, receipt}
            {:error, reason} -> rollback(reason)
          end
      end
    end
    |> Repo.transaction()
    |> unwrap_create_transaction(mutation_id, body)
  end

  defp insert_new_goal!(
         %{
           project: project,
           project_id: project_id,
           title: title,
           initial_revision: initial_revision,
           mutation_id: mutation_id,
           actor_ref: actor_ref,
           body: body,
           current: current
         },
         opts
       ) do
    ensure_project_active!(project)
    goal_id = Ecto.UUID.generate()

    goal =
      %Goal{id: goal_id}
      |> Goal.changeset(%{
        project_id: project_id,
        title: title,
        state: "draft",
        current_revision: 1,
        event_sequence: 0
      })
      |> stamp_insert(current)
      |> Repo.insert!()

    revision_attrs = Envelope.revision_attrs(goal.id, 1, initial_revision, actor_ref)

    case validate_contract(
           :goal_revision,
           Envelope.goal_revision_wire(revision_attrs, current),
           opts
         ) do
      :ok -> :ok
      {:error, reason} -> rollback({:invalid_contract, reason})
    end

    revision =
      %GoalRevision{}
      |> GoalRevision.changeset(revision_attrs)
      |> stamp_insert(current)
      |> Repo.insert!()

    response = %{
      "goal_id" => goal.id,
      "mutation_id" => mutation_id,
      "state" => "draft",
      "version" => goal.operator_version + 1,
      "current_revision" => revision.revision
    }

    event =
      append_event!(goal, mutation_id, "goal_created", actor_ref, body, response, opts, true)

    goal = Repo.get!(Goal, goal.id)
    {:created, receipt!(goal, event)}
  end

  defp unwrap_create_transaction({:ok, {:created, receipt}}, _mutation_id, _body), do: {:ok, receipt, :created}

  defp unwrap_create_transaction({:ok, {:replayed, receipt}}, _mutation_id, _body), do: {:ok, receipt, :replayed}

  defp unwrap_create_transaction({:error, :idempotency_conflict}, mutation_id, body) do
    case replay_create(mutation_id, body) do
      {:ok, receipt} -> {:ok, receipt, :replayed}
      {:error, :internal_error} -> {:error, :internal_error}
      _ -> {:error, :idempotency_conflict}
    end
  end

  defp unwrap_create_transaction({:error, reason}, _mutation_id, _body), do: {:error, reason}

  defp execute_command(goal_id, parsed, actor_ref, body, opts) do
    # Exact receipts stay readable after archival. New authority must serialize
    # with archival before taking the Goal lock.
    with :missing <- replay_command_or_rollback!(goal_id, parsed.mutation_id, body),
         project = goal_id |> goal_project_id!() |> lock_project!(),
         :missing <- replay_command_or_rollback!(goal_id, parsed.mutation_id, body),
         _active = ensure_project_active!(project),
         goal = lock_command_goal!(goal_id, parsed.mutation_id),
         :missing <- replay_command_or_rollback!(goal.id, parsed.mutation_id, body) do
      commit_command!(goal, parsed, actor_ref, body, opts)
    end
  end

  defp replay_command_or_rollback!(goal_id, mutation_id, body) do
    case replay_command(goal_id, mutation_id, body) do
      {:ok, receipt} -> {:replayed, receipt}
      :missing -> :missing
      {:error, reason} -> rollback(reason)
    end
  end

  defp commit_command!(goal, parsed, actor_ref, body, opts) do
    case Envelope.validate_goal_contract(:goal_command, parsed.document, opts) do
      :ok -> :ok
      {:error, reason} -> rollback(reason)
    end

    ensure_preconditions!(goal, parsed)
    {goal, response} = Handlers.apply_command!(goal, parsed, actor_ref, opts)

    if parsed.kind in ["pause", "resume", "cancel", "amend"] do
      GoalControl.reject_pending_goal_control_commands!(goal.id, now(opts))
    end

    response =
      if parsed.kind in ["pause", "cancel", "amend"],
        do: Map.put(response, "control_action_id", parsed.mutation_id),
        else: response

    event =
      append_event!(goal, parsed.mutation_id, parsed.kind, actor_ref, body, response, opts, true)

    if parsed.kind in ["pause", "cancel", "amend"],
      do: enqueue_goal_control!(goal, event)

    if parsed.kind in ["request_plan", "admit_task"] do
      %{"goal_id" => goal.id}
      |> WakeupWorker.new(unique: false)
      |> Oban.insert!()
    end

    goal = Repo.get!(Goal, goal.id)
    {:created, receipt!(goal, event)}
  end
end
