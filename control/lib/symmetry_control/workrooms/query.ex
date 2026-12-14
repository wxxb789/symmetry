defmodule SymmetryControl.Workrooms.Query do
  @moduledoc """
  Snapshot-cut and contiguous replay projections for `workroom:<id>`.

  Cold joins, overflow windows (`> 500`), and unverifiable redaction cursors receive an
  authoritative snapshot at `cut_seq`. Warm reconnects receive contiguous events in
  `(after_seq, cut_seq]` plus the authoritative `active_turns` set even when `events`
  is empty, so a silent `NO_REPLY` completion reconciles stale buffers.
  """

  import Ecto.Query

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Text
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.RoomAccess
  alias SymmetryControl.Worktrees.WriterLock

  @window_limit 500
  @snapshot_events 100

  @room_columns [
    :id,
    :project_id,
    :task_id,
    :room_seq,
    :redaction_version,
    :epoch_id,
    :epoch_kind,
    :agent_hops_remaining,
    :max_agent_hops,
    :default_agent_profile,
    :lock_version
  ]

  @doc false
  @spec room_columns() :: [atom()]
  def room_columns, do: @room_columns

  @doc false
  @spec normalize_room(map()) :: map()
  def normalize_room(room) do
    room
    |> Map.update!(:id, &UUID.string/1)
    |> Map.update!(:project_id, &UUID.string/1)
    |> Map.update!(:task_id, &UUID.string/1)
  end

  @spec join(String.t(), Credential.t(), term(), term()) :: {:ok, map()} | {:error, term()}
  def join(workroom_id, credential, after_seq, redaction_version) do
    with {:ok, after_cursor} <- non_negative(after_seq),
         {:ok, client_version} <- non_negative(redaction_version) do
      # Serialize projection readers per workroom via advisory lock + durable PG sequence
      # BEFORE fixing the repeatable-read snapshot so projection_version strictly orders
      # snapshots across concurrent readers and Control restarts (P1-05, P2-02).
      case ordered_projection_read(workroom_id, fn projection_version ->
             case authorized_room(workroom_id, credential) do
               {:ok, room} -> join_room_consistent(room, after_cursor, client_version, projection_version)
               {:error, reason} -> Repo.rollback(reason)
             end
           end) do
        {:ok, payload} -> {:ok, payload}
        {:error, reason} -> {:error, reason}
      end
    end
  end

  defp join_room_consistent(room, after_cursor, client_version, projection_version) do
    cut = room.room_seq

    mode =
      cond do
        after_cursor == 0 -> :snapshot
        after_cursor > cut -> :snapshot
        cut - after_cursor > @window_limit -> :snapshot
        client_version != room.redaction_version -> :snapshot
        true -> :delta
      end

    case mode do
      :snapshot -> snapshot_payload(room, cut, projection_version)
      :delta -> delta_payload(room, after_cursor, cut, projection_version)
    end
  end

  @spec events(String.t(), Credential.t(), keyword()) :: {:ok, map()} | {:error, term()}
  def events(workroom_id, credential, opts) do
    case consistent_read(fn ->
           case authorized_room(workroom_id, credential) do
             {:ok, room} ->
               page = EventLog.list(room.id, opts)

               %{
                 "workroom_id" => room.id,
                 "redaction_version" => page.redaction_version,
                 "cut_seq" => room.room_seq,
                 "events" => page.events
               }

             {:error, reason} ->
               Repo.rollback(reason)
           end
         end) do
      {:ok, page} -> {:ok, page}
      {:error, reason} -> {:error, reason}
    end
  end

  defp consistent_read(fun) do
    if Repo.config()[:pool] == Sandbox or Repo.in_transaction?() do
      Repo.transaction(fun)
    else
      Repo.transaction(fn ->
        Repo.query!("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY")
        fun.()
      end)
    end
  end

  @doc """
  Runs `fun.(projection_version)` under the per-workroom projection lock with a version
  allocated BEFORE its repeatable-read snapshot, so every observation made inside `fun`
  (joins, `room:state_updated`, live turn starts, Diff readbacks) is totally ordered by
  `projection_version` against every other ordered read of the same workroom (P2-02).

  `row_locks: true` is for callbacks that take their own row locks (`FOR KEY SHARE` in
  `Fence.verify_stream!/3`): PostgreSQL rejects those inside a `READ ONLY` transaction, so
  that snapshot is requested as a read-write `REPEATABLE READ` transaction instead.
  """
  @spec ordered_projection_read(String.t(), (pos_integer() -> term()), keyword()) :: {:ok, term()} | {:error, term()}
  def ordered_projection_read(workroom_id, fun, opts \\ []) do
    if Repo.config()[:pool] == Sandbox or Repo.in_transaction?() do
      Repo.transaction(fn ->
        Repo.query!("SELECT pg_advisory_xact_lock($1)", [projection_lock_key(workroom_id)])
        version = next_projection_version()
        fun.(version)
      end)
    else
      ordered_projection_snapshot(workroom_id, fun, opts)
    end
  end

  @doc false
  # The production snapshot: a session advisory lock over a `SET TRANSACTION`-pinned
  # repeatable-read transaction, so `projection_version` is allocated before the snapshot and
  # every ordered read of one workroom serializes. Public so the isolation request itself can be
  # verified on a real (non-sandbox) connection; sandbox callers must use the nested form above.
  @spec ordered_projection_snapshot(String.t(), (pos_integer() -> term()), keyword()) :: {:ok, term()} | {:error, term()}
  def ordered_projection_snapshot(workroom_id, fun, opts \\ []) do
    lock_key = projection_lock_key(workroom_id)

    Repo.checkout(fn ->
      Repo.query!("SELECT pg_advisory_lock($1)", [lock_key])

      try do
        version = next_projection_version()

        Repo.transaction(fn ->
          Repo.query!(snapshot_isolation(opts))
          fun.(version)
        end)
      after
        try do
          Repo.query!("SELECT pg_advisory_unlock($1)", [lock_key])
        rescue
          _ -> :ok
        end
      end
    end)
  end

  defp snapshot_isolation(opts) do
    if Keyword.get(opts, :row_locks, false) do
      "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ WRITE"
    else
      "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY"
    end
  end

  defp projection_lock_key(workroom_id) do
    <<key::signed-64, _::binary>> = :crypto.hash(:sha256, "workroom_projection:" <> to_string(workroom_id))
    key
  end

  defp authorized_room(workroom_id, credential) do
    case room(workroom_id) do
      nil -> {:error, :workroom_not_found}
      room -> if RoomAccess.room_credential_authorized?(room, credential), do: {:ok, room}, else: {:error, :unauthorized}
    end
  end

  defp snapshot_payload(room, cut, projection_version) do
    recent =
      room.id
      |> EventLog.list(before_seq: cut + 1, limit: @snapshot_events)
      |> Map.fetch!(:events)

    %{
      "schema_version" => "symmetry.v2.workroom_join",
      "mode" => "snapshot",
      "workroom_id" => room.id,
      "cut_seq" => cut,
      "redaction_version" => room.redaction_version,
      "active_turns" => EventLog.active_turns(room.id),
      "snapshot" => inspector(room, recent, projection_version)
    }
  end

  defp delta_payload(room, after_cursor, cut, projection_version) do
    projection = build_room_projection(room, projection_version)

    %{
      "schema_version" => "symmetry.v2.workroom_join",
      "mode" => "delta",
      "workroom_id" => room.id,
      "cut_seq" => cut,
      "redaction_version" => room.redaction_version,
      "active_turns" => EventLog.active_turns(room.id),
      "events" =>
        room.id
        |> EventLog.list(after_seq: after_cursor, to_seq: cut, limit: @window_limit)
        |> Map.fetch!(:events),
      "projection" => projection
    }
  end

  defp inspector(room, recent, projection_version) do
    task = task_for_room(room)
    projection = build_room_projection_for_task(room, task, projection_version)

    %{
      "driver" => driver(task),
      "worktree_claim" => projection["worktree_claim"],
      "contract_revision" => contract_revision(room),
      "plan" => projection["plan"],
      "gdd_stage" => projection["gdd_stage"],
      "active_runs" => projection["active_runs"],
      "pending_approvals" => projection["pending_approvals"],
      "diff" => projection["diff"],
      "artifacts" => pinned_artifacts(task),
      "recent_events" => recent,
      "finalized_turns" => EventLog.finalized_turns(room.id),
      "latest_switch" => projection["latest_switch"],
      "projection_version" => projection_version
    }
  end

  defp build_room_projection(room, projection_version) do
    build_room_projection_for_task(room, task_for_room(room), projection_version)
  end

  defp build_room_projection_for_task(room, task, projection_version) do
    %{
      "projection_version" => projection_version,
      "worktree_claim" => worktree_claim(task),
      "active_runs" => active_runs(room.id),
      "gdd_stage" => gdd_stage(task),
      "plan" => plan_items(task),
      "diff" => worktree_diff(task),
      "pending_approvals" => pending_approvals(room.id),
      "latest_switch" => latest_switch(task)
    }
  end

  @doc """
  Allocates a durable, restart-safe monotonically increasing projection version
  from PostgreSQL (`workroom_projection_seq`) so projection frames and `run:turn_started`
  share one cross-restart, cross-node ordering baseline (P1-05, P2-02).
  """
  @spec next_projection_version() :: pos_integer()
  def next_projection_version do
    %{rows: [[seq]]} = Repo.query!("SELECT nextval('workroom_projection_seq')")
    seq
  end

  @doc """
  Broadcasts authoritative live room projection updates (`worktree_claim`,
  `active_runs`, `gdd_stage`, `plan`, `diff`, `pending_approvals`, `active_turns`)
  built inside one consistent read snapshot with a monotonically ordered
  `projection_version` over `workroom:<id>` so already-open clients
  stay authoritative without refreshing or falling back to one-shot HTTP reads (P1-05, P2-02).
  """
  @spec room_state_projection(String.t()) :: {:ok, map()} | :none
  def room_state_projection(workroom_id) when is_binary(workroom_id) do
    case ordered_projection_read(workroom_id, fn version ->
           case room(workroom_id) do
             nil ->
               nil

             room ->
               projection = build_room_projection(room, version)

               Map.merge(projection, %{
                 "workroom_id" => room.id,
                 "cut_seq" => room.room_seq,
                 "active_turns" => EventLog.active_turns(room.id)
               })
           end
         end) do
      {:ok, nil} -> :none
      {:ok, payload} -> {:ok, payload}
      _ -> :none
    end
  end

  @doc "Reads one room projection row, or `nil` when the id is malformed or absent."
  @spec room(term()) :: map() | nil
  def room(workroom_id) do
    case UUID.cast(workroom_id) do
      {:ok, uuid} ->
        from(w in "workrooms", where: w.id == type(^uuid, :binary_id), select: map(w, ^room_columns()))
        |> Repo.one()
        |> case do
          nil -> nil
          room -> normalize_room(room)
        end

      :error ->
        nil
    end
  end

  @doc "Reads the room bound to a task, or `nil` when the task has no room."
  @spec room_for_task(term()) :: map() | nil
  def room_for_task(task_id) do
    with {:ok, uuid} <- UUID.cast(task_id),
         %{} = room <-
           Repo.one(
             from(w in "workrooms",
               where: w.task_id == type(^uuid, :binary_id),
               select: map(w, ^room_columns())
             )
           ) do
      normalize_room(room)
    else
      _other -> nil
    end
  end

  @spec room_ids_for_task(term()) :: [String.t()]
  def room_ids_for_task(task_id) do
    case UUID.cast(task_id) do
      {:ok, uuid} ->
        from(w in "workrooms", where: w.task_id == type(^uuid, :binary_id), select: w.id, limit: 1)
        |> Repo.all()
        |> Enum.map(&UUID.string/1)

      :error ->
        []
    end
  end

  @spec room_ids_for_worktree(term(), term()) :: [String.t()]
  def room_ids_for_worktree(instance_id, worktree_id) do
    with {:ok, inst_uuid} <- UUID.cast(instance_id),
         {:ok, wt_uuid} <- UUID.cast(worktree_id) do
      from(w in "workrooms",
        join: t in "tasks",
        on: t.id == w.task_id,
        where:
          t.host_instance_id == type(^inst_uuid, :binary_id) and
            t.worktree_id == type(^wt_uuid, :binary_id),
        select: w.id
      )
      |> Repo.all()
      |> Enum.map(&UUID.string/1)
    else
      _ -> []
    end
  end

  @doc "Reads one room, rolling back the caller's transaction when it does not exist."
  @spec fetch_room!(String.t()) :: map()
  def fetch_room!(workroom_id) do
    case room(workroom_id) do
      nil -> Repo.rollback(:workroom_not_found)
      room -> room
    end
  end

  @doc "Reads the room id bound to a task, rolling back the caller's transaction when absent."
  @spec room_id_for_task!(String.t()) :: String.t()
  def room_id_for_task!(task_id) do
    uuid = UUID.cast!(task_id)

    case Repo.one(from(w in "workrooms", where: w.task_id == type(^uuid, :binary_id), select: w.id)) do
      nil -> Repo.rollback(:workroom_not_found)
      id -> UUID.string(id)
    end
  end

  @doc "Newest active writer run in `room`, optionally narrowed to one agent profile."
  @spec active_writer_run(map(), String.t() | nil) :: map() | nil
  def active_writer_run(room, target) do
    scope =
      from(r in "runs",
        join: e in "execution_requests",
        on: e.id == r.execution_request_id,
        where:
          e.workroom_id == type(^UUID.cast!(room.id), :binary_id) and
            r.state in ["claimed", "running", "stopping"] and r.access_mode == "writer" and
            not is_nil(r.active_turn_id),
        order_by: [desc: r.inserted_at],
        limit: 1,
        select: %{
          id: r.id,
          instance_id: r.instance_id,
          claim_id: r.claim_id,
          generation: r.generation,
          active_turn_id: r.active_turn_id,
          active_turn_steer_mode: r.active_turn_steer_mode,
          target_agent_profile: e.target_agent_profile,
          request_id: e.id,
          current_generation: e.current_generation
        }
      )

    scope
    |> maybe_target(target)
    |> Repo.one()
    |> case do
      nil ->
        nil

      run ->
        run
        |> Map.update!(:id, &UUID.string/1)
        |> Map.update!(:instance_id, &UUID.string/1)
        |> Map.update!(:claim_id, &UUID.string/1)
        |> Map.update!(:request_id, &UUID.string/1)
    end
  end

  defp maybe_target(query, nil), do: query
  defp maybe_target(query, target), do: where(query, [r, e], e.target_agent_profile == ^target)

  defp task_for_room(%{task_id: nil}), do: nil

  defp task_for_room(%{task_id: task_id}) do
    from(t in "tasks",
      where: t.id == type(^UUID.cast!(task_id), :binary_id),
      select: %{
        id: t.id,
        task_id: t.id,
        title: t.title,
        state: t.state,
        driver_user_id: t.driver_user_id,
        driver_revision: t.driver_revision,
        execution_mode: t.execution_mode,
        mode_generation: t.mode_generation,
        host_instance_id: t.host_instance_id,
        worktree_id: t.worktree_id,
        current_contract_rev: t.current_contract_rev
      }
    )
    |> Repo.one()
    |> case do
      nil ->
        nil

      task ->
        %{
          task
          | id: UUID.string(task.id),
            task_id: UUID.string(task.task_id),
            driver_user_id: UUID.string(task.driver_user_id),
            host_instance_id: UUID.string(task.host_instance_id),
            worktree_id: UUID.string(task.worktree_id)
        }
    end
  end

  defp driver(nil), do: nil
  defp driver(%{driver_user_id: nil}), do: nil

  defp driver(task) do
    %{
      "user_id" => UUID.string(task.driver_user_id),
      "revision" => task.driver_revision,
      "execution_mode" => task.execution_mode,
      "mode_generation" => task.mode_generation
    }
  end

  defp worktree_claim(nil), do: nil

  defp worktree_claim(%{worktree_id: nil}), do: nil
  defp worktree_claim(%{host_instance_id: nil}), do: nil

  defp worktree_claim(task) do
    task.host_instance_id
    |> UUID.string()
    |> WriterLock.fetch(task.worktree_id)
    |> case do
      nil ->
        nil

      claim ->
        %{
          "instance_id" => claim.instance_id,
          "worktree_id" => claim.worktree_id,
          "owner_run_id" => claim.owner_run_id,
          "active_switch_id" => claim.active_switch_id,
          "fenced_until_stop_of_run_id" => claim.fenced_until_stop_of_run_id,
          "lock_version" => claim.lock_version
        }
    end
  end

  defp contract_revision(%{task_id: nil}), do: nil

  defp contract_revision(room) do
    from(c in "task_contract_revisions",
      where: c.task_id == type(^UUID.cast!(room.task_id), :binary_id),
      order_by: [desc: c.revision],
      limit: 1,
      select: %{revision: c.revision, body: c.body}
    )
    |> Repo.one()
    |> case do
      nil -> nil
      contract -> %{"revision" => contract.revision, "body" => Text.truncate_utf8_bytes(contract.body, 8_000)}
    end
  end

  defp plan_items(nil), do: []

  defp plan_items(task) do
    from(p in "task_plan_items",
      where: p.task_id == type(^task.id, :binary_id),
      order_by: [asc: p.ordinal, asc: p.inserted_at],
      limit: 200,
      select: %{item_key: p.item_key, title: p.title, state: p.state, ordinal: p.ordinal}
    )
    |> Repo.all()
    |> Enum.map(fn item ->
      %{"item_key" => item.item_key, "title" => item.title, "state" => item.state, "ordinal" => item.ordinal}
    end)
  end

  defp gdd_stage(nil), do: nil

  defp gdd_stage(task) do
    from(g in "gdd_stage_intents",
      where: g.task_id == type(^task.id, :binary_id),
      order_by: [desc: g.inserted_at],
      limit: 1,
      select: %{
        stage: g.stage,
        state: g.state,
        mode_generation: g.mode_generation,
        subject_commit_oid: g.subject_commit_oid
      }
    )
    |> Repo.one()
    |> case do
      nil ->
        nil

      stage ->
        base = %{"stage" => stage.stage, "state" => stage.state, "mode_generation" => stage.mode_generation}

        if is_binary(stage.subject_commit_oid) and stage.subject_commit_oid != "" do
          Map.put(base, "subject_commit_oid", stage.subject_commit_oid)
        else
          base
        end
    end
  end

  defp active_runs(workroom_id) do
    from(r in "runs",
      join: e in "execution_requests",
      on: e.id == r.execution_request_id,
      where:
        e.workroom_id == type(^UUID.cast!(workroom_id), :binary_id) and
          r.state in ["claimed", "running", "stopping"],
      order_by: [asc: r.inserted_at],
      limit: 32,
      select: %{
        run_id: r.id,
        access_mode: r.access_mode,
        agent_profile: e.target_agent_profile,
        active_turn_id: r.active_turn_id,
        state: r.state
      }
    )
    |> Repo.all()
    |> Enum.map(fn row ->
      %{
        "run_id" => UUID.string(row.run_id),
        "access_mode" => row.access_mode,
        "agent_profile" => row.agent_profile,
        "active_turn_id" => row.active_turn_id,
        "state" => row.state
      }
    end)
  end

  defp pending_approvals(workroom_id) do
    from(a in "approval_requests",
      where: a.workroom_id == type(^UUID.cast!(workroom_id), :binary_id) and a.status == "pending",
      order_by: [desc: a.requested_at],
      limit: 32,
      select: %{
        id: a.id,
        run_id: a.run_id,
        turn_id: a.turn_id,
        status: a.status,
        payload: a.payload,
        requested_at: a.requested_at
      }
    )
    |> Repo.all()
    |> Enum.map(fn row ->
      %{
        "approval_id" => UUID.string(row.id),
        "run_id" => UUID.string(row.run_id),
        "turn_id" => row.turn_id,
        "status" => row.status,
        "payload" => row.payload || %{},
        "requested_at" => if(row.requested_at, do: DateTime.to_iso8601(row.requested_at))
      }
    end)
  end

  defp worktree_diff(nil), do: nil
  defp worktree_diff(task), do: worktree_diff_projection(task.worktree_id)

  @doc "Daemon-reported Diff projection persisted for `worktree_id`, or nil when none was reported."
  @spec worktree_diff_projection(String.t() | nil) :: map() | nil
  def worktree_diff_projection(nil), do: nil

  def worktree_diff_projection(worktree_id) do
    from(w in "worktrees",
      where: w.id == type(^UUID.cast!(worktree_id), :binary_id),
      select: %{read_only: w.read_only, reported_at: w.reported_at}
    )
    |> Repo.one()
    |> case do
      nil ->
        nil

      %{read_only: %{"head" => head} = ro, reported_at: reported_at} ->
        base = %{
          "branch" => ro["branch"] || "",
          "head" => head || "",
          "dirty" => ro["dirty"] == true,
          "changed_paths" => ro["changed_paths"] || 0,
          "reported_at" => if(reported_at, do: DateTime.to_iso8601(reported_at))
        }

        base
        |> maybe_put_diff("diff_stat", ro["diff_stat"])
        |> maybe_put_diff("patch_preview", ro["patch_preview"])

      _empty ->
        nil
    end
  end

  defp maybe_put_diff(map, key, value) when is_binary(value) and value != "" do
    Map.put(map, key, Text.truncate_utf8_bytes(value, 8_192))
  end

  defp maybe_put_diff(map, _key, _value), do: map

  defp latest_switch(nil), do: nil

  defp latest_switch(task) do
    switch_projection(
      from(h in "agent_switch_handoffs",
        where: h.task_id == type(^task.id, :binary_id),
        order_by: [desc: h.inserted_at, desc: h.id],
        limit: 1
      )
    )
  end

  @doc """
  Exact durable handoff record for `switch_id` within the room's task, or nil (P1-05).
  A newer handoff in `latest_switch` can therefore never mask a tracked switch's outcome.
  """
  @spec switch_record(String.t() | nil, term()) :: map() | nil
  def switch_record(task_id, switch_id) when is_binary(task_id) and is_binary(switch_id) do
    with {:ok, task_uuid} <- UUID.cast(task_id),
         {:ok, switch_uuid} <- UUID.cast(switch_id) do
      switch_projection(
        from(h in "agent_switch_handoffs",
          where: h.task_id == type(^task_uuid, :binary_id) and h.switch_id == type(^switch_uuid, :binary_id),
          limit: 1
        )
      )
    else
      :error -> nil
    end
  end

  def switch_record(_task_id, _switch_id), do: nil

  defp switch_projection(query) do
    query
    |> select([h], %{
      switch_id: h.switch_id,
      from_run_id: h.from_run_id,
      to_agent_profile: h.to_agent_profile,
      state: h.state,
      fidelity: h.fidelity,
      completion_error: h.completion_error,
      updated_at: h.updated_at
    })
    |> Repo.one()
    |> case do
      nil ->
        nil

      row ->
        %{
          "switch_id" => UUID.string(row.switch_id),
          "from_run_id" => UUID.string(row.from_run_id),
          "to_agent_profile" => row.to_agent_profile,
          "state" => row.state,
          "fidelity" => row.fidelity,
          "error" => row.completion_error,
          "updated_at" => if(row.updated_at, do: DateTime.to_iso8601(row.updated_at))
        }
    end
  end

  defp pinned_artifacts(nil), do: []

  defp pinned_artifacts(task) do
    from(a in "task_pinned_artifacts",
      where: a.task_id == type(^task.id, :binary_id),
      order_by: [asc: a.inserted_at],
      limit: 100,
      select: %{
        artifact_key: a.artifact_key,
        title: a.title,
        kind: a.kind,
        uri: a.uri,
        sha256: a.sha256
      }
    )
    |> Repo.all()
    |> Enum.map(fn item ->
      %{
        "artifact_key" => item.artifact_key,
        "title" => item.title,
        "kind" => item.kind,
        "uri" => item.uri,
        "sha256" => item.sha256
      }
    end)
  end

  defp non_negative(value) when is_integer(value) and value >= 0, do: {:ok, value}
  defp non_negative(nil), do: {:ok, 0}
  defp non_negative(_value), do: {:error, :invalid_cursor}
end
