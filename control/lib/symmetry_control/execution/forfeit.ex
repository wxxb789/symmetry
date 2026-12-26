defmodule SymmetryControl.Execution.Forfeit do
  @moduledoc """
  Authorized instance revocation/loss settlement and writer-occupancy forfeiture.

  A revocation or explicit loss declaration advances `instances.revoke_epoch` once and
  settles every remaining Run of that instance through one idempotent
  `(instance_id, revoke_epoch)` command. Unended Runs end as `forfeited`; their Requests
  settle to `held_for_human` without requeue; unstopped writer Runs receive one immutable
  administrative stop and release only their own claim. Real `run_stops` evidence and
  committed terminals are never overwritten, and a forfeiture is never physical stop
  evidence.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.StateVersion

  @active_request_states ["pending", "running", "applied"]

  @spec revoke_instance(String.t(), String.t()) :: :ok | {:error, atom()}
  def revoke_instance(instance_id, user_id) do
    with {:ok, epoch, newly_revoked?} <- revoke_instance_state(instance_id, user_id) do
      if newly_revoked?, do: Accounts.disconnect_instance_and_children(instance_id)

      case settle_instance(instance_id, epoch, user_id, false) do
        {:ok, _receipt} -> :ok
        {:error, reason} -> {:error, reason}
      end
    end
  end

  @spec forfeit_instance(String.t(), String.t(), keyword() | map()) ::
          {:ok, map()} | {:error, atom()}
  def forfeit_instance(instance_id, user_id, opts \\ []) do
    declared_lost? = declared_lost?(opts)

    with {:ok, epoch} <- forfeit_epoch(instance_id, user_id, declared_lost?) do
      settle_instance(instance_id, epoch, user_id, declared_lost?)
    end
  end

  @doc "Returns the committed authority, forfeiture ledger, administrative stops and residual readback."
  @spec readback(String.t()) :: {:ok, map()} | {:error, :not_found}
  def readback(instance_id) do
    with {:ok, instance_uuid} <- cast_uuid(instance_id),
         %{} = instance <-
           Repo.one(
             from(i in "instances",
               where: i.id == ^instance_uuid,
               select: %{
                 id: i.id,
                 owner_user_id: i.owner_user_id,
                 revoked_at: i.revoked_at,
                 revoke_epoch: i.revoke_epoch
               }
             )
           ) do
      forfeits =
        Repo.all(
          from(f in "instance_forfeits",
            where: f.instance_id == ^instance_uuid,
            order_by: [asc: f.revoke_epoch],
            select: %{
              revoke_epoch: f.revoke_epoch,
              authority_user_id: f.authority_user_id,
              declared_lost: f.declared_lost,
              forfeited_runs: f.forfeited_runs,
              administrative_stops: f.administrative_stops,
              preserved_terminals: f.preserved_terminals,
              recorded_at: f.recorded_at
            }
          )
        )

      administrative_stops =
        Repo.all(
          from(s in "run_admin_stops",
            where: s.instance_id == ^instance_uuid,
            order_by: [asc: s.run_id],
            select: %{
              run_id: s.run_id,
              revoke_epoch: s.revoke_epoch,
              worktree_id: s.worktree_id,
              recorded_at: s.recorded_at
            }
          )
        )

      live_run_ids =
        Repo.all(
          from(r in "runs",
            where: r.instance_id == ^instance_uuid and is_nil(r.terminal_transition_id),
            order_by: [asc: r.id],
            select: r.id
          )
        )

      occupied =
        Repo.all(
          from(c in "worktree_claims",
            where:
              c.instance_id == ^instance_uuid and
                (not is_nil(c.owner_run_id) or not is_nil(c.fenced_until_stop_of_run_id) or
                   not is_nil(c.active_switch_id)),
            order_by: [asc: c.worktree_id],
            select: %{
              worktree_id: c.worktree_id,
              owner_run_id: c.owner_run_id,
              fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id,
              active_switch_id: c.active_switch_id
            }
          )
        )

      {:ok,
       %{
         "instance_id" => UUID.string(instance.id),
         "owner_user_id" => UUID.string(instance.owner_user_id),
         "revoked" => not is_nil(instance.revoked_at),
         "revoked_at" => iso8601(instance.revoked_at),
         "revoke_epoch" => instance.revoke_epoch,
         "forfeits" => Enum.map(forfeits, &forfeit_view/1),
         "administrative_stops" => Enum.map(administrative_stops, &admin_stop_view/1),
         "live_run_ids" => Enum.map(live_run_ids, &UUID.string/1),
         "occupied_worktrees" => Enum.map(occupied, &occupied_view/1)
       }}
    else
      _ -> {:error, :not_found}
    end
  end

  defp declared_lost?(opts) when is_map(opts),
    do: Map.get(opts, :declared_lost, Map.get(opts, "declared_lost", false)) == true

  defp declared_lost?(opts) when is_list(opts), do: Keyword.get(opts, :declared_lost, false) == true
  defp declared_lost?(_opts), do: false

  defp forfeit_epoch(instance_id, user_id, true) do
    case revoke_instance_state(instance_id, user_id) do
      {:ok, epoch, newly_revoked?} ->
        if newly_revoked?, do: Accounts.disconnect_instance_and_children(instance_id)
        {:ok, epoch}

      error ->
        error
    end
  end

  defp forfeit_epoch(instance_id, user_id, false) do
    with {:ok, instance_uuid} <- cast_uuid(instance_id),
         {:ok, user_uuid} <- cast_uuid(user_id) do
      case Repo.one(
             from(i in "instances",
               where:
                 i.id == ^instance_uuid and
                   i.owner_user_id == ^user_uuid,
               select: %{revoked_at: i.revoked_at, revoke_epoch: i.revoke_epoch}
             )
           ) do
        nil -> {:error, :not_found}
        %{revoked_at: nil} -> {:error, :instance_not_revoked}
        %{revoke_epoch: epoch} -> {:ok, epoch}
      end
    else
      :error -> {:error, :not_found}
    end
  end

  defp revoke_instance_state(instance_id, user_id) do
    with {:ok, instance_uuid} <- cast_uuid(instance_id),
         {:ok, user_uuid} <- cast_uuid(user_id) do
      fn ->
        instance =
          Repo.one(
            from(i in "instances",
              where:
                i.id == ^instance_uuid and
                  i.owner_user_id == ^user_uuid,
              select: %{revoked_at: i.revoked_at, revoke_epoch: i.revoke_epoch},
              lock: "FOR UPDATE"
            )
          )

        cond do
          is_nil(instance) ->
            Repo.rollback(:not_found)

          is_nil(instance.revoked_at) ->
            now = Clock.now()
            epoch = (instance.revoke_epoch || 0) + 1

            {1, _rows} =
              Repo.update_all(
                from(i in "instances",
                  where: i.id == ^instance_uuid and is_nil(i.revoked_at)
                ),
                set: [
                  revoked_at: now,
                  revoke_epoch: epoch,
                  isolated_vcs_custody_verified: false,
                  isolated_vcs_provider: nil,
                  isolated_vcs_principal: nil,
                  isolated_vcs_credential_fingerprint: nil,
                  updated_at: now
                ]
              )

            {epoch, true}

          true ->
            {instance.revoke_epoch || 0, false}
        end
      end
      |> Repo.transaction()
      |> case do
        {:ok, {epoch, newly_revoked?}} -> {:ok, epoch, newly_revoked?}
        {:error, reason} -> {:error, reason}
      end
    else
      :error -> {:error, :not_found}
    end
  end

  @doc false
  @spec settle_instance(String.t(), non_neg_integer(), String.t(), boolean()) ::
          {:ok, map()} | {:error, atom()}
  def settle_instance(instance_id, revoke_epoch, authority_user_id, declared_lost?)
      when is_integer(revoke_epoch) and revoke_epoch >= 0 do
    with {:ok, instance_uuid} <- cast_uuid(instance_id),
         {:ok, authority_uuid} <- cast_uuid(authority_user_id) do
      result =
        Repo.transaction(fn ->
          settle_transaction(instance_uuid, revoke_epoch, authority_uuid, declared_lost?)
        end)

      case result do
        {:ok, {:replayed, receipt}} ->
          {:ok, receipt}

        {:ok, {:accepted, receipt, approval_events, room_ids}} ->
          Notify.events(approval_events)

          Enum.each(room_ids, fn room_id ->
            Notify.invalidate_previews(room_id, %{instance_id: UUID.string(instance_uuid)})
            Notify.room_state(room_id)
          end)

          {:ok, receipt}

        {:error, reason} ->
          {:error, reason}
      end
    else
      _ -> {:error, :not_found}
    end
  end

  def settle_instance(_instance_id, _revoke_epoch, _authority_user_id, _declared_lost?),
    do: {:error, :invalid_revoke_epoch}

  defp settle_transaction(instance_uuid, revoke_epoch, authority_uuid, declared_lost?) do
    now = Clock.now()

    {inserted, _rows} =
      Repo.insert_all(
        "instance_forfeits",
        [
          %{
            instance_id: instance_uuid,
            revoke_epoch: revoke_epoch,
            authority_user_id: authority_uuid,
            declared_lost: declared_lost?,
            forfeited_runs: 0,
            administrative_stops: 0,
            preserved_terminals: 0,
            recorded_at: now
          }
        ],
        on_conflict: :nothing,
        returning: [:revoke_epoch]
      )

    if inserted == 0 do
      verify_replay_instance!(
        Repo.one(
          from(i in "instances",
            where: i.id == ^instance_uuid,
            select: %{owner_user_id: i.owner_user_id, revoke_epoch: i.revoke_epoch},
            lock: "FOR SHARE"
          )
        ),
        authority_uuid,
        revoke_epoch
      )

      ledger =
        Repo.one!(
          from(f in "instance_forfeits",
            where: f.instance_id == ^instance_uuid and f.revoke_epoch == ^revoke_epoch,
            select: %{
              revoke_epoch: f.revoke_epoch,
              authority_user_id: f.authority_user_id,
              declared_lost: f.declared_lost,
              forfeited_runs: f.forfeited_runs,
              administrative_stops: f.administrative_stops,
              preserved_terminals: f.preserved_terminals,
              recorded_at: f.recorded_at
            }
          )
        )

      {:replayed, ledger_receipt(instance_uuid, ledger, "replayed")}
    else
      snapshot = snapshot_instance(instance_uuid)
      locks = lock_scope(instance_uuid, snapshot)
      verify_instance!(locks.instance, authority_uuid, revoke_epoch)

      state = %{
        instance_uuid: instance_uuid,
        revoke_epoch: revoke_epoch,
        now: now,
        rooms: locks.rooms,
        requests: locks.requests,
        leases: locks.leases,
        claims: locks.claims,
        switches_by_run: locks.switches_by_run,
        forfeited_runs: 0,
        preserved_terminals: 0,
        administrative_stops: 0,
        approval_events: [],
        changed_rooms: MapSet.new()
      }

      state = Enum.reduce(locks.runs, state, &settle_run/2)

      Enum.each(state.changed_rooms, &StateVersion.bump!/1)

      Repo.update_all(
        from(f in "instance_forfeits",
          where: f.instance_id == ^instance_uuid and f.revoke_epoch == ^revoke_epoch
        ),
        set: [
          forfeited_runs: state.forfeited_runs,
          administrative_stops: state.administrative_stops,
          preserved_terminals: state.preserved_terminals
        ]
      )

      receipt = %{
        "instance_id" => UUID.string(instance_uuid),
        "revoke_epoch" => revoke_epoch,
        "authority_user_id" => UUID.string(authority_uuid),
        "declared_lost" => declared_lost?,
        "forfeited_runs" => state.forfeited_runs,
        "administrative_stops" => state.administrative_stops,
        "preserved_terminals" => state.preserved_terminals,
        "recorded_at" => iso8601(now),
        "outcome" => "accepted"
      }

      {:accepted, receipt, state.approval_events, MapSet.to_list(state.changed_rooms)}
    end
  end

  defp snapshot_instance(instance_uuid) do
    runs =
      Repo.all(
        from(r in "runs",
          where: r.instance_id == ^instance_uuid,
          order_by: [asc: r.id],
          select: %{id: r.id, execution_request_id: r.execution_request_id}
        )
      )

    run_bins = Enum.map(runs, & &1.id)

    handoffs =
      if run_bins == [] do
        []
      else
        Repo.all(
          from(h in "agent_switch_handoffs",
            where: h.from_run_id in ^run_bins,
            order_by: [asc: h.switch_id],
            select: %{
              switch_id: h.switch_id,
              from_run_id: h.from_run_id,
              worktree_id: h.worktree_id,
              task_id: h.task_id
            }
          )
        )
      end

    switch_bins = Enum.map(handoffs, & &1.switch_id)

    requests =
      Repo.all(
        from(r in "runs",
          join: e in "execution_requests",
          on: e.id == r.execution_request_id,
          left_join: w in "workrooms",
          on: w.id == e.workroom_id,
          where: r.instance_id == ^instance_uuid,
          select: %{
            workroom_id: e.workroom_id,
            task_id: e.task_id,
            room_task_id: w.task_id
          }
        )
      )

    task_ids =
      (Enum.flat_map(requests, &[&1.task_id, &1.room_task_id]) ++ Enum.map(handoffs, & &1.task_id))
      |> Enum.reject(&is_nil/1)
      |> Enum.uniq()

    tasks =
      if task_ids == [] do
        []
      else
        Repo.all(
          from(t in "tasks",
            where: t.id in ^task_ids,
            select: %{id: t.id, worktree_id: t.worktree_id, host_instance_id: t.host_instance_id}
          )
        )
      end

    task_ids = Enum.map(task_ids, &UUID.string/1)

    claims =
      if run_bins == [] do
        []
      else
        condition =
          if switch_bins == [] do
            dynamic(
              [c],
              c.instance_id == ^instance_uuid and
                (c.owner_run_id in ^run_bins or c.fenced_until_stop_of_run_id in ^run_bins)
            )
          else
            dynamic(
              [c],
              c.instance_id == ^instance_uuid and
                (c.owner_run_id in ^run_bins or c.fenced_until_stop_of_run_id in ^run_bins or
                   c.active_switch_id in ^switch_bins)
            )
          end

        Repo.all(
          from(c in "worktree_claims",
            where: ^condition,
            select: %{worktree_id: c.worktree_id}
          )
        )
      end

    worktree_ids =
      (Enum.map(claims, & &1.worktree_id) ++
         Enum.map(handoffs, & &1.worktree_id) ++
         Enum.map(tasks, fn task ->
           if task.host_instance_id == instance_uuid, do: task.worktree_id
         end))
      |> Enum.reject(&is_nil/1)
      |> Enum.map(&UUID.string/1)
      |> Enum.uniq()

    request_room_ids = requests |> Enum.map(&UUID.string(&1.workroom_id)) |> Enum.reject(&is_nil/1)
    instance_id = UUID.string(instance_uuid)

    room_ids =
      worktree_ids
      |> Enum.flat_map(&Query.room_ids_for_worktree(instance_id, &1))
      |> then(&Enum.uniq(request_room_ids ++ &1))

    %{
      run_ids: Enum.map(runs, &UUID.string(&1.id)),
      task_ids: task_ids,
      room_ids: room_ids,
      worktree_ids: worktree_ids
    }
  end

  defp lock_scope(instance_uuid, snapshot) do
    lock_tasks(snapshot.task_ids)
    rooms = lock_rooms(snapshot.room_ids)
    lock_worktrees(snapshot.worktree_ids, instance_uuid)

    instance =
      Repo.one(
        from(i in "instances",
          where: i.id == ^instance_uuid,
          select: %{owner_user_id: i.owner_user_id, revoked_at: i.revoked_at, revoke_epoch: i.revoke_epoch},
          lock: "FOR SHARE"
        )
      )

    runs = lock_runs(snapshot.run_ids)
    handoffs = lock_handoffs(Enum.map(runs, & &1.id))
    switches_by_run = Enum.group_by(handoffs, &UUID.string(&1.from_run_id), &UUID.string(&1.switch_id))
    requests = lock_requests(Enum.map(runs, & &1.execution_request_id))
    leases = lock_leases(Enum.map(runs, & &1.id))
    claims = lock_claims(instance_uuid, Enum.map(runs, & &1.id), Enum.map(handoffs, & &1.switch_id))

    %{
      instance: instance,
      rooms: rooms,
      runs: runs,
      switches_by_run: switches_by_run,
      requests: requests,
      leases: leases,
      claims: claims
    }
  end

  defp lock_tasks([]), do: []

  defp lock_tasks(task_ids) do
    task_bins = task_ids |> Enum.map(&UUID.dump!/1) |> Enum.sort()

    Repo.all(
      from(t in "tasks",
        where: t.id in ^task_bins,
        order_by: [asc: t.id],
        select: t.id,
        lock: "FOR UPDATE"
      )
    )
  end

  defp lock_rooms([]), do: %{}

  defp lock_rooms(room_ids) do
    room_bins = room_ids |> Enum.map(&UUID.dump!/1) |> Enum.sort()

    from(w in "workrooms",
      where: w.id in ^room_bins,
      order_by: [asc: w.id],
      select: map(w, ^Query.room_columns()),
      lock: "FOR UPDATE"
    )
    |> Repo.all()
    |> Enum.map(&Query.normalize_room/1)
    |> Map.new(&{&1.id, &1})
  end

  defp lock_worktrees([], _instance_uuid), do: :ok

  defp lock_worktrees(worktree_ids, instance_uuid) do
    worktree_bins = worktree_ids |> Enum.map(&UUID.dump!/1) |> Enum.sort()

    Repo.all(
      from(w in "worktrees",
        where: w.id in ^worktree_bins and w.instance_id == ^instance_uuid,
        order_by: [asc: w.id],
        select: w.id,
        lock: "FOR UPDATE"
      )
    )

    :ok
  end

  defp lock_runs([]), do: []

  defp lock_runs(run_ids) do
    run_ids
    |> Enum.sort()
    |> Enum.map(&Fence.lock_run!/1)
  end

  defp lock_handoffs([]), do: []

  defp lock_handoffs(run_ids) do
    run_bins = run_ids |> Enum.map(&UUID.dump!/1) |> Enum.sort()

    Repo.all(
      from(h in "agent_switch_handoffs",
        where: h.from_run_id in ^run_bins,
        order_by: [asc: h.switch_id],
        select: %{
          switch_id: h.switch_id,
          from_run_id: h.from_run_id,
          worktree_id: h.worktree_id,
          task_id: h.task_id
        },
        lock: "FOR SHARE"
      )
    )
  end

  defp lock_requests([]), do: %{}

  defp lock_requests(request_ids) do
    request_ids
    |> Enum.uniq()
    |> Enum.sort()
    |> Enum.map(&Fence.lock_request!/1)
    |> Map.new(&{&1.id, &1})
  end

  defp lock_leases([]), do: %{}

  defp lock_leases(run_ids) do
    run_bins = run_ids |> Enum.map(&UUID.dump!/1) |> Enum.sort()

    from(l in "leases",
      where: l.run_id in ^run_bins,
      order_by: [asc: l.run_id],
      select: %{run_id: l.run_id, runtime_epoch: l.runtime_epoch},
      lock: "FOR UPDATE"
    )
    |> Repo.all()
    |> Map.new(&{UUID.string(&1.run_id), &1})
  end

  defp lock_claims(_instance_uuid, [], _switch_ids), do: []

  defp lock_claims(instance_uuid, run_ids, switch_ids) do
    run_bins = run_ids |> Enum.map(&UUID.dump!/1) |> Enum.sort()

    condition =
      if switch_ids == [] do
        dynamic(
          [c],
          c.instance_id == ^instance_uuid and
            (c.owner_run_id in ^run_bins or c.fenced_until_stop_of_run_id in ^run_bins)
        )
      else
        dynamic(
          [c],
          c.instance_id == ^instance_uuid and
            (c.owner_run_id in ^run_bins or c.fenced_until_stop_of_run_id in ^run_bins or
               c.active_switch_id in ^switch_ids)
        )
      end

    Repo.all(
      from(c in "worktree_claims",
        where: ^condition,
        order_by: [asc: c.worktree_id],
        select: %{
          instance_id: c.instance_id,
          worktree_id: c.worktree_id,
          owner_run_id: c.owner_run_id,
          owner_fence: c.owner_fence,
          active_switch_id: c.active_switch_id,
          fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id,
          lock_version: c.lock_version
        },
        lock: "FOR UPDATE"
      )
    )
  end

  defp verify_instance!(nil, _authority_uuid, _revoke_epoch), do: Repo.rollback(:not_found)

  defp verify_instance!(%{owner_user_id: owner}, authority_uuid, _revoke_epoch) when owner != authority_uuid,
    do: Repo.rollback(:not_found)

  defp verify_instance!(%{revoked_at: nil}, _authority_uuid, _revoke_epoch), do: Repo.rollback(:instance_not_revoked)

  defp verify_instance!(%{revoke_epoch: epoch}, _authority_uuid, revoke_epoch) when epoch != revoke_epoch,
    do: Repo.rollback(:stale_revoke_epoch)

  defp verify_instance!(_instance, _authority_uuid, _revoke_epoch), do: :ok

  defp verify_replay_instance!(nil, _authority_uuid, _revoke_epoch), do: Repo.rollback(:not_found)

  defp verify_replay_instance!(%{owner_user_id: owner}, authority_uuid, _revoke_epoch) when owner != authority_uuid,
    do: Repo.rollback(:not_found)

  defp verify_replay_instance!(%{revoke_epoch: epoch}, _authority_uuid, revoke_epoch) when epoch != revoke_epoch,
    do: Repo.rollback(:stale_revoke_epoch)

  defp verify_replay_instance!(_instance, _authority_uuid, _revoke_epoch), do: :ok

  defp settle_run(run, state) do
    request = Map.get(state.requests, run.execution_request_id)
    room = request && Map.get(state.rooms, request.workroom_id)

    state =
      if is_nil(run.terminal_transition_id) do
        state
        |> forfeit_terminal(run, room)
        |> Map.update!(:forfeited_runs, &(&1 + 1))
      else
        %{state | preserved_terminals: state.preserved_terminals + 1}
      end

    state = expire_approvals(run, room, state)
    state = settle_request(request, run, room, state)
    maybe_admin_stop(run, state, Map.get(state.switches_by_run, run.id, []))
  end

  defp forfeit_terminal(state, run, room) do
    transition_id = "forfeit-" <> run.id
    lease = Map.get(state.leases, run.id)

    body = %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "generation" => run.generation,
      "claim_id" => run.claim_id,
      "transition_id" => transition_id,
      "state" => "forfeited",
      "runtime_epoch" => (lease && lease.runtime_epoch) || 0
    }

    digest = CanonicalJson.sha256(body)
    run_bin = UUID.dump!(run.id)
    now = state.now

    {1, _rows} =
      Repo.update_all(
        from(r in "runs",
          where: r.id == ^run_bin and is_nil(r.terminal_transition_id)
        ),
        set: [
          state: "forfeited",
          terminal_transition_id: transition_id,
          terminal_body_sha256: digest,
          terminal_body: body,
          terminal_accepted_at: now,
          active_turn_id: nil,
          active_turn_steer_mode: nil,
          updated_at: now
        ]
      )

    %{state | changed_rooms: mark_room(state.changed_rooms, room)}
  end

  defp expire_approvals(_run, nil, state), do: state

  defp expire_approvals(run, room, state) do
    events = Approvals.expire_for_run!(room, run.id)

    if events == [] do
      state
    else
      last_seq = events |> List.last() |> Map.fetch!("seq")
      rooms = Map.put(state.rooms, room.id, %{room | room_seq: last_seq})

      %{
        state
        | rooms: rooms,
          approval_events: state.approval_events ++ events,
          changed_rooms: MapSet.put(state.changed_rooms, room.id)
      }
    end
  end

  defp settle_request(nil, _run, _room, state), do: state

  defp settle_request(request, run, room, state) do
    if request.state in @active_request_states and request.current_generation == run.generation do
      Admission.update_request!(request.id, state: "held_for_human")

      %{
        state
        | requests: Map.put(state.requests, request.id, %{request | state: "held_for_human"}),
          changed_rooms: mark_room(state.changed_rooms, room)
      }
    else
      state
    end
  end

  defp maybe_admin_stop(run, state, switch_ids) do
    claims = claims_for_run(state.claims, run.id, switch_ids)
    state = clear_claims(claims, run, state, switch_ids)

    cond do
      run.access_mode != "writer" ->
        state

      real_stop?(run.id) ->
        state

      admin_stop_exists?(run.id) ->
        state

      true ->
        worktree_id = admin_stop_worktree(claims, run, state)
        run_bin = UUID.dump!(run.id)

        {inserted, _rows} =
          Repo.insert_all(
            "run_admin_stops",
            [
              %{
                run_id: run_bin,
                instance_id: state.instance_uuid,
                revoke_epoch: state.revoke_epoch,
                worktree_id: UUID.dump_or_nil(worktree_id),
                recorded_at: state.now
              }
            ],
            on_conflict: :nothing
          )

        %{state | administrative_stops: state.administrative_stops + inserted}
    end
  end

  defp claims_for_run(claims, run_id, switch_ids) do
    Enum.filter(claims, fn claim ->
      UUID.string(claim.owner_run_id) == run_id or
        UUID.string(claim.fenced_until_stop_of_run_id) == run_id or
        UUID.string(claim.active_switch_id) in switch_ids
    end)
  end

  defp clear_claims([], _run, state, _switch_ids), do: state

  defp clear_claims(claims, run, state, switch_ids) do
    now = state.now

    Enum.reduce(claims, state, fn claim, acc ->
      claim_bin = claim.worktree_id

      owner_matches? = UUID.string(claim.owner_run_id) == run.id
      fenced_matches? = UUID.string(claim.fenced_until_stop_of_run_id) == run.id
      switch_matches? = UUID.string(claim.active_switch_id) in switch_ids

      if owner_matches? or fenced_matches? or switch_matches? do
        set =
          []
          |> maybe_clear(:owner_run_id, owner_matches?, nil)
          |> maybe_clear(:owner_fence, owner_matches?, nil)
          |> maybe_clear(:fenced_until_stop_of_run_id, fenced_matches?, nil)
          |> maybe_clear(:active_switch_id, switch_matches?, nil)
          |> Keyword.merge(lock_version: claim.lock_version + 1, updated_at: now)

        {updated, _rows} =
          Repo.update_all(
            from(c in "worktree_claims",
              where:
                c.instance_id == ^state.instance_uuid and
                  c.worktree_id == ^claim_bin and c.lock_version == ^claim.lock_version
            ),
            set: set
          )

        if updated != 1, do: Repo.rollback(:ownership_lost)

        extra_rooms = Query.room_ids_for_worktree(UUID.string(state.instance_uuid), UUID.string(claim.worktree_id))

        updated_claim = %{
          claim
          | owner_run_id: if(owner_matches?, do: nil, else: claim.owner_run_id),
            owner_fence: if(owner_matches?, do: nil, else: claim.owner_fence),
            fenced_until_stop_of_run_id: if(fenced_matches?, do: nil, else: claim.fenced_until_stop_of_run_id),
            active_switch_id: if(switch_matches?, do: nil, else: claim.active_switch_id),
            lock_version: claim.lock_version + 1
        }

        %{
          acc
          | claims:
              Enum.map(acc.claims, fn row -> if row.worktree_id == claim.worktree_id, do: updated_claim, else: row end),
            changed_rooms: Enum.reduce(extra_rooms, acc.changed_rooms, &MapSet.put(&2, &1))
        }
      else
        acc
      end
    end)
  end

  defp maybe_clear(set, key, true, value), do: Keyword.put(set, key, value)
  defp maybe_clear(set, _key, false, _value), do: set

  defp admin_stop_worktree([claim | _], _run, _state), do: UUID.string(claim.worktree_id)

  defp admin_stop_worktree([], run, state) do
    case task_worktree(run.execution_request_id, state.instance_uuid) do
      nil -> nil
      worktree_id -> UUID.string(worktree_id)
    end
  end

  defp task_worktree(execution_request_id, instance_uuid) do
    Repo.one(
      from(e in "execution_requests",
        left_join: w in "workrooms",
        on: w.id == e.workroom_id,
        left_join: t in "tasks",
        on: t.id == coalesce(e.task_id, w.task_id),
        where:
          e.id == ^UUID.dump!(execution_request_id) and
            t.host_instance_id == ^instance_uuid,
        select: t.worktree_id
      )
    )
  end

  defp real_stop?(run_id) do
    run_bin = UUID.dump!(run_id)

    Repo.exists?(from(s in "run_stops", where: s.run_id == ^run_bin)) or
      Repo.exists?(from(s in "run_stops_legacy", where: s.run_id == ^run_bin))
  end

  defp admin_stop_exists?(run_id) do
    run_bin = UUID.dump!(run_id)
    Repo.exists?(from(s in "run_admin_stops", where: s.run_id == ^run_bin))
  end

  defp mark_room(changed, nil), do: changed
  defp mark_room(changed, room), do: MapSet.put(changed, room.id)

  defp ledger_receipt(instance_uuid, ledger, outcome) do
    %{
      "instance_id" => UUID.string(instance_uuid),
      "revoke_epoch" => ledger.revoke_epoch,
      "authority_user_id" => UUID.string(ledger.authority_user_id),
      "declared_lost" => ledger.declared_lost,
      "forfeited_runs" => ledger.forfeited_runs,
      "administrative_stops" => ledger.administrative_stops,
      "preserved_terminals" => ledger.preserved_terminals,
      "recorded_at" => iso8601(ledger.recorded_at),
      "outcome" => outcome
    }
  end

  defp forfeit_view(row) do
    %{
      "revoke_epoch" => row.revoke_epoch,
      "authority_user_id" => UUID.string(row.authority_user_id),
      "declared_lost" => row.declared_lost,
      "forfeited_runs" => row.forfeited_runs,
      "administrative_stops" => row.administrative_stops,
      "preserved_terminals" => row.preserved_terminals,
      "recorded_at" => iso8601(row.recorded_at)
    }
  end

  defp admin_stop_view(row) do
    %{
      "run_id" => UUID.string(row.run_id),
      "revoke_epoch" => row.revoke_epoch,
      "worktree_id" => UUID.string(row.worktree_id),
      "recorded_at" => iso8601(row.recorded_at)
    }
  end

  defp occupied_view(row) do
    %{
      "worktree_id" => UUID.string(row.worktree_id),
      "owner_run_id" => UUID.string(row.owner_run_id),
      "fenced_until_stop_of_run_id" => UUID.string(row.fenced_until_stop_of_run_id),
      "active_switch_id" => UUID.string(row.active_switch_id)
    }
  end

  defp iso8601(nil), do: nil
  defp iso8601(%DateTime{} = value), do: DateTime.to_iso8601(value)

  defp cast_uuid(value) do
    case UUID.cast(value) do
      {:ok, uuid} -> {:ok, Ecto.UUID.dump!(uuid)}
      :error -> :error
    end
  end
end
