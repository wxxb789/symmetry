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
  alias SymmetryControl.Cutover
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Worktrees.WriterLock

  @deliverable_states ["pending", "dispatched"]
  @ackable_states ["applied", "rejected", "unknown"]

  @type scope :: {:workroom, String.t()} | {:task, String.t()} | {:run, String.t()}
  @type notification ::
          {:event, map()}
          | {:events, [map()]}
          | {:room_state, String.t() | nil}
          | {:room_state_for_task, String.t() | nil}
          | {:run_command, String.t(), map()}
          | {:preview_invalidate, String.t(), map()}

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

  `opts[:lock_worktree_scope]` acquires the canonical worktree task/room scope before
  locking a `{:task, task_id}` chain and exposes the locked `bound_room_ids` in `ctx`.
  `opts[:require_cutover_open]` verifies the durable cutover drain guard before any
  other row lock is taken, keeping the cutover singleton first in the lock order.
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
        if Keyword.get(opts, :require_cutover_open, false), do: Cutover.verify_not_draining!()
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
    |> Enum.map(&public_command/1)
  end

  @doc "Projects a durable run command into the canonical `RunCommandFramePayload` shape."
  @spec public_command(map()) :: map()
  def public_command(command) do
    %{
      id: UUID.string(Params.get(command, :id)),
      run_id: UUID.string(Params.get(command, :run_id)),
      command_seq: Params.get(command, :command_seq),
      kind: Params.get(command, :kind),
      covered_room_seq: Params.get(command, :covered_room_seq),
      payload: Params.get(command, :payload) || %{}
    }
  end

  @spec acknowledge(String.t(), Credential.t(), map()) :: {:ok, String.t()} | {:error, term()}
  def acknowledge(workroom_id, credential, attrs) do
    run_id = Params.get(attrs, :run_id)
    command_id = Params.get(attrs, :command_id)
    command_seq = Params.get(attrs, :command_seq)
    outcome = Params.get(attrs, :outcome)

    with {:ok, run_uuid} <- UUID.cast(run_id),
         {:ok, command_uuid} <- UUID.cast(command_id),
         true <- is_integer(command_seq) and command_seq >= 1,
         true <- is_nil(outcome) or outcome in @ackable_states do
      fn ->
        # The Run Fence owns the canonical `task -> room -> run -> request -> lease` locks and
        # the owner/lease-token/expiry/binding/epoch checks, so an ack from a revoked run token
        # or an expired or superseded lease never mutates `runs` or `run_commands`.
        fence = Fence.lock_and_verify!(run_uuid, credential, attrs)

        if fence.request.workroom_id != UUID.cast!(workroom_id) do
          Repo.rollback(:command_not_found)
        end

        command =
          Repo.one(
            from(c in "run_commands",
              where:
                c.id == type(^command_uuid, :binary_id) and c.run_id == type(^run_uuid, :binary_id) and
                  c.command_seq == ^command_seq,
              select: %{id: c.id, kind: c.kind, state: c.state},
              lock: "FOR UPDATE"
            )
          )

        cond do
          is_nil(command) ->
            Repo.rollback(:command_not_found)

          command.kind == "steer" and not is_nil(outcome) ->
            # Steers settle exclusively on the idempotent HTTP steer endpoints.
            Repo.rollback(:invalid_request)

          is_nil(outcome) ->
            if command.state == "pending" do
              Repo.update_all(
                from(c in "run_commands", where: c.id == ^command.id),
                set: [state: "dispatched", updated_at: Clock.now()]
              )
            end

            command.id

          outcome in @ackable_states ->
            settle_command_outcome!(command, outcome)
            command.id

          true ->
            Repo.rollback(:invalid_request)
        end
      end
      |> Repo.transaction()
      |> case do
        {:ok, acknowledged_id} -> {:ok, UUID.string(acknowledged_id)}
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

  defp lock!({:task, task_id}, _credential, _attrs, opts) do
    preview = if Keyword.get(opts, :lock_worktree_scope, false), do: preview_task_binding!(task_id)

    scope_room_ids =
      case preview do
        %{host_instance_id: host_id, worktree_id: wt_id}
        when is_binary(host_id) and is_binary(wt_id) ->
          WriterLock.lock_scope_for_worktree!(host_id, wt_id, [task_id])

        _other ->
          []
      end

    {task, room} = lock_task_and_room_by_task!(task_id)

    if is_map(preview) and
         {task.host_instance_id, task.worktree_id} != {preview.host_instance_id, preview.worktree_id} do
      Repo.rollback(:ownership_lost)
    end

    %{task: task, room: room, bound_room_ids: (scope_room_ids ++ [room.id]) |> Enum.uniq() |> Enum.sort()}
  end

  defp lock!({:workroom, workroom_id}, _credential, _attrs, _opts) do
    {task, room} = lock_task_and_room!(workroom_id)
    %{task: task, room: room}
  end

  defp preview_task_binding!(task_id) do
    uuid = UUID.cast!(task_id)

    case Repo.one(
           from(t in "tasks",
             where: t.id == type(^uuid, :binary_id),
             select: %{host_instance_id: t.host_instance_id, worktree_id: t.worktree_id}
           )
         ) do
      nil ->
        Repo.rollback(:task_not_found)

      row ->
        %{
          host_instance_id: UUID.string(row.host_instance_id),
          worktree_id: UUID.string(row.worktree_id)
        }
    end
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
      {:preview_invalidate, room_id, attrs} -> Notify.invalidate_previews(room_id, attrs)
    end)
  end

  defp scope(query, %Credential{kind: :instance_token, instance_id: instance_id}) do
    where(query, [c, r, _e], r.instance_id == type(^instance_id, :binary_id))
  end

  defp scope(query, %Credential{kind: :run_token, id: run_id}) do
    where(query, [c, _r, _e], c.run_id == type(^run_id, :binary_id))
  end

  defp scope(query, _credential), do: where(query, [c, _r, _e], false)

  defp settle_command_outcome!(command, outcome) do
    if command.state in @deliverable_states do
      Repo.update_all(
        from(c in "run_commands", where: c.id == ^command.id),
        set: [state: outcome, updated_at: Clock.now()]
      )
    end

    :ok
  end

  defp stringify(map) when is_map(map), do: Map.new(map, fn {key, value} -> {to_string(key), value} end)

  defp normal_id(nil), do: nil
  defp normal_id(""), do: nil
  defp normal_id(value) when is_binary(value), do: value
  defp normal_id(_value), do: nil
end
