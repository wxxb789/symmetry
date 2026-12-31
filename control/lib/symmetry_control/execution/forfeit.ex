defmodule SymmetryControl.Execution.Forfeit do
  @moduledoc """
  Authorized instance revocation/loss settlement and writer-occupancy forfeiture.

  A revocation or explicit loss declaration advances `instances.revoke_epoch` once and
  settles every remaining Run of that instance through one idempotent
  `(instance_id, revoke_epoch)` command. Unended Runs end as `forfeited` through
  `SymmetryControl.Execution.RunEnd` without requeue; their occupancy is settled by the
  `:admin_stop` cause of `SymmetryControl.Worktrees.Occupancy`. Real Stop Proofs and
  committed terminals are never overwritten, and a forfeiture is never physical stop
  evidence.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Execution.ForfeitLedger
  alias SymmetryControl.Execution.RunEnd
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.StateVersion
  alias SymmetryControl.Worktrees.Occupancy

  @spec revoke_instance(String.t(), String.t()) :: :ok | {:error, atom()}
  def revoke_instance(instance_id, user_id) do
    with {:ok, epoch, newly_revoked?} <- revoke_instance_state(instance_id, user_id, false) do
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
              recorded_at: f.recorded_at,
              settled_at: f.settled_at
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

      {:ok,
       %{
         "instance_id" => UUID.string(instance.id),
         "owner_user_id" => UUID.string(instance.owner_user_id),
         "revoked" => not is_nil(instance.revoked_at),
         "revoked_at" => iso8601(instance.revoked_at),
         "revoke_epoch" => instance.revoke_epoch,
         "forfeits" => Enum.map(forfeits, &forfeit_view/1),
         "administrative_stops" => Enum.map(Occupancy.admin_stops(UUID.string(instance_uuid)), &admin_stop_view/1),
         "live_run_ids" => Enum.map(live_run_ids, &UUID.string/1),
         "occupied_worktrees" => Enum.map(Occupancy.held_claims(UUID.string(instance_uuid)), &occupied_view/1)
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
    case revoke_instance_state(instance_id, user_id, true) do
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

  defp revoke_instance_state(instance_id, user_id, declared_lost?) do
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

            ForfeitLedger.record_pending!(instance_uuid, epoch, user_uuid, declared_lost?, now)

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
    ledger = ForfeitLedger.ensure_and_lock!(instance_uuid, revoke_epoch, authority_uuid, declared_lost?, now)

    if is_nil(ledger.settled_at) do
      snapshot = snapshot_instance(instance_uuid)
      locks = Fence.lock_instance_scope!(instance_uuid, snapshot)
      verify_instance!(locks.instance, authority_uuid, revoke_epoch)

      state = %{
        instance_uuid: instance_uuid,
        revoke_epoch: revoke_epoch,
        now: now,
        rooms: locks.rooms,
        requests: locks.requests,
        switches_by_run: Enum.group_by(locks.handoffs, &UUID.string(&1.from_run_id), &UUID.string(&1.switch_id)),
        forfeited_runs: 0,
        preserved_terminals: 0,
        administrative_stops: 0,
        approval_events: [],
        changed_rooms: MapSet.new()
      }

      state = Enum.reduce(locks.runs, state, &settle_run/2)

      Enum.each(state.changed_rooms, &StateVersion.bump!/1)
      ForfeitLedger.mark_settled!(instance_uuid, revoke_epoch, state, now)

      receipt = %{
        "instance_id" => UUID.string(instance_uuid),
        "revoke_epoch" => revoke_epoch,
        "authority_user_id" => UUID.string(authority_uuid),
        "declared_lost" => ledger.declared_lost,
        "forfeited_runs" => state.forfeited_runs,
        "administrative_stops" => state.administrative_stops,
        "preserved_terminals" => state.preserved_terminals,
        "recorded_at" => iso8601(ledger.recorded_at),
        "outcome" => "accepted"
      }

      {:accepted, receipt, state.approval_events, MapSet.to_list(state.changed_rooms)}
    else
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

      {:replayed, ledger_receipt(instance_uuid, ledger, "replayed")}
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

    run_ids = Enum.map(runs, &UUID.string(&1.id))
    switch_ids = Enum.map(handoffs, &UUID.string(&1.switch_id))

    claims =
      instance_uuid
      |> UUID.string()
      |> Occupancy.held_claims()
      |> Enum.filter(fn claim ->
        claim.owner_run_id in run_ids or claim.fenced_until_stop_of_run_id in run_ids or
          claim.active_switch_id in switch_ids
      end)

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
      run_ids: run_ids,
      task_ids: task_ids,
      room_ids: room_ids,
      worktree_ids: worktree_ids
    }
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
    request = Map.fetch!(state.requests, run.execution_request_id)
    room = Map.fetch!(state.rooms, request.workroom_id)
    ended = RunEnd.end!(%Fence{run: run, request: request, room: room}, :forfeit)
    count = if ended.ended?, do: :forfeited_runs, else: :preserved_terminals

    state = %{
      state
      | rooms: Map.put(state.rooms, ended.room.id, ended.room),
        requests: Map.put(state.requests, ended.request.id, ended.request),
        approval_events: state.approval_events ++ ended.approval_events,
        changed_rooms: Enum.reduce(ended.rooms, state.changed_rooms, &MapSet.put(&2, &1))
    }

    state = Map.update!(state, count, &(&1 + 1))
    release_occupancy(run, state)
  end

  defp release_occupancy(run, state) do
    settled =
      Occupancy.release!(
        {:admin_stop,
         %{
           instance_id: UUID.string(state.instance_uuid),
           revoke_epoch: state.revoke_epoch,
           run: run,
           switch_ids: Map.get(state.switches_by_run, run.id, []),
           recorded_at: state.now
         }}
      )

    %{
      state
      | administrative_stops: state.administrative_stops + settled.recorded,
        changed_rooms: Enum.into(settled.rooms, state.changed_rooms)
    }
  end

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
      "recorded_at" => iso8601(row.recorded_at),
      "settled_at" => iso8601(row.settled_at)
    }
  end

  defp admin_stop_view(row) do
    %{
      "run_id" => row.run_id,
      "revoke_epoch" => row.revoke_epoch,
      "worktree_id" => row.worktree_id,
      "recorded_at" => iso8601(row.recorded_at)
    }
  end

  defp occupied_view(claim) do
    %{
      "worktree_id" => claim.worktree_id,
      "owner_run_id" => claim.owner_run_id,
      "fenced_until_stop_of_run_id" => claim.fenced_until_stop_of_run_id,
      "active_switch_id" => claim.active_switch_id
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
