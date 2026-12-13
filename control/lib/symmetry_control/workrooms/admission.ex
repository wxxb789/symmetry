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
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Support

  @lease_ttl_seconds 600
  @reconcile_page_size 500
  @unimplemented_profiles ~w(copilot)

  @spec admit_next(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def admit_next(workroom_id, credential, attrs \\ %{})

  def admit_next(workroom_id, %Credential{kind: :instance_token, instance_id: instance_id} = credential, attrs) do
    request_id = Support.attr(attrs, :request_id)
    target_profile = Support.attr(attrs, :target_agent_profile)
    raw_launch_id = Support.attr(attrs, :launch_id)
    raw_receipt_id = Support.attr(attrs, :receipt_id)

    launch_id =
      if is_binary(raw_launch_id) and String.trim(raw_launch_id) != "" do
        String.trim(raw_launch_id)
      else
        "launch-" <> Ecto.UUID.generate()
      end

    receipt_id =
      if is_binary(raw_receipt_id) and String.trim(raw_receipt_id) != "" do
        String.trim(raw_receipt_id)
      else
        "rcpt-" <> Ecto.UUID.generate()
      end

    result =
      Repo.transaction(fn ->
        # Canonical lock ordering: task -> room -> request -> worktree -> claim -> run (New P2).
        {task, room} = Support.lock_task_and_room!(workroom_id)
        Support.authorize_room_member!(room, credential)

        request = lock_next_runnable_request(room.id, request_id, target_profile)

        if is_nil(request) do
          Repo.rollback(:no_runnable_request)
        end

        # `copilot` is a declared HarnessKind without a daemon adapter; admission fails
        # closed here until Goal 0031 instead of minting a run no daemon can dispatch.
        if request.target_agent_profile in @unimplemented_profiles do
          Repo.rollback(:unimplemented)
        end

        writer_bound? = (request.access_mode == "writer" and task) && not is_nil(task.worktree_id)

        # Writer requests on a worktree-bound task lock the physical worktree row first
        # (serializing against snapshot relay & first claim insertion), then verify the
        # physical claim is free before atomically binding it to the newly admitted run (P1-01).
        locked_claim =
          if writer_bound? do
            if task.host_instance_id && task.host_instance_id != instance_id do
              Repo.rollback(:host_instance_mismatch)
            end

            lock_worktree_row!(instance_id, task.worktree_id)
            lock_free_claim!(instance_id, task.worktree_id)
          end

        local_worktree_id =
          if task && not is_nil(task.worktree_id) do
            Repo.one(
              from(w in "worktrees",
                where: w.id == type(^task.worktree_id, :binary_id),
                select: w.local_worktree_id
              )
            )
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
            _ -> "session-" <> run_id
          end

        # Build an authoritative seed cut and load the complete context up to seed_room_seq
        # with redaction/quarantine tombstones applied (P1-03, P1-04).
        # runs.observed_room_seq stays 0 until the daemon confirms seed receipt at start_turn!
        seed_room_seq = room.room_seq
        enriched_seed = enrich_seed_payload(room, request, seed_room_seq)
        canonical_seed_json = CanonicalJson.encode(enriched_seed)
        seed_sha256 = :sha256 |> :crypto.hash(canonical_seed_json) |> Base.encode16(case: :lower)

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
            subject_commit_oid:
              if(request.stage in ["implement", "simplify"],
                do: nil,
                else: request.seed_payload && request.seed_payload["subject_commit_oid"]
              ),
            bundle_revision_id: Support.dump_uuid(request.seed_payload && request.seed_payload["bundle_revision_id"]),
            seed_room_seq: seed_room_seq,
            seed_sha256: seed_sha256,
            seed_redaction_version: room.redaction_version,
            started_room_seq: seed_room_seq,
            observed_room_seq: 0,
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

        # P1-01: Atomically bind the physical worktree writer claim to this admitted run in
        # the same transaction so start_turn never rejects an admitted writer for lacking its
        # own claim, and no competing writer can race in between admit_next and start_turn.
        if writer_bound? do
          bind_writer_claim!(
            instance_id,
            task.worktree_id,
            locked_claim,
            run_id,
            claim_id,
            generation,
            seeded_session,
            launch_id,
            receipt_id,
            now
          )
        end

        %{
          "run_id" => run_id,
          "execution_request_id" => request.id,
          "workroom_id" => room.id,
          "task_id" => room.task_id,
          "worktree_id" => task && task.worktree_id,
          "local_worktree_id" => local_worktree_id,
          "target_agent_profile" => request.target_agent_profile,
          "access_mode" => request.access_mode,
          "kind" => request.kind,
          "stage" => request.stage,
          "generation" => generation,
          "claim_id" => claim_id,
          "runtime_epoch" => 0,
          "run_token" => raw_run_token,
          "lease_expires_at" => DateTime.to_iso8601(expires_at),
          "seed_room_seq" => seed_room_seq,
          "seed_sha256" => seed_sha256,
          "owner_session_id" => seeded_session,
          "launch_id" => launch_id,
          "receipt_id" => receipt_id,
          "redaction_version" => room.redaction_version,
          "observed_room_seq" => 0,
          "epoch_id" => request.epoch_id,
          "seed_payload" => enriched_seed,
          "canonical_seed_json" => canonical_seed_json
        }
      end)

    with {:ok, admitted} <- result do
      Query.broadcast_room_state(admitted["workroom_id"])
      {:ok, admitted}
    end
  end

  def admit_next(_workroom_id, _credential, _attrs), do: {:error, :unauthorized_credential_class}

  @doc false
  def canonical_seed_for_request(room, request, seed_room_seq) do
    enrich_seed_payload(room, request, seed_room_seq)
  end

  defp enrich_seed_payload(room, %{kind: "reconcile_draft", seed_payload: %{} = payload}, seed_room_seq) do
    from_seq = payload["from_seq"]
    held_seq = payload["held_event_seq"]
    effective_to_seq = max(payload["to_seq"] || 0, seed_room_seq)

    held_event =
      if is_integer(held_seq) and held_seq >= 1 do
        room.id
        |> EventLog.list(after_seq: held_seq - 1, to_seq: held_seq, limit: 1)
        |> Map.fetch!(:events)
        |> List.first()
      end

    # P1-04: Load the complete missed range up to the admitted cut (paginating across
    # >500 events instead of silently truncating while claiming seed_room_seq).
    missed_events =
      if is_integer(from_seq) and from_seq >= 1 and effective_to_seq >= from_seq do
        load_complete_event_range(room.id, from_seq, effective_to_seq)
      else
        []
      end

    payload
    |> Map.put("to_seq", effective_to_seq)
    |> Map.put("seed_room_seq", seed_room_seq)
    |> Map.put("redaction_version", room.redaction_version)
    |> Map.put("held_event", held_event)
    |> Map.put("missed_events", missed_events)
  end

  defp enrich_seed_payload(room, %{seed_payload: %{} = payload} = request, seed_room_seq) do
    events = load_seed_events(room.id, request.cause_event_seq, seed_room_seq)

    payload
    |> Map.put_new("seed_room_seq", seed_room_seq)
    |> Map.put("redaction_version", room.redaction_version)
    |> Map.put("seed_events", events)
  end

  defp enrich_seed_payload(room, request, seed_room_seq) do
    events = load_seed_events(room.id, request.cause_event_seq, seed_room_seq)

    %{
      "seed_room_seq" => seed_room_seq,
      "redaction_version" => room.redaction_version,
      "seed_events" => events
    }
  end

  defp load_seed_events(_room_id, _cause_seq, seed_room_seq) when not is_integer(seed_room_seq) or seed_room_seq < 1 do
    []
  end

  defp load_seed_events(room_id, cause_seq, seed_room_seq) do
    from_seq = if is_integer(cause_seq) and cause_seq >= 1, do: min(cause_seq, seed_room_seq), else: 1
    load_complete_event_range(room_id, from_seq, seed_room_seq)
  end

  defp load_complete_event_range(_room_id, from_seq, to_seq) when from_seq > to_seq, do: []

  defp load_complete_event_range(room_id, from_seq, to_seq) do
    do_load_range(room_id, from_seq - 1, to_seq, [])
  end

  defp do_load_range(_room_id, cursor, to_seq, acc) when cursor >= to_seq do
    acc |> Enum.reverse() |> List.flatten()
  end

  defp do_load_range(room_id, cursor, to_seq, acc) do
    batch =
      room_id
      |> EventLog.list(after_seq: cursor, to_seq: to_seq, limit: @reconcile_page_size)
      |> Map.fetch!(:events)

    case List.last(batch) do
      nil ->
        acc |> Enum.reverse() |> List.flatten()

      %{"seq" => last_seq} when last_seq >= to_seq ->
        [batch | acc] |> Enum.reverse() |> List.flatten()

      %{"seq" => last_seq} ->
        do_load_range(room_id, last_seq, to_seq, [batch | acc])
    end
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
          stage: e.stage,
          disposition: e.disposition,
          access_mode: e.access_mode,
          target_agent_profile: e.target_agent_profile,
          cause_event_seq: e.cause_event_seq,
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

  defp lock_worktree_row!(instance_id, worktree_id) do
    case Repo.one(
           from(w in "worktrees",
             where:
               w.id == type(^Support.uuid!(worktree_id), :binary_id) and
                 w.instance_id == type(^Support.uuid!(instance_id), :binary_id),
             select: w.id,
             lock: "FOR UPDATE"
           )
         ) do
      nil -> Repo.rollback(:worktree_not_found)
      id -> id
    end
  end

  defp lock_free_claim!(instance_id, worktree_id) do
    claim =
      Repo.one(
        from(c in "worktree_claims",
          where:
            c.instance_id == type(^instance_id, :binary_id) and
              c.worktree_id == type(^worktree_id, :binary_id),
          select: %{
            owner_run_id: c.owner_run_id,
            active_switch_id: c.active_switch_id,
            fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id,
            lock_version: c.lock_version
          },
          lock: "FOR UPDATE"
        )
      )

    cond_result =
      cond do
        is_nil(claim) -> nil
        # R3 New P1: Active reserved snapshot relay transfer on this source or target worktree
        # MUST block writer admission until transfer settles or expires!
        not is_nil(claim.active_switch_id) -> Repo.rollback(:switch_in_progress)
        not is_nil(claim.fenced_until_stop_of_run_id) -> Repo.rollback(:worktree_claimed)
        not is_nil(claim.owner_run_id) -> Repo.rollback(:worktree_claimed)
        true -> claim
      end

    tap(cond_result, fn _ ->
      if Support.relay_reserved?(instance_id, worktree_id), do: Repo.rollback(:worktree_claimed)
    end)
  end

  defp bind_writer_claim!(
         instance_id,
         worktree_id,
         existing_claim,
         run_id,
         claim_id,
         generation,
         seeded_session,
         launch_id,
         receipt_id,
         now
       ) do
    # P1-09: Always bind complete 6-field writer incarnation (claim_id, generation,
    # runtime_epoch, owner_session_id, launch_id, receipt_id) on admission — zero unbound launches!
    owner_fence = %{
      "claim_id" => claim_id,
      "generation" => generation,
      "runtime_epoch" => 0,
      "owner_session_id" => seeded_session,
      "launch_id" => launch_id,
      "receipt_id" => receipt_id
    }

    case existing_claim do
      nil ->
        Repo.insert_all("worktree_claims", [
          %{
            instance_id: Ecto.UUID.dump!(instance_id),
            worktree_id: Ecto.UUID.dump!(worktree_id),
            owner_run_id: Ecto.UUID.dump!(run_id),
            owner_fence: owner_fence,
            fenced_until_stop_of_run_id: nil,
            lock_version: 1,
            inserted_at: now,
            updated_at: now
          }
        ])

      claim ->
        Repo.update_all(
          from(c in "worktree_claims",
            where:
              c.instance_id == type(^instance_id, :binary_id) and
                c.worktree_id == type(^worktree_id, :binary_id) and
                c.lock_version == ^claim.lock_version
          ),
          set: [
            owner_run_id: Ecto.UUID.dump!(run_id),
            owner_fence: owner_fence,
            fenced_until_stop_of_run_id: nil,
            lock_version: claim.lock_version + 1,
            updated_at: now
          ]
        )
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
