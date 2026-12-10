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
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Commands
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Support

  @active_states ["claimed", "running", "stopping"]

  @spec request(String.t(), String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def request(workroom_id, run_id, credential, attrs) do
    turn_id = Support.attr(attrs, :turn_id)
    requested_approval_id = Support.attr(attrs, :approval_id)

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
        # Canonical lock ordering: task -> room -> run -> request -> lease -> approval (New P2).
        {_task, room} = Support.lock_task_and_room!(workroom_id)
        run = Support.lock_run!(run_id)
        request = Support.lock_request_of_run!(run)
        lease = Support.lock_run_lease!(run)

        Support.authorize_run_owner!(run, credential)
        if request.workroom_id != room.id, do: Repo.rollback(:workroom_mismatch)

        # P1-08: Look up by exact client-supplied `approval_id` across ALL states
        # (`pending`, `approved`, `rejected`, `expired`) AFTER credential & ownership checks
        # and BEFORE creation-only checks (expired lease, inactive/settled turn, switch fence)
        # so a committed prompt that expired on switch/settlement still replays cleanly!
        existing_by_id =
          if is_binary(client_approval_id) do
            Repo.one(
              from(a in "approval_requests",
                where: a.id == type(^client_approval_id, :binary_id),
                select: %{
                  id: a.id,
                  workroom_id: a.workroom_id,
                  run_id: a.run_id,
                  turn_id: a.turn_id,
                  status: a.status,
                  payload: a.payload
                },
                lock: "FOR UPDATE"
              )
            )
          end

        requested_payload = Support.attr(attrs, :payload, %{}) || %{}

        case existing_by_id do
          %{} = row ->
            stored_payload = row.payload || %{}

            if Support.uuid_string(row.workroom_id) != room.id or
                 Support.uuid_string(row.run_id) != run.id or
                 row.turn_id != turn_id or
                 CanonicalJson.sha256(stored_payload) != CanonicalJson.sha256(requested_payload) do
              Repo.rollback(:idempotency_conflict)
            end

            decision = if row.status in ["approved", "rejected"], do: row.status

            %{
              replayed: true,
              approval_id: Support.uuid_string(row.id),
              event: nil,
              state: row.status,
              status: row.status,
              decision: decision
            }

          nil ->
            # Creation-only checks run strictly after exact-ID replay lookup fails!
            Support.authorize_fence!(run, request, lease, attrs)
            if run.state not in @active_states, do: Repo.rollback(:run_not_active)
            if run.active_turn_id != turn_id, do: Repo.rollback(:turn_not_active)

            # Reject prompt creation once a switch or stop-fence has been initiated for the task worktree.
            if switch_fenced?(room.task_id) do
              Repo.rollback(:switch_in_progress)
            end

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
                existing_id = Support.uuid_string(id)

                if (not is_nil(client_approval_id) and client_approval_id != existing_id) or
                     CanonicalJson.sha256(stored_payload || %{}) != CanonicalJson.sha256(requested_payload) do
                  Repo.rollback(:idempotency_conflict)
                end

                %{
                  replayed: true,
                  approval_id: existing_id,
                  event: nil,
                  state: status,
                  status: status,
                  decision: nil
                }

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

                %{
                  replayed: false,
                  approval_id: approval_id,
                  event: event,
                  state: "pending",
                  status: "pending",
                  decision: nil
                }
            end
        end
      end)

    with {:ok, receipt} <- result do
      if receipt.event, do: EventLog.broadcast(receipt.event)
      {:ok, receipt}
    end
  end

  # P2-06: Include bounded tool preview metadata in live pending approval_state events
  # so browsers see the exact prompt before deciding without waiting for an HTTP refresh.
  # Normalize both daemon's real `tool` key and explicit `tool_name` key.
  defp approval_pending_event_payload(approval_id, run_id, turn_id, requested_payload) do
    base = %{
      "approval_request_id" => approval_id,
      "status" => "pending",
      "run_id" => run_id,
      "turn_id" => turn_id
    }

    tool_name = non_empty_string(requested_payload["tool_name"]) || non_empty_string(requested_payload["tool"])

    base
    |> maybe_put_preview("tool_name", tool_name, 128)
    |> maybe_put_preview("tool", non_empty_string(requested_payload["tool"]), 128)
    |> maybe_put_preview("command", requested_payload["command"], 512)
    |> maybe_put_preview("summary", requested_payload["summary"], 512)
  end

  defp non_empty_string(val) when is_binary(val) and val != "", do: val
  defp non_empty_string(_), do: nil

  defp maybe_put_preview(map, key, val, max_bytes) when is_binary(val) and val != "" do
    Map.put(map, key, Support.truncate_utf8_bytes(val, max_bytes))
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
        req_digest =
          CanonicalJson.sha256(%{
            "workroom_id" => workroom_id,
            "approval_id" => approval_id,
            "decision" => decision
          })

        result =
          Repo.transaction(fn ->
            # Canonical lock ordering: task -> room -> run -> lease -> approval (New P2).
            {task, room} = Support.lock_task_and_room!(workroom_id)
            Support.authorize_room_member!(room, credential)
            Support.authorize_driver!(task, credential)

            case Support.lookup_mutation_receipt(
                   room.id,
                   credential.user_id,
                   "approve_tool",
                   client_command_id,
                   req_digest
                 ) do
              :conflict ->
                Repo.rollback(:idempotency_conflict)

              {:replay, stored} ->
                %{
                  expired: false,
                  replayed: true,
                  approval_id: stored["approval_id"],
                  status: stored["status"],
                  event: nil,
                  command: nil,
                  room_id: room.id
                }

              :none ->
                # Peek approval's run_id without locking approval first, then lock run -> lease -> approval (New P2).
                approval_run_id = fetch_approval_run_id!(room.id, approval_id)
                run = Support.lock_run!(approval_run_id)
                lease = Support.lock_run_lease!(run)
                approval = lock_pending!(room.id, approval_id)

                if run.state not in @active_states or run.active_turn_id != approval.turn_id or
                     is_nil(lease) or DateTime.after?(Support.now(), lease.expires_at) or
                     switch_fenced?(room.task_id) do
                  expire_events = expire_for_run!(room, run.id)
                  %{expired: true, approval_id: approval.id, status: "expired", events: expire_events, room_id: room.id}
                else
                  Repo.update_all(
                    from(a in "approval_requests", where: a.id == type(^approval.id, :binary_id)),
                    set: [
                      status: decision,
                      resolved_at: Support.now(),
                      resolved_by_user_id: Ecto.UUID.dump!(credential.user_id)
                    ]
                  )

                  command =
                    Support.insert_command!(run.id, "approve_tool",
                      target_turn_id: approval.turn_id,
                      payload: %{
                        "approval_request_id" => approval.id,
                        "decision" => decision,
                        "run_id" => run.id,
                        "turn_id" => approval.turn_id,
                        "resolved_by_user_id" => credential.user_id
                      }
                    )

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

                  Support.store_mutation_receipt!(
                    room.id,
                    credential.user_id,
                    "approve_tool",
                    client_command_id,
                    req_digest,
                    %{"approval_id" => approval.id, "status" => decision, "event_seq" => event["seq"]}
                  )

                  %{
                    expired: false,
                    replayed: false,
                    approval_id: approval.id,
                    status: decision,
                    event: event,
                    command: command,
                    room_id: room.id
                  }
                end
            end
          end)

        with {:ok, receipt} <- result do
          if receipt.expired do
            Enum.each(receipt.events, &EventLog.broadcast/1)
            {:error, :approval_expired}
          else
            if receipt.event, do: EventLog.broadcast(receipt.event)
            if receipt.command, do: Commands.broadcast(receipt.room_id, receipt.command)
            {:ok, Map.drop(receipt, [:expired, :room_id])}
          end
        end
    end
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
    now = Support.now()

    result =
      Repo.transaction(fn ->
        {_task, room} = Support.lock_task_and_room!(workroom_id)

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
                  (r.state not in ^@active_states or is_nil(l.expires_at) or l.expires_at < ^now or
                     is_nil(r.active_turn_id) or r.active_turn_id != a.turn_id),
              distinct: true,
              order_by: [asc: r.id],
              select: r.id
            )
          )

        {events, _seq} =
          Enum.map_reduce(candidate_run_ids, room.room_seq, fn run_id_bin, seq ->
            run_id = Support.uuid_string(run_id_bin)
            # Canonical lock ordering: task -> room -> run -> lease -> approvals (P1-08, New P2).
            run = Support.lock_run!(run_id)
            lease = Support.lock_run_lease!(run)
            locked_now = Support.now()

            pending =
              Repo.all(
                from(a in "approval_requests",
                  where:
                    a.workroom_id == type(^room.id, :binary_id) and
                      a.run_id == type(^Support.uuid!(run_id), :binary_id) and
                      a.status == "pending",
                  order_by: [asc: a.id],
                  select: %{id: a.id, turn_id: a.turn_id},
                  lock: "FOR UPDATE"
                )
              )

            run_stale? =
              run.state not in @active_states or is_nil(lease) or
                DateTime.after?(locked_now, lease.expires_at) or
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

        List.flatten(events)
      end)

    with {:ok, events} <- result do
      Enum.each(events, &EventLog.broadcast/1)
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
    now = Support.now()

    room_ids =
      from(a in "approval_requests",
        join: r in "runs",
        on: r.id == a.run_id,
        left_join: l in "leases",
        on: l.run_id == r.id,
        where:
          a.status == "pending" and
            (r.state not in ^@active_states or is_nil(l.expires_at) or l.expires_at < ^now or
               is_nil(r.active_turn_id) or r.active_turn_id != a.turn_id),
        distinct: true,
        order_by: [asc: a.workroom_id],
        select: a.workroom_id
      )
      |> Repo.all()
      |> Enum.map(&Support.uuid_string/1)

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
    rows =
      Repo.all(
        from(a in "approval_requests",
          where:
            a.workroom_id == type(^room.id, :binary_id) and a.run_id == type(^Support.uuid!(run_id), :binary_id) and
              a.status == "pending",
          order_by: [asc: a.id],
          select: %{id: a.id, turn_id: a.turn_id},
          lock: "FOR UPDATE"
        )
      )

    expire_locked_rows!(room, run_id, rows, Support.now())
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
              "approval_request_id" => Support.uuid_string(row.id),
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
    uuid = Support.uuid!(approval_id)

    case Repo.one(
           from(a in "approval_requests",
             where: a.id == type(^uuid, :binary_id) and a.workroom_id == type(^workroom_id, :binary_id),
             select: a.run_id
           )
         ) do
      nil -> Repo.rollback(:approval_not_found)
      run_id -> Support.uuid_string(run_id)
    end
  end

  defp lock_pending!(workroom_id, approval_id) do
    uuid = Support.uuid!(approval_id)

    case Repo.one(
           from(a in "approval_requests",
             where: a.id == type(^uuid, :binary_id) and a.workroom_id == type(^workroom_id, :binary_id),
             select: %{id: a.id, run_id: a.run_id, turn_id: a.turn_id, status: a.status},
             lock: "FOR UPDATE"
           )
         ) do
      nil ->
        Repo.rollback(:approval_not_found)

      %{status: "pending"} = approval ->
        %{
          id: Support.uuid_string(approval.id),
          run_id: Support.uuid_string(approval.run_id),
          turn_id: approval.turn_id,
          status: approval.status
        }

      _resolved ->
        Repo.rollback(:approval_already_resolved)
    end
  end

  defp switch_fenced?(nil), do: false

  defp switch_fenced?(task_id) do
    case Repo.one(
           from(t in "tasks",
             where: t.id == type(^task_id, :binary_id),
             select: %{host_instance_id: t.host_instance_id, worktree_id: t.worktree_id}
           )
         ) do
      %{host_instance_id: host_id, worktree_id: wt_id} when not is_nil(host_id) and not is_nil(wt_id) ->
        Repo.exists?(
          from(c in "worktree_claims",
            where:
              c.instance_id == ^host_id and c.worktree_id == ^wt_id and
                (not is_nil(c.active_switch_id) or not is_nil(c.fenced_until_stop_of_run_id))
          )
        )

      _unbound ->
        false
    end
  end
end
