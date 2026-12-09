defmodule SymmetryControl.Workrooms.Admission do
  @moduledoc """
  Production admission path for queued Workroom `execution_requests`.

  Admits the next runnable request for an instance, minting a fenced `runs` row and
  short-lived `leases` row (returning the `run_token`), carrying any switch or
  reconciliation `seed_payload` into the admitted run. For `:writer` requests on a
  task with a bound physical worktree, admission requires the worktree claim to be
  unowned (or owned by this same run) and free of any active switch or stop fence.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Support

  @lease_ttl_seconds 600

  @spec admit_next(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def admit_next(workroom_id, credential, attrs \\ %{})

  def admit_next(workroom_id, %Credential{kind: :instance_token, instance_id: instance_id} = credential, attrs) do
    request_id = Support.attr(attrs, :request_id)
    target_profile = Support.attr(attrs, :target_agent_profile)

    Repo.transaction(fn ->
      # Canonical lock ordering: task -> room -> request -> claim -> run (New P2).
      {task, room} = Support.lock_task_and_room!(workroom_id)
      Support.authorize_room_member!(room, credential)

      request = lock_next_runnable_request(room.id, request_id, target_profile)

      if is_nil(request) do
        Repo.rollback(:no_runnable_request)
      end

      # Writer requests on a worktree-bound task must verify the physical claim is not
      # held by another run, switch-fenced, or waiting on an unproven stop.
      if (request.access_mode == "writer" and task) && task.worktree_id do
        if task.host_instance_id && task.host_instance_id != instance_id do
          Repo.rollback(:host_instance_mismatch)
        end

        verify_claim_available!(instance_id, task.worktree_id)
      end

      existing_active =
        Repo.one(
          from(r in "runs",
            where:
              r.execution_request_id == type(^request.id, :binary_id) and
                r.state in ["claimed", "running", "stopping"],
            select: r.id
          )
        )

      if existing_active do
        Repo.rollback(:run_already_active)
      end

      generation = next_generation!(request)
      run_id = Ecto.UUID.generate()
      claim_id = Ecto.UUID.generate()
      raw_run_token = Token.random("sym_run_", 32)
      now = Support.now()
      expires_at = DateTime.shift(now, second: @lease_ttl_seconds)

      seeded_session =
        case request.seed_payload do
          %{"seeded_target_session_id" => session} when is_binary(session) and session != "" -> session
          _ -> nil
        end

      # Build an authoritative seed cut and, for reconcile_draft requests, load the
      # held draft and missed range with redaction/quarantine applied (P1-03, P1-04).
      seed_room_seq = room.room_seq
      enriched_seed = enrich_seed_payload(room, request, seed_room_seq)

      Repo.update_all(
        from(e in "execution_requests", where: e.id == type(^request.id, :binary_id)),
        set: [current_generation: generation, state: "running", updated_at: now]
      )

      Repo.insert_all("runs", [
        %{
          id: Ecto.UUID.dump!(run_id),
          execution_request_id: Ecto.UUID.dump!(request.id),
          instance_id: Ecto.UUID.dump!(instance_id),
          generation: generation,
          claim_id: Ecto.UUID.dump!(claim_id),
          access_mode: request.access_mode,
          epoch_id: request.epoch_id,
          harness_session_id: seeded_session,
          seed_room_seq: seed_room_seq,
          started_room_seq: seed_room_seq,
          observed_room_seq: seed_room_seq,
          state: "claimed"
        }
      ])

      Repo.insert_all("leases", [
        %{
          run_id: Ecto.UUID.dump!(run_id),
          claim_id: Ecto.UUID.dump!(claim_id),
          lease_token_sha256: Token.hash(raw_run_token),
          runtime_epoch: 0,
          expires_at: expires_at
        }
      ])

      %{
        "run_id" => run_id,
        "execution_request_id" => request.id,
        "workroom_id" => room.id,
        "task_id" => room.task_id,
        "worktree_id" => task && task.worktree_id,
        "target_agent_profile" => request.target_agent_profile,
        "access_mode" => request.access_mode,
        "kind" => request.kind,
        "generation" => generation,
        "claim_id" => claim_id,
        "runtime_epoch" => 0,
        "run_token" => raw_run_token,
        "lease_expires_at" => DateTime.to_iso8601(expires_at),
        "seed_room_seq" => seed_room_seq,
        "observed_room_seq" => seed_room_seq,
        "epoch_id" => request.epoch_id,
        "seed_payload" => enriched_seed
      }
    end)
  end

  def admit_next(_workroom_id, _credential, _attrs), do: {:error, :unauthorized_credential_class}

  defp enrich_seed_payload(room, %{kind: "reconcile_draft", seed_payload: %{} = payload}, seed_room_seq) do
    from_seq = payload["from_seq"]
    to_seq = payload["to_seq"]
    held_seq = payload["held_event_seq"]

    held_event =
      if is_integer(held_seq) and held_seq >= 1 do
        room.id
        |> EventLog.list(after_seq: held_seq - 1, to_seq: held_seq, limit: 1)
        |> Map.fetch!(:events)
        |> List.first()
      end

    missed_events =
      if is_integer(from_seq) and is_integer(to_seq) and from_seq >= 1 and to_seq >= from_seq do
        room.id
        |> EventLog.list(after_seq: from_seq - 1, to_seq: to_seq, limit: 500)
        |> Map.fetch!(:events)
      else
        []
      end

    payload
    |> Map.put("seed_room_seq", seed_room_seq)
    |> Map.put("redaction_version", room.redaction_version)
    |> Map.put("held_event", held_event)
    |> Map.put("missed_events", missed_events)
  end

  defp enrich_seed_payload(room, %{seed_payload: %{} = payload}, seed_room_seq) do
    payload
    |> Map.put_new("seed_room_seq", seed_room_seq)
    |> Map.put("redaction_version", room.redaction_version)
  end

  defp enrich_seed_payload(room, _request, seed_room_seq) do
    %{"seed_room_seq" => seed_room_seq, "redaction_version" => room.redaction_version}
  end

  defp lock_next_runnable_request(workroom_id, request_id, target_profile) do
    query =
      from(e in "execution_requests",
        where:
          e.workroom_id == type(^workroom_id, :binary_id) and
            e.disposition in ["wake", "stage"] and
            e.state == "pending",
        order_by: [asc: e.cause_event_seq, asc: e.inserted_at],
        limit: 1,
        select: %{
          id: e.id,
          workroom_id: e.workroom_id,
          task_id: e.task_id,
          kind: e.kind,
          disposition: e.disposition,
          access_mode: e.access_mode,
          target_agent_profile: e.target_agent_profile,
          epoch_id: e.epoch_id,
          current_generation: e.current_generation,
          max_physical_attempts: e.max_physical_attempts,
          seed_payload: e.seed_payload
        },
        lock: "FOR UPDATE"
      )

    query =
      if is_binary(request_id) do
        case Support.cast_uuid(request_id) do
          {:ok, uuid} -> where(query, [e], e.id == type(^uuid, :binary_id))
          :error -> where(query, [e], false)
        end
      else
        query
      end

    query =
      if is_binary(target_profile) and target_profile != "" do
        where(query, [e], e.target_agent_profile == ^target_profile)
      else
        query
      end

    case Repo.one(query) do
      nil ->
        nil

      req ->
        %{req | id: Support.uuid_string(req.id), workroom_id: Support.uuid_string(req.workroom_id)}
    end
  end

  defp verify_claim_available!(instance_id, worktree_id) do
    claim =
      Repo.one(
        from(c in "worktree_claims",
          where:
            c.instance_id == type(^instance_id, :binary_id) and
              c.worktree_id == type(^worktree_id, :binary_id),
          select: %{
            owner_run_id: c.owner_run_id,
            active_switch_id: c.active_switch_id,
            fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id
          },
          lock: "FOR UPDATE"
        )
      )

    cond do
      is_nil(claim) -> :ok
      not is_nil(claim.active_switch_id) -> Repo.rollback(:switch_in_progress)
      not is_nil(claim.fenced_until_stop_of_run_id) -> Repo.rollback(:worktree_claimed)
      not is_nil(claim.owner_run_id) -> Repo.rollback(:worktree_claimed)
      true -> :ok
    end
  end

  defp next_generation!(request) do
    prior_runs =
      Repo.aggregate(
        from(r in "runs", where: r.execution_request_id == type(^request.id, :binary_id)),
        :count
      )

    next_gen = if prior_runs == 0, do: request.current_generation, else: request.current_generation + 1

    if next_gen > request.max_physical_attempts do
      Repo.rollback(:physical_attempts_exhausted)
    end

    next_gen
  end
end
