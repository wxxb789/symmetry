defmodule SymmetryControl.Workrooms.Admission do
  @moduledoc """
  Production admission path for queued Workroom `execution_requests`.

  Admits the next runnable request for an instance, minting a fenced `runs` row and
  short-lived `leases` row (returning the `run_token`), carrying any switch or
  reconciliation `seed_payload` into the admitted run. For `:writer` requests on a
  task with a bound physical worktree, admission requires the worktree claim to be
  unowned (or owned by this same run) and free of any active switch or stop fence.
  Every writer admission on an unbound Task fails closed with `binding_required`
  before any run, lease, or claim exists (D2/D7).
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Cutover
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.Tasks
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.RoomAccess
  alias SymmetryControl.Workrooms.StateVersion
  alias SymmetryControl.Worktrees.RunStops
  alias SymmetryControl.Worktrees.WriterLock

  @reconcile_page_size 500

  @spec admit_next(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def admit_next(workroom_id, credential, attrs \\ %{})

  def admit_next(workroom_id, %Credential{kind: :instance_token, instance_id: instance_id} = credential, attrs) do
    claim_id = Params.get(attrs, :claim_id)
    request_id = Params.get(attrs, :request_id)
    target_profile = Params.get(attrs, :target_agent_profile)
    local_worktree_id = Params.get(attrs, :local_worktree_id)

    with {:ok, canonical_claim_id} <- UUID.cast(claim_id),
         {:ok, canonical_workroom_id} <- UUID.cast(workroom_id),
         request_digest <-
           admit_request_digest(
             canonical_claim_id,
             canonical_workroom_id,
             instance_id,
             request_id,
             target_profile,
             local_worktree_id
           ) do
      result =
        Repo.transaction(fn ->
          Cutover.verify_not_draining!()
          Repo.query!("SELECT pg_advisory_xact_lock(hashtext($1))", [canonical_claim_id])

          case lock_run_by_claim_id(canonical_claim_id) do
            nil ->
              fresh_admit_next(
                workroom_id,
                credential,
                attrs,
                canonical_claim_id,
                request_digest
              )

            run_id ->
              replay_admit(run_id, credential, request_digest)
          end
        end)

      with {:ok, {admitted, room_state_ids}} <- result do
        Enum.each(room_state_ids, &Notify.room_state/1)
        {:ok, admitted}
      end
    else
      _other -> {:error, :invalid_request}
    end
  end

  def admit_next(_workroom_id, _credential, _attrs), do: {:error, :unauthorized_credential_class}

  defp fresh_admit_next(workroom_id, %Credential{kind: :instance_token, instance_id: instance_id} = credential, attrs, claim_id, admit_request_digest) do
    request_id = Params.get(attrs, :request_id)
    target_profile = Params.get(attrs, :target_agent_profile)
    supplied_local_worktree_id = Params.get(attrs, :local_worktree_id)

    fn ->
        preview = preview_task_binding!(workroom_id)

        scope_room_ids =
          if worktree_binding?(preview) do
            WriterLock.lock_scope_for_worktree!(preview.host_instance_id, preview.worktree_id, [preview.task_id])
          else
            []
          end

        # Canonical lock ordering: task -> room -> request -> worktree -> claim -> instances (FOR SHARE) -> run.
        {task, room} = Command.lock_task_and_room!(workroom_id)
        verify_task_binding_unchanged!(preview, task)
        RoomAccess.authorize_room_member!(room, credential)

        skip_unbound_writers? = not is_nil(task) and not Tasks.bound?(task)
        request = lock_next_runnable_request(room.id, request_id, target_profile, skip_unbound_writers?)

        request =
          if is_nil(request) and is_nil(request_id) and skip_unbound_writers? do
            lock_next_runnable_request(room.id, nil, target_profile, false)
          else
            request
          end

        if is_nil(request) do
          Repo.rollback(:no_runnable_request)
        end

        # D2/D7: only an explicit driver-consented Bind (or a Snapshot Relay rebind) may
        # give a Task a host worktree. Refuse every writer admission on an unbound Task
        # before minting a run/lease or binding a Control claim; read-only work is unaffected.
        if request.access_mode == "writer" and (is_nil(task) or not Tasks.bound?(task)) do
          Repo.rollback(:binding_required)
        end

        writer_bound? = (request.access_mode == "writer" and task) && not is_nil(task.worktree_id)

        room_state_ids =
          if writer_bound? do
            scope_room_ids |> Kernel.++([room.id]) |> Enum.uniq() |> Enum.sort()
          else
            [room.id]
          end

        # Writer requests on a worktree-bound task lock the physical worktree row first
        # (serializing against snapshot relay & first claim insertion), then verify the
        # physical claim is free before atomically binding it to the newly admitted run (P1-01).
        locked_claim =
          if writer_bound? do
            if task.host_instance_id && task.host_instance_id != instance_id do
              Repo.rollback(:host_instance_mismatch)
            end

            worktree_row = lock_worktree_row!(instance_id, task.worktree_id)

            if not is_binary(supplied_local_worktree_id) or
                 supplied_local_worktree_id != worktree_row.local_worktree_id do
              Repo.rollback(:binding_mismatch)
            end

            lock_free_claim!(instance_id, task.worktree_id)
          end

        # Acquire `instances FOR SHARE` AFTER `worktrees FOR UPDATE` so writer admission matches
        # Worktrees.heartbeat/2 (`worktrees -> instances`) while still serializing against
        # Accounts.revoke_instance/2 and re-enrollment token rotation before minting a run.
        Fence.verify_instance_active!(credential)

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
        raw_run_token = Token.random("sym_run_", 32)
        now = Clock.now()
        expires_at = DateTime.shift(now, second: Fence.lease_ttl_seconds())

        seeded_session =
          case request.seed_payload do
            %{"seeded_target_session_id" => session} when is_binary(session) and session != "" -> session
            _ -> nil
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
            bundle_revision_id: UUID.dump(request.seed_payload && request.seed_payload["bundle_revision_id"]),
            seed_room_seq: seed_room_seq,
            seed_sha256: seed_sha256,
            seed_redaction_version: room.redaction_version,
            started_room_seq: seed_room_seq,
            observed_room_seq: 0,
            state: "claimed",
            admit_request_sha256: admit_request_digest,
            admission_seed_payload: enriched_seed,
            admission_canonical_seed_json: canonical_seed_json,
            admission_local_worktree_id: local_worktree_id,
            admission_worktree_id: task && task.worktree_id && Ecto.UUID.dump!(task.worktree_id)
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
          bind_writer_claim!(locked_claim, run_id, claim_id)
        end

        Enum.each(room_state_ids, &StateVersion.bump!/1)

        {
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
            "claim_id" => claim_id,
            "run_token" => raw_run_token,
            "lease_expires_at" => DateTime.to_iso8601(expires_at),
            "seed_room_seq" => seed_room_seq,
            "seed_sha256" => seed_sha256,
            "redaction_version" => room.redaction_version,
            "observed_room_seq" => 0,
            "epoch_id" => request.epoch_id,
            "seed_payload" => enriched_seed,
            "canonical_seed_json" => canonical_seed_json
          },
          room_state_ids
        }
      end.()
  end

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

  defp lock_next_runnable_request(workroom_id, request_id, target_profile, skip_unbound_writers?) do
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
      if is_nil(request_id) and skip_unbound_writers? do
        where(query, [e], e.access_mode != "writer")
      else
        query
      end

    query =
      if is_binary(request_id) do
        case UUID.cast(request_id) do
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
        %{req | id: UUID.string(req.id), workroom_id: UUID.string(req.workroom_id)}
    end
  end

  defp preview_task_binding!(workroom_id) do
    case UUID.cast(workroom_id) do
      {:ok, uuid} ->
        row =
          Repo.one(
            from(w in "workrooms",
              left_join: t in "tasks",
              on: t.id == w.task_id,
              where: w.id == type(^uuid, :binary_id),
              select: %{
                task_id: w.task_id,
                host_instance_id: t.host_instance_id,
                worktree_id: t.worktree_id
              }
            )
          )

        case row do
          nil ->
            Repo.rollback(:workroom_not_found)

          row ->
            %{
              task_id: UUID.string(row.task_id),
              host_instance_id: UUID.string(row.host_instance_id),
              worktree_id: UUID.string(row.worktree_id)
            }
        end

      :error ->
        Repo.rollback(:workroom_not_found)
    end
  end

  defp worktree_binding?(%{task_id: task_id, host_instance_id: host_id, worktree_id: wt_id}) do
    is_binary(task_id) and is_binary(host_id) and is_binary(wt_id)
  end

  defp verify_task_binding_unchanged!(preview, task) do
    locked = %{
      task_id: task && task.id,
      host_instance_id: task && task.host_instance_id,
      worktree_id: task && task.worktree_id
    }

    if preview != locked do
      Repo.rollback(:ownership_lost)
    end
  end

  defp lock_worktree_row!(instance_id, worktree_id) do
    case Repo.one(
           from(w in "worktrees",
             where:
               w.id == type(^UUID.cast!(worktree_id), :binary_id) and
                 w.instance_id == type(^UUID.cast!(instance_id), :binary_id),
             select: %{id: w.id, local_worktree_id: w.local_worktree_id},
             lock: "FOR UPDATE"
           )
         ) do
      nil -> Repo.rollback(:worktree_not_found)
      row -> row
    end
  end

  defp lock_free_claim!(instance_id, worktree_id) do
    claim = WriterLock.lock_or_create!(instance_id, worktree_id)

    cond do
      not is_nil(claim.active_switch_id) -> Repo.rollback(:switch_in_progress)
      not is_nil(claim.fenced_until_stop_of_run_id) -> Repo.rollback(:worktree_claimed)
      not is_nil(claim.owner_run_id) -> Repo.rollback(:worktree_claimed)
      WriterLock.reserved?(instance_id, worktree_id) -> Repo.rollback(:worktree_claimed)
      true -> claim
    end
  end

  defp bind_writer_claim!(claim, run_id, claim_id) do
    WriterLock.bind_owner!(
      claim,
      run_id,
      WriterLock.fence(claim_id)
    )
  end

  defp admit_request_digest(claim_id, workroom_id, instance_id, request_id, target_profile, local_worktree_id) do
    CanonicalJson.sha256(%{
      "claim_id" => claim_id,
      "workroom_id" => workroom_id,
      "instance_id" => UUID.cast!(instance_id),
      "request_id" => request_id,
      "target_agent_profile" => target_profile,
      "local_worktree_id" => local_worktree_id
    })
  end

  defp lock_run_by_claim_id(claim_id) do
    Repo.one(
      from(r in "runs",
        where: r.claim_id == type(^claim_id, :binary_id),
        select: r.id
      )
    )
    |> case do
      nil -> nil
      id -> UUID.string(id)
    end
  end

  defp replay_admit(run_id, %Credential{instance_id: instance_id} = credential, request_digest) do
    {_task, room} = Fence.lock_task_and_room_for_run!(run_id)
    run = Fence.lock_run!(run_id)

    cond do
      run.instance_id != UUID.cast!(instance_id) ->
        Repo.rollback(:idempotency_conflict)

      not digest_matches?(run.admit_request_sha256, request_digest) ->
        Repo.rollback(:idempotency_conflict)

      true ->
        Fence.verify_instance_active!(credential)
        request = Fence.lock_request!(run.execution_request_id)

        cond do
          run.state in ["running", "stopping"] ->
            Repo.rollback(:run_already_active)

          run.state == "failed" and WriterLock.never_started?(run) ->
            lease = Fence.lock_lease!(run, :lease_expired)

            cond do
              lease.claim_id != run.claim_id ->
                Repo.rollback(:ownership_lost)

              RunStops.stopped?(run.id) ->
                Repo.rollback(:run_not_active)

              not is_nil(RunStops.no_launch_stop(run.id)) ->
                Repo.rollback(:run_not_active)

              true ->
                # Replay after Expire must still name this exact Run so the
                # daemon can bind its never-launched reservation and settle
                # NoLaunchStop. No new run token is minted for a terminal Run.
                {admission_receipt(run, request, room, "", lease.expires_at), []}
            end

          run.state != "claimed" ->
            Repo.rollback(:run_not_active)

          true ->
            cond do
              RunStops.stopped?(run.id) or RunStops.no_launch_stopped?(run.id) ->
                Repo.rollback(:run_not_active)

              not replay_occupancy_held?(run) ->
                Repo.rollback(:run_not_active)

              true ->
                lease = Fence.lock_lease!(run, :lease_expired)

                cond do
                  lease.claim_id != run.claim_id ->
                    Repo.rollback(:ownership_lost)

                  not Fence.lease_live?(lease.expires_at, Clock.now()) ->
                    Repo.rollback(:lease_expired)

                  true ->
                    raw_run_token = Token.random("sym_run_", 32)

                    Repo.update_all(
                      from(l in "leases",
                        where:
                          l.run_id == type(^run.id, :binary_id) and
                            l.claim_id == type(^run.claim_id, :binary_id)
                      ),
                      set: [lease_token_sha256: Token.hash(raw_run_token)]
                    )

                    {admission_receipt(run, request, room, raw_run_token, lease.expires_at), []}
                end
            end
        end
    end
  end

  defp replay_occupancy_held?(run) do
    case Map.get(run, :admission_worktree_id) do
      nil ->
        true

      worktree_id ->
        claim =
          Repo.one(
            from(c in "worktree_claims",
              where:
                c.instance_id == type(^run.instance_id, :binary_id) and
                  c.worktree_id == type(^worktree_id, :binary_id),
              select: %{owner_run_id: c.owner_run_id, owner_fence: c.owner_fence, active_switch_id: c.active_switch_id}
            )
          )

        not is_nil(claim) and UUID.string(claim.owner_run_id) == run.id and
          is_map(claim.owner_fence) and claim.owner_fence["claim_id"] == run.claim_id and
          is_nil(claim.active_switch_id)
    end
  end

  defp digest_matches?(stored, digest) when is_binary(stored) and byte_size(stored) == byte_size(digest) do
    Token.secure_compare(stored, digest)
  end

  defp digest_matches?(_stored, _digest), do: false

  defp admission_receipt(run, request, room, raw_run_token, expires_at) do
    %{
      "run_id" => run.id,
      "execution_request_id" => run.execution_request_id,
      "workroom_id" => request.workroom_id,
      "task_id" => request.task_id || (room && room.task_id),
      "worktree_id" => UUID.string(run.admission_worktree_id),
      "local_worktree_id" => run.admission_local_worktree_id,
      "target_agent_profile" => request.target_agent_profile,
      "access_mode" => run.access_mode,
      "kind" => request.kind,
      "stage" => request.stage,
      "claim_id" => run.claim_id,
      "run_token" => raw_run_token,
      "lease_expires_at" => DateTime.to_iso8601(expires_at),
      "seed_room_seq" => run.seed_room_seq,
      "seed_sha256" => run.seed_sha256,
      "redaction_version" => run.seed_redaction_version,
      "observed_room_seq" => run.observed_room_seq,
      "epoch_id" => run.epoch_id,
      "seed_payload" => run.admission_seed_payload || %{},
      "canonical_seed_json" => run.admission_canonical_seed_json || ""
    }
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

  @doc """
  Inserts a uniquely-keyed execution request, returning the stored row's id.

  The `(workroom_id, cause_event_seq, target_agent_profile, reconcile_attempt)` tuple is
  the natural key: a concurrent duplicate insert resolves to the row already committed
  instead of minting a second request for the same causal event.
  """
  @spec insert_request!(map()) :: String.t()
  def insert_request!(attrs) do
    id = Ecto.UUID.generate()

    Repo.insert_all(
      "execution_requests",
      [
        %{
          id: Ecto.UUID.dump!(id),
          workroom_id: Ecto.UUID.dump!(attrs.workroom_id),
          task_id: UUID.dump(attrs[:task_id]),
          root_request_id: UUID.dump(attrs[:root_request_id]),
          kind: attrs.kind,
          stage: attrs[:stage],
          disposition: attrs.disposition,
          access_mode: Map.get(attrs, :access_mode, "writer"),
          target_agent_profile: attrs[:target_agent_profile],
          cause_event_seq: attrs.cause_event_seq,
          epoch_id: attrs.epoch_id,
          reconcile_attempt: Map.get(attrs, :reconcile_attempt, 0),
          seed_payload: attrs[:seed_payload],
          state: Map.get(attrs, :state, "pending")
        }
      ],
      on_conflict: :nothing,
      returning: [:id]
    )

    case Repo.one(
           from(e in "execution_requests",
             where:
               e.workroom_id == type(^attrs.workroom_id, :binary_id) and
                 e.cause_event_seq == ^attrs.cause_event_seq and
                 e.target_agent_profile == ^attrs[:target_agent_profile] and
                 e.reconcile_attempt == ^Map.get(attrs, :reconcile_attempt, 0),
             select: e.id
           )
         ) do
      nil -> id
      <<_::128>> = stored -> UUID.string(stored)
    end
  end

  @doc "Applies a bounded execution-request update inside the caller's transaction."
  @spec update_request!(String.t(), keyword()) :: :ok
  def update_request!(request_id, changes) do
    Repo.update_all(
      from(e in "execution_requests", where: e.id == type(^UUID.cast!(request_id), :binary_id)),
      set: Keyword.put(changes, :updated_at, Clock.now())
    )

    :ok
  end
end
