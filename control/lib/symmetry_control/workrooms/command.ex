defmodule SymmetryControl.Workrooms.Command do
  @moduledoc """
  The single Workroom command pipeline: admission, idempotency, settlement, acknowledgement.

  Every user or system mutation of a room enters through `run/7`, which owns the whole
  ceremony in one place: credential class, canonical `task -> room` (or run-fence) row
  locks, RFC 8785 request digest, `client_command_id` receipt lookup with exact stored
  replay, the mutation itself, receipt persistence, and post-commit notification.

  Run commands (`run_commands`) stay a durable, monotonic delivery ledger: PostgreSQL is
  authoritative, the channel push is a wakeup hint, and acknowledgements are idempotent by
  `(run_id, command_seq, command_id)`.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Steering

  @deliverable_states ["pending", "dispatched"]
  @ackable_states ["applied", "rejected", "unknown"]
  @active_states ["claimed", "running", "stopping"]

  @type scope :: {:workroom, String.t()} | {:task, String.t()} | {:run, String.t()}
  @type notification ::
          {:event, map()}
          | {:events, [map()]}
          | {:room_state, String.t() | nil}
          | {:room_state_for_task, String.t() | nil}
          | {:run_command, String.t(), map()}

  @doc """
  Runs one idempotent room command.

  `attrs` carries `:client_command_id`, the `:digest` fields covered by the receipt, and
  `:actor_user_id` (defaults to the credential's user). `authorize` runs under the lock
  before any receipt is read, so an unauthorized caller can never probe stored responses.
  `body` returns `{exact_receipt, notifications}` (persisted verbatim so a retry replays
  the identical response with `"replayed" => true`), `{:store, stored, receipt, notifications}`
  (separating the stored replay projection from first-execution transient fields),
  `{:replay_store, stored, receipt, notifications}` (an already-settled natural replay), or
  `{:error_commit, reason, notifications}` (commit side effects, publish, and return `{:error, reason}`).
  """
  @type body_result ::
          {map(), [notification()]}
          | {:store, map(), map(), [notification()]}
          | {:replay_store, map(), map(), [notification()]}
          | {:error_commit, term(), [notification()]}

  @spec run(scope(), Credential.t(), String.t(), map(), (map() -> :ok), (map() -> body_result()), keyword()) ::
          {:ok, map()} | {:error, term()}
  def run(scope, credential, kind, attrs, authorize, body, opts \\ []) do
    allowed = Keyword.get(opts, :credential_classes)

    if is_list(allowed) and credential.kind not in allowed do
      {:error, :unauthorized_credential_class}
    else
      do_run(scope, credential, kind, attrs, authorize, body, opts)
    end
  end

  defp do_run(scope, credential, kind, attrs, authorize, body, opts) do
    actor_user_id = Params.get(attrs, :actor_user_id, credential.user_id)
    client_command_id = normal_id(Params.get(attrs, :client_command_id))
    digest = CanonicalJson.sha256(Params.get(attrs, :digest, %{}))

    result =
      Repo.transaction(fn ->
        ctx = lock!(scope, credential, attrs, opts)

        case authorize.(ctx) do
          {:error, reason} -> Repo.rollback(reason)
          _ok -> settle(ctx, actor_user_id, kind, client_command_id, digest, body)
        end
      end)

    case result do
      {:ok, {:outcome, response, notifications}} ->
        publish(notifications)
        response

      {:ok, {receipt, notifications, replayed}} ->
        publish(notifications)
        {:ok, Map.put_new(receipt, "replayed", replayed)}

      {:error, reason} ->
        {:error, reason}
    end
  end

  # ---------------------------------------------------------------------------
  # Canonical room locks
  # ---------------------------------------------------------------------------

  @doc "Locks the canonical `task -> room` chain for a standalone room mutation."
  @spec lock_task_and_room!(String.t()) :: {map() | nil, map()}
  def lock_task_and_room!(workroom_id) do
    room = Query.fetch_room!(workroom_id)
    task = if room.task_id, do: lock_task!(room.task_id)
    {task, lock_room!(room.id)}
  end

  @doc "Locks the canonical `task -> room` chain starting from the task."
  @spec lock_task_and_room_by_task!(String.t()) :: {map(), map()}
  def lock_task_and_room_by_task!(task_id) do
    task = lock_task!(task_id)
    {task, lock_room!(Query.room_id_for_task!(task.id))}
  end

  @spec lock_task!(String.t()) :: map()
  def lock_task!(task_id), do: SymmetryControl.Tasks.lock!(task_id)

  @doc "Locks one workroom row `FOR UPDATE`."
  @spec lock_room!(String.t()) :: map()
  def lock_room!(workroom_id) do
    uuid = UUID.cast!(workroom_id)

    case Repo.one(
           from(w in "workrooms",
             where: w.id == type(^uuid, :binary_id),
             select: map(w, ^Query.room_columns()),
             lock: "FOR UPDATE"
           )
         ) do
      nil -> Repo.rollback(:workroom_not_found)
      room -> Query.normalize_room(room)
    end
  end

  # ---------------------------------------------------------------------------
  # Run command ledger
  # ---------------------------------------------------------------------------

  @doc "Appends the next monotonic run command, returning the durable command hint."
  @spec insert_run_command!(String.t(), String.t(), keyword()) :: map()
  def insert_run_command!(run_id, kind, opts) do
    id = Ecto.UUID.generate()
    seq = next_command_seq!(run_id)
    target_turn_id = Keyword.get(opts, :target_turn_id)

    Repo.insert_all(
      "run_commands",
      [
        %{
          id: UUID.dump(id),
          run_id: UUID.dump(run_id),
          command_seq: seq,
          kind: kind,
          covered_room_seq: Keyword.get(opts, :covered_room_seq),
          target_turn_id: target_turn_id,
          payload: Keyword.get(opts, :payload, %{}),
          state: "pending"
        }
      ],
      returning: [:id, :command_seq]
    )

    %{
      id: id,
      run_id: run_id,
      command_seq: seq,
      kind: kind,
      covered_room_seq: Keyword.get(opts, :covered_room_seq),
      target_turn_id: target_turn_id,
      payload: Keyword.get(opts, :payload, %{})
    }
  end

  @spec next_command_seq!(String.t()) :: pos_integer()
  def next_command_seq!(run_id) do
    current =
      Repo.one(
        from(c in "run_commands",
          where: c.run_id == type(^UUID.cast!(run_id), :binary_id),
          select: max(c.command_seq)
        )
      )

    (current || 0) + 1
  end

  @spec pending(String.t(), Credential.t()) :: [map()]
  def pending(workroom_id, credential) do
    base =
      from(c in "run_commands",
        join: r in "runs",
        on: r.id == c.run_id,
        join: e in "execution_requests",
        on: e.id == r.execution_request_id,
        where:
          e.workroom_id == type(^UUID.cast!(workroom_id), :binary_id) and
            c.state in ^@deliverable_states,
        order_by: [asc: c.command_seq],
        select: %{
          id: c.id,
          run_id: c.run_id,
          command_seq: c.command_seq,
          kind: c.kind,
          covered_room_seq: c.covered_room_seq,
          payload: c.payload
        }
      )

    base
    |> scope(credential)
    |> Repo.all()
    |> Enum.map(fn command ->
      %{
        run_id: UUID.string(command.run_id),
        id: UUID.string(command.id),
        command_seq: command.command_seq,
        kind: command.kind,
        covered_room_seq: command.covered_room_seq,
        payload: command.payload || %{}
      }
    end)
  end

  @spec acknowledge(String.t(), Credential.t(), map()) :: :ok | {:error, term()}
  def acknowledge(workroom_id, credential, attrs) do
    run_id = Params.get(attrs, :run_id)
    command_id = Params.get(attrs, :command_id)
    command_seq = Params.get(attrs, :command_seq)
    outcome = Params.get(attrs, :outcome)
    applied_in_turn_id = Params.get(attrs, :applied_in_turn_id) || Params.get(attrs, :turn_id)

    with {:ok, run_uuid} <- UUID.cast(run_id),
         {:ok, command_uuid} <- UUID.cast(command_id),
         true <- is_integer(command_seq) and command_seq >= 1,
         true <- is_nil(outcome) or outcome in @ackable_states do
      fn ->
        {_task, room} = lock_task_and_room!(workroom_id)
        run = lock_run!(run_id)

        command =
          Repo.one(
            from(c in "run_commands",
              join: r in "runs",
              on: r.id == c.run_id,
              join: e in "execution_requests",
              on: e.id == r.execution_request_id,
              where:
                c.id == type(^command_uuid, :binary_id) and c.run_id == type(^run_uuid, :binary_id) and
                  c.command_seq == ^command_seq and
                  e.workroom_id == type(^UUID.cast!(workroom_id), :binary_id),
              select: %{
                id: c.id,
                kind: c.kind,
                state: c.state,
                covered_room_seq: c.covered_room_seq,
                target_turn_id: c.target_turn_id,
                applied_in_turn_id: c.applied_in_turn_id,
                instance_id: r.instance_id,
                target_agent_profile: e.target_agent_profile
              },
              lock: "FOR UPDATE"
            )
          )

        cond do
          is_nil(command) ->
            Repo.rollback(:command_not_found)

          not owns_run?(credential, run_id, UUID.string(command.instance_id)) ->
            Repo.rollback(:unauthorized)

          outcome in @ackable_states ->
            settle_command_outcome!(room, run, command, outcome, applied_in_turn_id)

          command.state == "pending" ->
            Repo.update_all(
              from(c in "run_commands", where: c.id == ^command.id),
              set: [state: "dispatched", updated_at: Clock.now()]
            )

            :ok

          true ->
            :ok
        end
      end
      |> Repo.transaction()
      |> case do
        {:ok, :ok} -> :ok
        {:error, reason} -> {:error, reason}
      end
    else
      _other -> {:error, :invalid_command}
    end
  end

  # ---------------------------------------------------------------------------
  # Internals
  # ---------------------------------------------------------------------------

  defp lock!({:run, run_id}, credential, attrs, opts) do
    fence = Fence.lock_and_verify!(run_id, credential, attrs, opts)
    %{task: fence.task, room: fence.room, run: fence.run, request: fence.request, lease: fence.lease}
  end

  defp lock!({:task, task_id}, _credential, _attrs, _opts) do
    {task, room} = lock_task_and_room_by_task!(task_id)
    %{task: task, room: room}
  end

  defp lock!({:workroom, workroom_id}, _credential, _attrs, _opts) do
    {task, room} = lock_task_and_room!(workroom_id)
    %{task: task, room: room}
  end

  defp settle(ctx, actor_user_id, kind, client_command_id, digest, body) do
    case lookup_receipt(ctx.room.id, actor_user_id, kind, client_command_id, digest) do
      :conflict ->
        Repo.rollback(:idempotency_conflict)

      {:replay, stored} ->
        {stored, [], true}

      :none ->
        case body.(ctx) do
          {:error_commit, reason, notifications} ->
            {:outcome, {:error, reason}, notifications}

          {:replay_store, stored, receipt, notifications} ->
            store_receipt!(ctx.room.id, actor_user_id, kind, client_command_id, digest, stringify(stored))
            {stringify(receipt), notifications, true}

          {:store, stored, receipt, notifications} ->
            store_receipt!(ctx.room.id, actor_user_id, kind, client_command_id, digest, stringify(stored))
            {stringify(receipt), notifications, false}

          {receipt, notifications} ->
            receipt = stringify(receipt)
            store_receipt!(ctx.room.id, actor_user_id, kind, client_command_id, digest, receipt)
            {receipt, notifications, false}
        end
    end
  end

  defp lookup_receipt(_workroom_id, nil, _kind, _client_command_id, _digest), do: :none
  defp lookup_receipt(_workroom_id, _user_id, _kind, nil, _digest), do: :none

  defp lookup_receipt(workroom_id, user_id, kind, client_command_id, digest) do
    case Repo.one(
           from(m in "workroom_mutation_receipts",
             where:
               m.workroom_id == type(^UUID.cast!(workroom_id), :binary_id) and
                 m.actor_user_id == type(^UUID.cast!(user_id), :binary_id) and
                 m.command_kind == ^kind and
                 m.client_command_id == ^client_command_id,
             select: %{request_sha256: m.request_sha256, response: m.response},
             lock: "FOR UPDATE"
           )
         ) do
      nil ->
        :none

      %{request_sha256: stored, response: response} ->
        if byte_size(stored) == byte_size(digest) and
             SymmetryControl.Accounts.Token.secure_compare(stored, digest) do
          {:replay, response || %{}}
        else
          :conflict
        end
    end
  end

  defp store_receipt!(_workroom_id, nil, _kind, _client_command_id, _digest, _response), do: :ok
  defp store_receipt!(_workroom_id, _user_id, _kind, nil, _digest, _response), do: :ok

  defp store_receipt!(workroom_id, user_id, kind, client_command_id, digest, response) do
    Repo.insert_all(
      "workroom_mutation_receipts",
      [
        %{
          workroom_id: UUID.dump(workroom_id),
          actor_user_id: UUID.dump(user_id),
          command_kind: kind,
          client_command_id: client_command_id,
          request_sha256: digest,
          response: response
        }
      ],
      on_conflict: :nothing
    )

    :ok
  end

  defp publish(notifications) do
    Enum.each(notifications, fn
      {:event, event} -> Notify.event(event)
      {:events, events} -> Notify.events(events)
      {:room_state, room_id} -> Notify.room_state(room_id)
      {:room_state_for_task, task_id} -> Notify.room_state_for_task(task_id)
      {:run_command, room_id, command} -> Notify.run_command(room_id, command)
    end)
  end

  defp scope(query, %Credential{kind: :instance_token, instance_id: instance_id}) do
    where(query, [c, r, _e], r.instance_id == type(^instance_id, :binary_id))
  end

  defp scope(query, %Credential{kind: :run_token, id: run_id}) do
    where(query, [c, _r, _e], c.run_id == type(^run_id, :binary_id))
  end

  defp scope(query, _credential), do: where(query, [c, _r, _e], false)

  defp owns_run?(%Credential{kind: :instance_token, instance_id: instance_id}, _run_id, run_instance) do
    instance_id == run_instance
  end

  defp owns_run?(%Credential{kind: :run_token, id: run_id}, run_id, _run_instance), do: true
  defp owns_run?(_credential, _run_id, _run_instance), do: false

  defp lock_run!(run_id) do
    from(r in "runs",
      where: r.id == type(^UUID.cast!(run_id), :binary_id),
      select: %{
        id: r.id,
        instance_id: r.instance_id,
        state: r.state,
        active_turn_id: r.active_turn_id,
        last_turn_id: r.last_turn_id
      },
      lock: "FOR UPDATE"
    )
    |> Repo.one()
    |> case do
      nil ->
        Repo.rollback(:run_not_found)

      run ->
        %{run | id: UUID.string(run.id), instance_id: UUID.string(run.instance_id)}
    end
  end

  # P1-03 & P1-07: One verified steer-settlement policy matching Steering.ack_applied/4.
  # NEVER substitute command.target_turn_id or run.active_turn_id for daemon-reported
  # applied_in_turn_id, and NEVER accept `applied` unless the reported turn matches the
  # intended target_turn_id AND is either the live active turn or the verified last_turn_id.
  defp settle_command_outcome!(room, run, %{kind: "steer"} = command, outcome, applied_in_turn_id) do
    tracker =
      Repo.one(
        from(e in "execution_requests",
          where:
            e.workroom_id == type(^room.id, :binary_id) and
              e.cause_event_seq == ^command.covered_room_seq and
              e.target_agent_profile == ^command.target_agent_profile and
              e.disposition in ["steer", "steer_unknown", "wake"],
          order_by: [desc: e.inserted_at],
          limit: 1,
          select: %{id: e.id, disposition: e.disposition, state: e.state},
          lock: "FOR UPDATE"
        )
      )

    case outcome do
      "applied" ->
        turn_active? = run.active_turn_id == applied_in_turn_id and run.state in @active_states
        historical_turn? = is_nil(run.active_turn_id) and run.last_turn_id == applied_in_turn_id

        cond do
          not is_binary(applied_in_turn_id) or byte_size(applied_in_turn_id) not in 1..256 ->
            Repo.rollback(:invalid_turn_id)

          is_binary(command.target_turn_id) and command.target_turn_id != "" and
              command.target_turn_id != applied_in_turn_id ->
            Repo.rollback(:turn_mismatch)

          not turn_active? and not historical_turn? ->
            Repo.rollback(:turn_mismatch)

          true ->
            normalized_cmd = Map.update!(command, :id, &UUID.string/1)
            normalized_tracker = tracker && Map.update!(tracker, :id, &UUID.string/1)

            Steering.settle_steer_applied_locked!(
              run,
              normalized_cmd,
              normalized_tracker,
              applied_in_turn_id,
              turn_active?
            )

            :ok
        end

      "unknown" ->
        if command.state in @deliverable_states do
          Repo.update_all(
            from(c in "run_commands", where: c.id == ^command.id),
            set: [state: "unknown", updated_at: Clock.now()]
          )

          if tracker && tracker.disposition == "steer" do
            Repo.update_all(
              from(e in "execution_requests", where: e.id == ^tracker.id),
              set: [disposition: "steer_unknown", state: "pending", updated_at: Clock.now()]
            )
          end
        end

        :ok

      "rejected" ->
        if command.state in @deliverable_states do
          Repo.update_all(
            from(c in "run_commands", where: c.id == ^command.id),
            set: [state: "rejected", updated_at: Clock.now()]
          )

          if tracker && tracker.disposition == "steer" do
            Repo.update_all(
              from(e in "execution_requests", where: e.id == ^tracker.id),
              set: [disposition: "wake", state: "pending", updated_at: Clock.now()]
            )
          end
        end

        :ok
    end
  end

  defp settle_command_outcome!(_room, _run, command, outcome, turn_id) do
    if command.state in @deliverable_states do
      updates =
        if outcome == "applied" and is_binary(turn_id) and turn_id != "" do
          [state: outcome, applied_in_turn_id: turn_id, updated_at: Clock.now()]
        else
          [state: outcome, updated_at: Clock.now()]
        end

      Repo.update_all(from(c in "run_commands", where: c.id == ^command.id), set: updates)
    end

    :ok
  end

  defp stringify(map) when is_map(map), do: Map.new(map, fn {key, value} -> {to_string(key), value} end)

  defp normal_id(nil), do: nil
  defp normal_id(""), do: nil
  defp normal_id(value) when is_binary(value), do: value
  defp normal_id(_value), do: nil
end
