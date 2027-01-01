defmodule SymmetryControl.Workrooms.Approvals do
  @moduledoc """
  Native CLI approval prompt lifecycle bound to `(run_id, turn_id)`.

  A pending request is resolved only by the current driver. Switching agents, aborting
  the run, or a worktree fence expiry transitions pending requests to `expired` so a
  stale prompt never blocks a replacement writer.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Execution.Fence.Lease
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs.Run
  alias SymmetryControl.Text
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.RoomAccess
  alias SymmetryControl.Workrooms.StateVersion
  alias SymmetryControl.Worktrees.Occupancy

  require Lease

  @active_states Run.active_states()

  @spec request(String.t(), String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def request(workroom_id, run_id, credential, attrs) do
    turn_id = Params.get(attrs, :turn_id)
    requested_approval_id = Params.get(attrs, :approval_id)

    if not is_binary(turn_id) or byte_size(turn_id) not in 1..256 do
      {:error, :invalid_turn_id}
    else
      case validate_optional_uuid(requested_approval_id) do
        :error ->
          {:error, :invalid_approval_id}

        {:ok, client_approval_id} ->
          do_request(workroom_id, run_id, credential, attrs, turn_id, client_approval_id)
      end
    end
  end

  defp do_request(workroom_id, run_id, credential, attrs, turn_id, client_approval_id) do
    result =
      Repo.transaction(fn ->
        case Fence.lock_prompt_request!(run_id, credential, attrs, workroom_id, client_approval_id) do
          {:replay, fence, row} ->
            replay_request!(fence, row, turn_id, requested_payload(attrs))

          {:new, fence} ->
            create_prompt!(fence, turn_id, client_approval_id, requested_payload(attrs))
        end
      end)

    with {:ok, receipt} <- result do
      if receipt.event, do: Notify.event(receipt.event)
      if receipt.replayed == false, do: Notify.room_state(workroom_id)
      {:ok, receipt}
    end
  end

  defp requested_payload(attrs), do: Params.get(attrs, :payload, %{}) || %{}

  # Exact-ID replay across ALL states (`pending`, `approved`, `rejected`, `expired`).
  defp replay_request!(%{room: room, run: run}, row, turn_id, requested_payload) do
    if UUID.string(row.workroom_id) != room.id or
         UUID.string(row.run_id) != run.id or
         row.turn_id != turn_id or
         CanonicalJson.sha256(row.payload || %{}) != CanonicalJson.sha256(requested_payload) do
      Repo.rollback(:idempotency_conflict)
    end

    decision = if row.status in ["approved", "rejected"], do: row.status

    %{
      replayed: true,
      approval_id: UUID.string(row.id),
      event: nil,
      state: row.status,
      status: row.status,
      decision: decision
    }
  end

  # Creation-only checks run strictly after the exact-ID replay lookup fails.
  defp create_prompt!(%{room: room, run: run, request: request}, turn_id, client_approval_id, requested_payload) do
    if run.state not in @active_states, do: Repo.rollback(:run_not_active)
    if run.active_turn_id != turn_id, do: Repo.rollback(:turn_not_active)

    # Reject prompt creation once a switch or stop-fence has been initiated for the task worktree.
    if switch_fenced?(room.task_id), do: Repo.rollback(:switch_in_progress)

    existing_pending =
      Repo.one(
        from(a in "approval_requests",
          where: a.run_id == type(^run.id, :binary_id) and a.turn_id == ^turn_id and a.status == "pending",
          select: %{id: a.id, status: a.status, payload: a.payload},
          lock: "FOR UPDATE"
        )
      )

    case existing_pending do
      %{id: id, status: status, payload: stored_payload} ->
        existing_id = UUID.string(id)

        if (not is_nil(client_approval_id) and client_approval_id != existing_id) or
             CanonicalJson.sha256(stored_payload || %{}) != CanonicalJson.sha256(requested_payload) do
          Repo.rollback(:idempotency_conflict)
        end

        %{replayed: true, approval_id: existing_id, event: nil, state: status, status: status, decision: nil}

      nil ->
        # P1-08: Honor daemon-supplied deterministic UUID so the daemon can
        # pre-register `approval_id <-> native_prompt_id` BEFORE the HTTP POST
        # and never race an immediate driver decision broadcast!
        approval_id = client_approval_id || Ecto.UUID.generate()

        Repo.insert_all("approval_requests", [
          %{
            id: Ecto.UUID.dump!(approval_id),
            workroom_id: Ecto.UUID.dump!(room.id),
            run_id: Ecto.UUID.dump!(run.id),
            turn_id: turn_id,
            status: "pending",
            payload: requested_payload
          }
        ])

        event =
          EventLog.append!(room, %{
            kind: "approval_state",
            author_kind: "agent",
            author_agent_profile: request.target_agent_profile,
            source_run_id: run.id,
            source_turn_id: turn_id,
            payload: approval_pending_event_payload(approval_id, run.id, turn_id, requested_payload)
          })

        StateVersion.bump!(room.id)

        %{replayed: false, approval_id: approval_id, event: event, state: "pending", status: "pending", decision: nil}
    end
  end

  defp approval_pending_event_payload(approval_id, run_id, turn_id, requested_payload) do
    requested_payload
    |> bounded_approval_payload()
    |> Map.merge(%{
      "approval_request_id" => approval_id,
      "status" => "pending",
      "run_id" => run_id,
      "turn_id" => turn_id
    })
  end

  @doc "Projects bounded tool preview metadata for live events and pending approvals."
  @spec bounded_approval_payload(term()) :: map()
  def bounded_approval_payload(payload) when is_map(payload) do
    tool = non_empty_string(payload["tool"])
    tool_name = non_empty_string(payload["tool_name"]) || tool

    %{}
    |> maybe_put_preview("tool_name", tool_name, 128)
    |> maybe_put_preview("tool", tool, 128)
    |> maybe_put_preview("command", payload["command"], 512)
    |> maybe_put_preview("summary", payload["summary"], 512)
  end

  def bounded_approval_payload(_payload), do: %{}

  defp non_empty_string(val) when is_binary(val) and val != "", do: val
  defp non_empty_string(_), do: nil

  defp maybe_put_preview(map, key, val, max_bytes) when is_binary(val) and val != "" do
    Map.put(map, key, Text.truncate_utf8_bytes(val, max_bytes))
  end

  defp maybe_put_preview(map, _key, _val, _max_bytes), do: map

  defp validate_optional_uuid(nil), do: {:ok, nil}
  defp validate_optional_uuid(""), do: {:ok, nil}

  defp validate_optional_uuid(val) when is_binary(val) do
    case Ecto.UUID.cast(val) do
      {:ok, uuid} -> {:ok, uuid}
      :error -> :error
    end
  end

  defp validate_optional_uuid(_), do: :error

  @spec resolve(String.t(), String.t(), Credential.t(), String.t(), String.t() | nil) ::
          {:ok, map()} | {:error, term()}
  def resolve(workroom_id, approval_id, credential, decision, client_command_id \\ nil) do
    cond do
      credential.kind != :user_session ->
        {:error, :unauthorized_credential_class}

      decision not in ["approved", "rejected"] ->
        {:error, :invalid_decision}

      true ->
        cmd_attrs = %{
          client_command_id: client_command_id,
          digest: %{
            "workroom_id" => workroom_id,
            "approval_id" => approval_id,
            "decision" => decision
          }
        }

        {:workroom, workroom_id}
        |> Command.run(
          credential,
          "approve_tool",
          cmd_attrs,
          fn ctx ->
            RoomAccess.authorize_room_member!(ctx.room, credential)
            RoomAccess.authorize_driver!(ctx.task, credential)
          end,
          fn ctx -> apply_resolve(ctx.room, approval_id, credential, decision) end
        )
        |> case do
          {:ok, stored} -> {:ok, resolve_receipt(stored)}
          {:error, reason} -> {:error, reason}
        end
    end
  end

  defp apply_resolve(room, approval_id, credential, decision) do
    # Peek the approval's run id unlocked; the Fence locks the approval after its run.
    approval_run_id = fetch_approval_run_id!(room.id, approval_id)
    %{run: run, lease: lease, approvals: rows} = Fence.lock_prompts!(approval_run_id, room.id, {:id, approval_id})
    approval = require_pending!(rows)

    if run.state not in @active_states or run.active_turn_id != approval.turn_id or
         not Lease.lease_live?(lease.expires_at, Clock.now()) or
         switch_fenced?(room.task_id) do
      notifications =
        case expire_for_run!(room, run.id) do
          [] ->
            []

          events ->
            StateVersion.bump!(room.id)
            [{:events, events}, {:room_state, room.id}]
        end

      {:error_commit, :approval_expired, notifications}
    else
      Repo.update_all(
        from(a in "approval_requests", where: a.id == type(^approval.id, :binary_id)),
        set: [
          status: decision,
          resolved_at: Clock.now(),
          resolved_by_user_id: Ecto.UUID.dump!(credential.user_id)
        ]
      )

      command =
        run.id
        |> Command.insert_run_command!("approve_tool",
          target_turn_id: approval.turn_id,
          payload: %{
            "approval_request_id" => approval.id,
            "decision" => decision,
            "run_id" => run.id,
            "turn_id" => approval.turn_id,
            "resolved_by_user_id" => credential.user_id
          }
        )
        |> Command.public_command()

      event =
        EventLog.append!(room, %{
          kind: "approval_state",
          author_kind: "user",
          author_user_id: credential.user_id,
          payload: %{
            "approval_request_id" => approval.id,
            "status" => decision,
            "run_id" => approval.run_id,
            "turn_id" => approval.turn_id,
            "command_id" => command.id
          }
        })

      StateVersion.bump!(room.id)

      stored = %{"approval_id" => approval.id, "status" => decision, "event_seq" => event["seq"]}
      receipt = Map.merge(stored, %{"event" => event, "command" => command})
      {:store, stored, receipt, [{:event, event}, {:run_command, room.id, command}, {:room_state, room.id}]}
    end
  end

  defp resolve_receipt(stored) do
    replayed = stored["replayed"] == true

    %{
      replayed: replayed,
      approval_id: stored["approval_id"],
      status: stored["status"],
      event: if(replayed, do: nil, else: stored["event"]),
      command: if(replayed, do: nil, else: stored["command"])
    }
  end

  @doc """
  Proactively expires pending tool approval requests whose owning run lease has
  already expired, emitting durable `approval_state` expiry events (P1-08).

  Re-verifies lease, run state, and turn state INSIDE the DB transaction AFTER
  acquiring the run, lease, and approval row locks so a concurrently renewed lease
  or active turn is never erroneously expired.
  """
  @spec expire_stale_for_room(String.t()) :: {:ok, [map()]} | {:error, term()}
  def expire_stale_for_room(workroom_id) do
    now = Clock.now()

    result =
      Repo.transaction(fn ->
        {_task, room} = Fence.lock_head!(workroom_id)

        candidate_run_ids =
          Repo.all(
            from(a in "approval_requests",
              join: r in "runs",
              on: r.id == a.run_id,
              left_join: l in "leases",
              on: l.run_id == r.id,
              where:
                a.workroom_id == type(^room.id, :binary_id) and
                  a.status == "pending" and
                  (r.state not in ^@active_states or is_nil(l.expires_at) or
                     not Lease.live_lease_where(l.expires_at, ^now) or
                     is_nil(r.active_turn_id) or r.active_turn_id != a.turn_id),
              distinct: true,
              order_by: [asc: r.id],
              select: r.id
            )
          )

        {events, _seq} =
          Enum.map_reduce(candidate_run_ids, room.room_seq, fn run_id_bin, seq ->
            run_id = UUID.string(run_id_bin)
            %{run: run, lease: lease, approvals: pending} = Fence.lock_prompts!(run_id, room.id, :pending)
            locked_now = Clock.now()

            run_stale? =
              run.state not in @active_states or
                not Lease.lease_live?(lease.expires_at, locked_now) or
                switch_fenced?(room.task_id)

            stale_rows =
              Enum.filter(pending, fn row ->
                run_stale? or is_nil(run.active_turn_id) or run.active_turn_id != row.turn_id
              end)

            expired = expire_locked_rows!(%{room | room_seq: seq}, run_id, stale_rows, locked_now)

            last_seq =
              case List.last(expired) do
                %{"seq" => s} -> s
                _ -> seq
              end

            {expired, last_seq}
          end)

        events = List.flatten(events)
        if events != [], do: StateVersion.bump!(room.id)
        events
      end)

    with {:ok, events} <- result do
      Notify.events(events)

      if events != [] do
        Notify.invalidate_previews(workroom_id, %{})
        Notify.room_state(workroom_id)
      end

      {:ok, events}
    end
  end

  @doc """
  Sweeps ALL workrooms containing stale pending approval prompts whose owning run
  lease has expired or whose turn/run is no longer active (P1-08).
  Safe to call from a supervised background process with zero connected Channels.
  """
  @spec expire_all_stale() :: {:ok, [map()]}
  def expire_all_stale do
    now = Clock.now()

    room_ids =
      from(a in "approval_requests",
        join: r in "runs",
        on: r.id == a.run_id,
        left_join: l in "leases",
        on: l.run_id == r.id,
        where:
          a.status == "pending" and
            (r.state not in ^@active_states or is_nil(l.expires_at) or not Lease.live_lease_where(l.expires_at, ^now) or
               is_nil(r.active_turn_id) or r.active_turn_id != a.turn_id),
        distinct: true,
        order_by: [asc: a.workroom_id],
        select: a.workroom_id
      )
      |> Repo.all()
      |> Enum.map(&UUID.string/1)

    events =
      Enum.flat_map(room_ids, fn room_id ->
        case expire_stale_for_room(room_id) do
          {:ok, room_events} -> room_events
          {:error, _reason} -> []
        end
      end)

    {:ok, events}
  end

  @doc false
  @spec expire_for_run!(map(), String.t()) :: [map()]
  def expire_for_run!(room, run_id) do
    rows = Fence.lock_pending_approvals!(room.id, run_id)
    expire_locked_rows!(room, run_id, rows, Clock.now())
  end

  defp expire_locked_rows!(room, run_id, rows, now) do
    {events, _seq} =
      Enum.map_reduce(rows, room.room_seq, fn row, seq ->
        Repo.update_all(
          from(a in "approval_requests", where: a.id == ^row.id),
          set: [status: "expired", resolved_at: now]
        )

        event =
          EventLog.append!(%{room | room_seq: seq}, %{
            kind: "approval_state",
            author_kind: "system",
            payload: %{
              "approval_request_id" => UUID.string(row.id),
              "status" => "expired",
              "run_id" => run_id,
              "turn_id" => row.turn_id
            }
          })

        {event, event["seq"]}
      end)

    events
  end

  defp fetch_approval_run_id!(workroom_id, approval_id) do
    uuid = UUID.cast!(approval_id)

    case Repo.one(
           from(a in "approval_requests",
             where: a.id == type(^uuid, :binary_id) and a.workroom_id == type(^workroom_id, :binary_id),
             select: a.run_id
           )
         ) do
      nil -> Repo.rollback(:approval_not_found)
      run_id -> UUID.string(run_id)
    end
  end

  defp require_pending!([]), do: Repo.rollback(:approval_not_found)

  defp require_pending!([%{status: "pending"} = approval]),
    do: %{approval | id: UUID.string(approval.id), run_id: UUID.string(approval.run_id)}

  defp require_pending!(_resolved), do: Repo.rollback(:approval_already_resolved)

  defp switch_fenced?(nil), do: false

  defp switch_fenced?(task_id) do
    case Repo.one(
           from(t in "tasks",
             where: t.id == type(^task_id, :binary_id),
             select: %{host_instance_id: t.host_instance_id, worktree_id: t.worktree_id}
           )
         ) do
      %{host_instance_id: host_id, worktree_id: wt_id} when not is_nil(host_id) and not is_nil(wt_id) ->
        Occupancy.switch_fenced?(UUID.string(host_id), UUID.string(wt_id))

      _unbound ->
        false
    end
  end
end
