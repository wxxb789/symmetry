defmodule SymmetryControl.Runs do
  @moduledoc """
  Fenced run progress and bounded late-terminal settlement.

  Every terminal decision and progress write happens inside one transaction that locks the
  authoritative `runs` row and re-reads `execution_requests.current_generation` plus the
  current lease. A superseded generation, a replaced claim, a settled run, and an expired
  live lease therefore fail closed instead of writing through stale data loaded earlier.

  A new terminal transition is accepted within `lease_expires_at + 8 minutes`; an exact
  stored `(run_id, transition_id)` plus RFC 8785 canonical body replay stays idempotent
  forever, including after a daemon restart that presents only its durable
  `instance_token`.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Gdd
  alias SymmetryControl.Gdd.Intents
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.ChunkTracker
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Support

  @type receipt_error ::
          :receipt_not_found
          | :unauthorized
          | :idempotency_conflict
          | :invalid_receipt
          | :ownership_lost

  @terminal_grace_seconds 480
  @run_columns [
    :id,
    :execution_request_id,
    :instance_id,
    :generation,
    :claim_id,
    :state,
    :terminal_transition_id,
    :terminal_body_sha256,
    :terminal_body,
    :terminal_accepted_at
  ]

  @type settlement_error ::
          :run_not_found
          | :unauthorized
          | :ownership_lost
          | :idempotency_conflict
          | :terminal_already_settled
          | :terminal_grace_expired
          | :lease_expired

  @spec settle_terminal(String.t(), String.t(), map(), Credential.t()) ::
          {:ok, {:accepted | :replayed, map()}} | {:error, settlement_error()}
  def settle_terminal(run_id, transition_id, body, credential) do
    digest = CanonicalJson.sha256(body)

    result =
      Repo.transaction(fn ->
        # Canonical lock ordering: task -> room -> run -> request -> lease -> approval (New P2).
        {_task, room} = lock_task_and_room_if_present(run_id)
        run = lock_run!(run_id)
        authorize_run!(run, credential)

        cond do
          run.terminal_transition_id == transition_id ->
            verify_locked_run_token!(run, credential)
            {status, r} = replay(run, digest)
            {status, r, [], room && room.id}

          not is_nil(run.terminal_transition_id) ->
            Repo.rollback(:terminal_already_settled)

          true ->
            request = lock_request!(run.execution_request_id)
            authorize_fence!(run, request, body)
            # Enforce global `run -> session -> credential -> lease` lock order:
            # lock linked collected_sessions in ascending UUID order BEFORE
            # acquiring the lease lock so concurrent Runs.settle_terminal +
            # Quarantine + Credentials.fetch + Ingest form a strict DAG.
            locked_session_ids = lock_run_sessions!(run.id, body["state"])
            lease = lock_lease!(run)
            authorize_locked_lease!(run, lease, credential)
            authorize_runtime_epoch!(lease, expected_runtime_epoch(body, credential))
            authorize_grace!(lease)
            {status, r, approval_events} = settle(room, run, lease, locked_session_ids, transition_id, body, digest)
            {status, r, approval_events, room && room.id}
        end
      end)

    case result do
      {:ok, {status, r, approval_events, room_id}} ->
        if is_binary(room_id) do
          ChunkTracker.settle_run(room_id, run_id, approval_events)
          Query.broadcast_room_state(room_id)
        else
          Enum.each(approval_events, &EventLog.broadcast/1)
        end

        {:ok, {status, r}}

      {:error, reason} ->
        {:error, reason}
    end
  end

  defp lock_run!(run_id) do
    with {:ok, uuid} <- Ecto.UUID.cast(run_id),
         %{} = run <-
           Repo.one(
             from(r in "runs", where: r.id == type(^uuid, :binary_id), select: map(r, ^@run_columns), lock: "FOR UPDATE")
           ) do
      normalize_run(run)
    else
      _other -> Repo.rollback(:run_not_found)
    end
  end

  defp lock_request!(execution_request_id) do
    from(e in "execution_requests",
      where: e.id == type(^execution_request_id, :binary_id),
      select: %{current_generation: e.current_generation, epoch_id: e.epoch_id, state: e.state},
      lock: "FOR UPDATE"
    )
    |> Repo.one()
    |> case do
      nil -> Repo.rollback(:run_not_found)
      request -> request
    end
  end

  defp lock_lease!(run) do
    from(l in "leases",
      where: l.run_id == type(^run.id, :binary_id),
      select: %{
        claim_id: l.claim_id,
        lease_token_sha256: l.lease_token_sha256,
        runtime_epoch: l.runtime_epoch,
        expires_at: l.expires_at
      },
      lock: "FOR UPDATE"
    )
    |> Repo.one()
    |> case do
      nil -> Repo.rollback(:terminal_grace_expired)
      lease -> Map.update!(lease, :claim_id, &uuid_string/1)
    end
  end

  defp replay(run, digest) do
    stored = run.terminal_body_sha256 || <<>>

    if byte_size(stored) == byte_size(digest) and Token.secure_compare(stored, digest) do
      {:replayed, receipt(run, true)}
    else
      Repo.rollback(:idempotency_conflict)
    end
  end

  defp authorize_fence!(run, request, body) do
    cond do
      run.claim_id != body["claim_id"] -> Repo.rollback(:ownership_lost)
      run.generation != body["generation"] -> Repo.rollback(:ownership_lost)
      request.current_generation != run.generation -> Repo.rollback(:ownership_lost)
      true -> :ok
    end
  end

  # Enforce authoritative lease claim binding inside the locked transaction and re-verify
  # run-token hash against the locked lease so post-auth rotation/revocation cannot slip through.
  defp authorize_locked_lease!(run, lease, %Credential{kind: :run_token, raw_token: raw_token}) do
    cond do
      lease.claim_id != run.claim_id ->
        Repo.rollback(:ownership_lost)

      not (is_binary(raw_token) and Token.secure_compare(lease.lease_token_sha256, Token.hash(raw_token))) ->
        Repo.rollback(:unauthorized)

      true ->
        :ok
    end
  end

  defp authorize_locked_lease!(run, lease, %Credential{kind: :instance_token}) do
    if lease.claim_id == run.claim_id, do: :ok, else: Repo.rollback(:ownership_lost)
  end

  defp verify_locked_run_token!(run, %Credential{kind: :run_token, raw_token: raw_token}) do
    case Repo.one(
           from(l in "leases",
             where: l.run_id == type(^run.id, :binary_id),
             select: %{lease_token_sha256: l.lease_token_sha256},
             lock: "FOR UPDATE"
           )
         ) do
      %{lease_token_sha256: stored} when is_binary(raw_token) ->
        if Token.secure_compare(stored, Token.hash(raw_token)), do: :ok, else: Repo.rollback(:unauthorized)

      _other ->
        Repo.rollback(:unauthorized)
    end
  end

  defp verify_locked_run_token!(_run, _credential), do: :ok

  # Runtime epoch is owned by the lease (distinct from workroom/execution_request.epoch_id):
  # non-negative integer; if a caller supplies an expected runtime_epoch it must match,
  # and runtime_epoch must remain valid (>= 0) on the locked lease.
  defp authorize_runtime_epoch!(%{runtime_epoch: epoch}, expected_epoch) do
    cond do
      not is_integer(epoch) or epoch < 0 ->
        Repo.rollback(:ownership_lost)

      expected_epoch == :required ->
        Repo.rollback(:ownership_lost)

      is_integer(expected_epoch) and expected_epoch != epoch ->
        Repo.rollback(:ownership_lost)

      true ->
        :ok
    end
  end

  defp expected_runtime_epoch(%{"runtime_epoch" => epoch}, _credential) when is_integer(epoch) and epoch >= 0, do: epoch

  defp expected_runtime_epoch(_body, _credential), do: :required

  defp authorize_grace!(lease) do
    if DateTime.after?(now(), DateTime.shift(lease.expires_at, second: @terminal_grace_seconds)) do
      Repo.rollback(:terminal_grace_expired)
    else
      :ok
    end
  end

  defp settle(room, run, lease, locked_session_ids, transition_id, body, digest) do
    {updated, _rows} =
      Repo.update_all(
        from(r in "runs",
          where:
            r.id == type(^run.id, :binary_id) and is_nil(r.terminal_transition_id) and
              r.claim_id == type(^run.claim_id, :binary_id) and r.generation == ^run.generation
        ),
        set: [
          state: body["state"],
          terminal_transition_id: transition_id,
          terminal_body_sha256: digest,
          terminal_body: body,
          terminal_accepted_at: now(),
          active_turn_id: nil,
          active_turn_steer_mode: nil,
          updated_at: now()
        ]
      )

    case updated do
      1 ->
        approval_events = expire_pending_approvals!(room, run.id)
        propagate_run_outcome_to_sessions!(locked_session_ids, body["state"])
        accepted = %{run | terminal_transition_id: transition_id, state: body["state"], terminal_body_sha256: digest}
        {:accepted, receipt(accepted, false), approval_events}

      0 ->
        {status, r} = classify_lost_race!(run, transition_id, digest, lease)
        {status, r, []}
    end
  end

  defp lock_run_sessions!(run_id, state) when state in ["succeeded", "failed", "aborted"] do
    %{rows: rows} =
      Repo.query!(
        """
        WITH target_sessions AS (
          SELECT DISTINCT s.id
          FROM collected_sessions s
          JOIN run_session_segments rss ON rss.session_id = s.id
          WHERE rss.run_id = $1::uuid
          ORDER BY s.id ASC
        )
        SELECT s.id
        FROM collected_sessions s
        JOIN target_sessions ts ON ts.id = s.id
        ORDER BY s.id ASC
        FOR UPDATE
        """,
        [Ecto.UUID.dump!(run_id)]
      )

    List.flatten(rows)
  end

  defp lock_run_sessions!(_run_id, _state), do: []

  defp propagate_run_outcome_to_sessions!([], _state), do: :ok

  defp propagate_run_outcome_to_sessions!(session_uuids, state) when state in ["succeeded", "failed", "aborted"] do
    Repo.query!(
      """
      UPDATE collected_sessions
      SET outcome = $2
      WHERE id = ANY($1::uuid[])
      """,
      [session_uuids, state]
    )
  end

  defp propagate_run_outcome_to_sessions!(_session_uuids, _state), do: :ok

  # P1-08: Emit durable Workroom approval_state expiry events when expiring pending prompts on terminal transition.
  defp expire_pending_approvals!(%{} = room, run_id) do
    Approvals.expire_for_run!(room, run_id)
  end

  defp expire_pending_approvals!(nil, run_id) do
    now_ts = now()

    Repo.update_all(
      from(a in "approval_requests",
        where: a.run_id == type(^run_id, :binary_id) and a.status == "pending"
      ),
      set: [status: "expired", resolved_at: now_ts]
    )

    []
  end

  defp lock_task_and_room_if_present(run_id) do
    with {:ok, uuid} <- Ecto.UUID.cast(run_id),
         workroom_id when not is_nil(workroom_id) <-
           Repo.one(
             from(r in "runs",
               join: e in "execution_requests",
               on: e.id == r.execution_request_id,
               where: r.id == type(^uuid, :binary_id),
               select: e.workroom_id
             )
           ) do
      Support.lock_task_and_room!(uuid_string(workroom_id))
    else
      _ -> {nil, nil}
    end
  end

  defp classify_lost_race!(run, transition_id, digest, _lease) do
    case lock_run!(run.id) do
      %{terminal_transition_id: ^transition_id} = reloaded ->
        case replay(reloaded, digest) do
          {:replayed, receipt} -> {:replayed, receipt}
          other -> other
        end

      %{terminal_transition_id: nil} ->
        Repo.rollback(:ownership_lost)

      _reloaded ->
        Repo.rollback(:terminal_already_settled)
    end
  end

  defp receipt(run, replayed) do
    %{
      "run_id" => run.id,
      "transition_id" => run.terminal_transition_id,
      "state" => run.state,
      "replayed" => replayed
    }
  end

  defp authorize_run!(run, %Credential{kind: :run_token, id: run_id}) do
    if run.id == run_id, do: :ok, else: Repo.rollback(:unauthorized)
  end

  defp authorize_run!(run, %Credential{kind: :instance_token, instance_id: instance_id}) do
    if run.instance_id == instance_id, do: :ok, else: Repo.rollback(:unauthorized)
  end

  defp authorize_run!(_run, _credential), do: Repo.rollback(:unauthorized)

  @spec record_progress(String.t(), map(), Credential.t()) :: :ok | {:error, settlement_error()}
  def record_progress(run_id, attrs, %Credential{kind: :run_token, id: run_id} = credential) do
    run_id
    |> progress_transaction(attrs, credential)
    |> case do
      {:ok, :ok} -> :ok
      {:error, reason} -> {:error, reason}
    end
  end

  def record_progress(_run_id, _attrs, _credential), do: {:error, :unauthorized}

  defp progress_transaction(run_id, attrs, credential) do
    result =
      Repo.transaction(fn ->
        {_task, room} = lock_task_and_room_if_present(run_id)
        run = lock_run!(run_id)
        request = lock_request!(run.execution_request_id)
        lease = lock_lease!(run)
        authorize_locked_lease!(run, lease, credential)
        authorize_runtime_epoch!(lease, Map.get(attrs, :runtime_epoch, :required))

        if DateTime.after?(now(), lease.expires_at) do
          # P1-08: Lease expiry observed in the run lifecycle itself expires pending approvals
          # durably even when zero Phoenix Channels are open.
          approval_events = expire_pending_approvals!(room, run.id)
          {:lease_expired, approval_events}
        else
          authorize_progress!(run, request, lease)
          apply_progress(run, attrs)
          {:ok, []}
        end
      end)

    case result do
      {:ok, {:ok, _events}} ->
        {:ok, :ok}

      {:ok, {:lease_expired, approval_events}} ->
        Enum.each(approval_events, &EventLog.broadcast/1)
        {:error, :lease_expired}

      {:error, reason} ->
        {:error, reason}
    end
  end

  defp authorize_progress!(run, request, lease) do
    cond do
      not is_nil(run.terminal_transition_id) -> Repo.rollback(:terminal_already_settled)
      request.current_generation != run.generation -> Repo.rollback(:ownership_lost)
      lease.claim_id != run.claim_id -> Repo.rollback(:ownership_lost)
      DateTime.after?(now(), lease.expires_at) -> Repo.rollback(:lease_expired)
      true -> :ok
    end
  end

  defp apply_progress(run, attrs) do
    {updated, _rows} =
      Repo.update_all(
        from(r in "runs",
          where:
            r.id == type(^run.id, :binary_id) and is_nil(r.terminal_transition_id) and
              r.advisory_progress_seq <= ^attrs.observed_room_seq
        ),
        set: [advisory_progress_seq: attrs.observed_room_seq, updated_at: now()]
      )

    case updated do
      1 -> :ok
      0 -> Repo.rollback(:terminal_already_settled)
    end
  end

  @doc """
  Records an idempotent switch/stop-proof receipt for an instance's owned run/handoff.

  First acceptance locks both the handoff and the authoritative `worktree_claims` row,
  verifying that `switch_id` is the active switch and `from_run_id` / `owner_fence` match
  the locked writer claim before recording stop evidence (`state = "stop_proven"`) and
  clearing the fenced writer claim. Replays of already-stored evidence never mutate a
  replacement claim or handoff.
  """
  @spec record_stop_proof(String.t(), map(), Credential.t()) ::
          {:ok, {:accepted | :replayed, map()}} | {:error, receipt_error()}
  def record_stop_proof(switch_id, body, %Credential{kind: :instance_token, instance_id: instance_id}) do
    with {:ok, switch_uuid} <- Ecto.UUID.cast(switch_id),
         {:ok, from_run_uuid} <- Ecto.UUID.cast(body["from_run_id"] || ""),
         {:ok, worktree_uuid} <- Ecto.UUID.cast(body["worktree_id"] || ""),
         true <- body["switch_id"] == switch_id do
      stop_digest = CanonicalJson.sha256(body)

      tx_result =
        Repo.transaction(fn ->
          # R2-P2-01: Canonical global lock ordering `task -> worktree -> claim -> handoff/run`!
          # Lock ALL involved tasks (handoff task, run's task, any task pausing on `from_run_id`)
          # in ascending `tasks.id` order BEFORE locking `worktrees`, `worktree_claims`,
          # `agent_switch_handoffs`, or `runs` — eliminating the `run <-> task` cycle against
          # `Runs.settle_terminal` and `Workrooms.Admission.admit_next`!
          lock_tasks_for_stop_proof!(switch_uuid, from_run_uuid)

          _worktree =
            Repo.one(
              from(w in "worktrees",
                where: w.id == type(^worktree_uuid, :binary_id),
                select: w.id,
                lock: "FOR UPDATE"
              )
            )

          claim =
            Repo.one(
              from(c in "worktree_claims",
                where:
                  c.instance_id == type(^instance_id, :binary_id) and
                    c.worktree_id == type(^worktree_uuid, :binary_id),
                select: %{
                  owner_run_id: c.owner_run_id,
                  owner_fence: c.owner_fence,
                  active_switch_id: c.active_switch_id,
                  fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id,
                  lock_version: c.lock_version
                },
                lock: "FOR UPDATE"
              )
            )

          handoff =
            Repo.one(
              from(h in "agent_switch_handoffs",
                join: r in "runs",
                on: r.id == h.from_run_id,
                where: h.switch_id == type(^switch_uuid, :binary_id),
                select: %{
                  id: h.id,
                  switch_id: h.switch_id,
                  worktree_id: h.worktree_id,
                  from_run_id: h.from_run_id,
                  from_fence: h.from_fence,
                  instance_id: r.instance_id,
                  state: h.state,
                  stop_proof: h.stop_proof,
                  fidelity: h.fidelity,
                  stop_receipt_body: h.stop_receipt_body,
                  stop_receipt_sha256: h.stop_receipt_sha256
                },
                lock: "FOR UPDATE"
              )
            )

          cond do
            is_nil(handoff) ->
              Repo.rollback(:receipt_not_found)

            uuid_string(handoff.instance_id) != instance_id ->
              Repo.rollback(:unauthorized)

            handoff.from_run_id != Ecto.UUID.dump!(from_run_uuid) or
                handoff.worktree_id != Ecto.UUID.dump!(worktree_uuid) ->
              Repo.rollback(:idempotency_conflict)

            handoff.state in ["stop_proven", "completed", "aborted", "superseded"] and
                not is_nil(handoff.stop_proof) ->
              matches? =
                cond do
                  is_binary(handoff.stop_receipt_sha256) and
                      byte_size(handoff.stop_receipt_sha256) == byte_size(stop_digest) ->
                    Token.secure_compare(handoff.stop_receipt_sha256, stop_digest)

                  is_map(handoff.stop_receipt_body) ->
                    CanonicalJson.sha256(handoff.stop_receipt_body) == stop_digest

                  true ->
                    CanonicalJson.sha256(handoff.stop_proof) == CanonicalJson.sha256(body["stop_proof"]) and
                      CanonicalJson.sha256(handoff.fidelity || %{}) == CanonicalJson.sha256(body["fidelity"])
                end

              if matches? do
                {:replayed, %{"kind" => "stop_proof", "id" => switch_id, "replayed" => true, "outcome" => "replayed"}}
              else
                Repo.rollback(:idempotency_conflict)
              end

            handoff.state != "pending" ->
              Repo.rollback(:ownership_lost)

            true ->
              authorize_active_switch_claim!(claim, handoff, switch_uuid, from_run_uuid, body["stop_proof"])

              Repo.update_all(
                from(h in "agent_switch_handoffs", where: h.id == ^handoff.id),
                set: [
                  state: "stop_proven",
                  stop_proof: body["stop_proof"],
                  fidelity: body["fidelity"],
                  stop_receipt_body: body,
                  stop_receipt_sha256: stop_digest,
                  updated_at: now()
                ]
              )

              Repo.update_all(
                from(c in "worktree_claims",
                  where:
                    c.instance_id == type(^instance_id, :binary_id) and
                      c.worktree_id == type(^worktree_uuid, :binary_id)
                ),
                set: [
                  owner_run_id: nil,
                  owner_fence: nil,
                  fenced_until_stop_of_run_id: nil,
                  lock_version: claim.lock_version + 1,
                  updated_at: now()
                ]
              )

              Repo.update_all(
                from(t in "tasks", where: t.pausing_until_stop_of_run_id == type(^from_run_uuid, :binary_id)),
                set: [pausing_until_stop_of_run_id: nil, updated_at: now()]
              )

              {:accepted, %{"kind" => "stop_proof", "id" => switch_id, "replayed" => false, "outcome" => "accepted"}}
          end
        end)

      with {:ok, {:accepted, _} = accepted} <- tx_result do
        Query.broadcast_room_state_for_worktree(instance_id, worktree_uuid)
        {:ok, accepted}
      end
    else
      _other -> {:error, :invalid_receipt}
    end
  end

  def record_stop_proof(_switch_id, _body, _credential), do: {:error, :unauthorized}

  defp lock_tasks_for_stop_proof!(switch_uuid, from_run_uuid) do
    handoff_tasks =
      Repo.all(
        from(h in "agent_switch_handoffs",
          where: h.switch_id == type(^switch_uuid, :binary_id),
          select: h.task_id
        )
      )

    run_tasks =
      Repo.all(
        from(r in "runs",
          join: e in "execution_requests",
          on: e.id == r.execution_request_id,
          left_join: wr in "workrooms",
          on: wr.id == e.workroom_id,
          where: r.id == type(^from_run_uuid, :binary_id),
          select: coalesce(e.task_id, wr.task_id)
        )
      )

    pausing_tasks =
      Repo.all(
        from(t in "tasks",
          where: t.pausing_until_stop_of_run_id == type(^from_run_uuid, :binary_id),
          select: t.id
        )
      )

    task_ids =
      (handoff_tasks ++ run_tasks ++ pausing_tasks)
      |> Enum.reject(&is_nil/1)
      |> Enum.uniq()
      |> Enum.sort()

    if task_ids != [] do
      _ =
        Repo.all(
          from(t in "tasks",
            where: t.id in ^task_ids,
            order_by: [asc: t.id],
            select: t.id,
            lock: "FOR UPDATE"
          )
        )
    end

    :ok
  end

  defp authorize_active_switch_claim!(nil, _handoff, _switch_uuid, _from_run_uuid, _stop_proof),
    do: Repo.rollback(:ownership_lost)

  defp authorize_active_switch_claim!(claim, handoff, switch_uuid, from_run_uuid, stop_proof) do
    switch_bin = Ecto.UUID.dump!(switch_uuid)
    from_run_bin = Ecto.UUID.dump!(from_run_uuid)

    owner_matches? =
      if is_nil(claim.owner_run_id) do
        claim.fenced_until_stop_of_run_id == from_run_bin
      else
        claim.owner_run_id == from_run_bin
      end

    fence_matches? =
      valid_fence?(handoff.from_fence) and
        valid_fence?(claim.owner_fence) and
        handoff.from_fence["claim_id"] == claim.owner_fence["claim_id"] and
        handoff.from_fence["generation"] == claim.owner_fence["generation"] and
        handoff.from_fence["runtime_epoch"] == claim.owner_fence["runtime_epoch"] and
        CanonicalJson.sha256(handoff.from_fence) == CanonicalJson.sha256(claim.owner_fence)

    # P1-09: Verify the submitted OS stop_proof receipt against the locked claim/handoff fence
    # whenever launch_id / claim_id / generation / runtime_epoch are present (and require
    # matching launch_id when the claim owner_fence carries one!).
    proof_matches? = stop_proof_matches_fence?(stop_proof, claim.owner_fence)

    if claim.active_switch_id == switch_bin and owner_matches? and fence_matches? and proof_matches? do
      :ok
    else
      Repo.rollback(:ownership_lost)
    end
  end

  defp stop_proof_matches_fence?(%{} = proof, %{} = owner_fence) do
    # P1-09: Require ALL six incarnation/fence fields (`claim_id`, `generation`, `runtime_epoch`,
    # `owner_session_id`, `launch_id`, `receipt_id`) to be non-empty and EXACTLY match the
    # locked claim/handoff owner_fence — zero missing-field wildcards!
    claim_ok? = proof["claim_id"] == owner_fence["claim_id"]
    gen_ok? = proof["generation"] == owner_fence["generation"]
    epoch_ok? = proof["runtime_epoch"] == owner_fence["runtime_epoch"]

    session_ok? =
      is_binary(owner_fence["owner_session_id"]) and owner_fence["owner_session_id"] != "" and
        proof["owner_session_id"] == owner_fence["owner_session_id"]

    launch_ok? =
      is_binary(owner_fence["launch_id"]) and owner_fence["launch_id"] != "" and
        proof["launch_id"] == owner_fence["launch_id"]

    receipt_ok? =
      is_binary(owner_fence["receipt_id"]) and owner_fence["receipt_id"] != "" and
        proof["receipt_id"] == owner_fence["receipt_id"]

    claim_ok? and gen_ok? and epoch_ok? and session_ok? and launch_ok? and receipt_ok?
  end

  defp stop_proof_matches_fence?(_proof, _owner_fence), do: false

  defp valid_fence?(%{"claim_id" => claim_id, "generation" => gen, "runtime_epoch" => epoch})
       when is_binary(claim_id) and is_integer(gen) and gen >= 1 and is_integer(epoch) and epoch >= 0 do
    match?({:ok, _}, Ecto.UUID.cast(claim_id))
  end

  defp valid_fence?(_fence), do: false

  @doc """
  Records an idempotent GDD stage / external-effect receipt keyed by `action_key`.

  Only the instance bound to an admitted intent (`dispatch_admitted` or `running`) may
  record the first receipt. Unadmitted (`pending`) intents, cross-instance callers, and
  mode-generation mismatches fail closed; exact replays of terminal receipts stay idempotent.
  """
  @spec record_effect_receipt(String.t(), map(), Credential.t()) ::
          {:ok, {:accepted | :replayed, map()}} | {:error, receipt_error()}
  def record_effect_receipt(action_key, body, %Credential{kind: :instance_token, instance_id: instance_id}) do
    with true <- is_binary(action_key) and body["action_key"] == action_key,
         {:ok, task_uuid} <- Ecto.UUID.cast(body["task_id"] || "") do
      Repo.transaction(fn ->
        task =
          Repo.one(
            from(t in "tasks",
              where: t.id == type(^task_uuid, :binary_id),
              select: %{
                id: t.id,
                project_id: t.project_id,
                execution_mode: t.execution_mode,
                mode_generation: t.mode_generation,
                current_contract_rev: t.current_contract_rev,
                check_policy_sha256: t.check_policy_sha256,
                gdd_base_branch: t.gdd_base_branch,
                active_bundle_revision_id: t.active_bundle_revision_id
              },
              lock: "FOR UPDATE"
            )
          )

        if is_nil(task), do: Repo.rollback(:receipt_not_found)

        norm_task = %{
          task
          | id: uuid_string(task.id),
            project_id: uuid_string(task.project_id),
            active_bundle_revision_id: uuid_string(task.active_bundle_revision_id)
        }

        intent =
          Repo.one(
            from(g in "gdd_stage_intents",
              where: g.task_id == type(^task_uuid, :binary_id) and g.action_key == ^action_key,
              select: %{
                id: g.id,
                task_id: g.task_id,
                mode_generation: g.mode_generation,
                stage: g.stage,
                subject_commit_oid: g.subject_commit_oid,
                contract_rev: g.contract_rev,
                check_policy_sha256: g.check_policy_sha256,
                bundle_revision_id: g.bundle_revision_id,
                admitted_instance_id: g.admitted_instance_id,
                admitted_run_id: g.admitted_run_id,
                state: g.state,
                remote_receipt: g.remote_receipt
              },
              lock: "FOR UPDATE"
            )
          )

        cond do
          is_nil(intent) ->
            Repo.rollback(:receipt_not_found)

          is_nil(intent.admitted_instance_id) ->
            Repo.rollback(:ownership_lost)

          uuid_string(intent.admitted_instance_id) != instance_id ->
            Repo.rollback(:unauthorized)

          intent.task_id != Ecto.UUID.dump!(task_uuid) or
            intent.stage != body["stage"] or
              intent.subject_commit_oid != body["subject_commit_oid"] ->
            Repo.rollback(:idempotency_conflict)

          intent.state in ["dispatch_admitted", "running"] or
              (intent.state in ["unknown_needs_readback", "potentially_issued"] and
                 body["state"] in ["succeeded", "already_issued", "failed", "aborted_before_send"]) ->
            norm_intent = %{
              id: uuid_string(intent.id),
              task_id: uuid_string(intent.task_id),
              mode_generation: intent.mode_generation,
              stage: intent.stage,
              subject_commit_oid: intent.subject_commit_oid,
              contract_rev: intent.contract_rev,
              check_policy_sha256: intent.check_policy_sha256,
              bundle_revision_id: uuid_string(intent.bundle_revision_id),
              admitted_instance_id: uuid_string(intent.admitted_instance_id),
              admitted_run_id: uuid_string(intent.admitted_run_id),
              state: intent.state,
              remote_receipt: intent.remote_receipt
            }

            if norm_task.mode_generation != norm_intent.mode_generation or
                 not Intents.authoritative_tuple_matches?(norm_task, norm_intent) do
              Repo.rollback(:ownership_lost)
            end

            # P1-01: Allow durable replay of a `failed` receipt for a `failed` run, OR a
            # positive `succeeded` receipt for a `succeeded` run (preventing contradictory
            # run/intent state after transient receipt transport loss before commit/ACK!).
            allow_terminal_state =
              cond do
                body["state"] == "failed" and norm_intent.stage in ["implement", "simplify", "review", "gates"] ->
                  "failed"

                body["state"] in ["succeeded", "already_issued"] and
                    norm_intent.stage in ["implement", "simplify", "review", "gates"] ->
                  "succeeded"

                true ->
                  nil
              end

            Intents.verify_admitted_run!(
              norm_task,
              norm_intent,
              instance_id,
              norm_intent.admitted_run_id,
              allow_terminal_state: allow_terminal_state
            )

            case Intents.validate_receipt(
                   norm_intent.stage,
                   body["state"],
                   norm_intent.subject_commit_oid,
                   body["remote_receipt"]
                 ) do
              :ok -> :ok
              {:error, reason} -> Repo.rollback(reason)
            end

            Repo.update_all(
              from(g in "gdd_stage_intents", where: g.id == ^intent.id),
              set: [state: body["state"], remote_receipt: body["remote_receipt"], updated_at: now()]
            )

            if norm_task.execution_mode == "gdd" and body["state"] in ["succeeded", "already_issued"] do
              Gdd.advance_stage_tx!(norm_task, norm_intent, body["state"])
            end

            {:accepted, %{"kind" => "external_effect", "id" => action_key, "replayed" => false, "outcome" => "accepted"}}

          intent.state in [
            "succeeded",
            "already_issued",
            "potentially_issued",
            "aborted_before_send",
            "failed",
            "unknown_needs_readback"
          ] ->
            if Intents.equivalent_final_receipt?(intent, body["state"], body["remote_receipt"] || %{}) do
              {:replayed, %{"kind" => "external_effect", "id" => action_key, "replayed" => true, "outcome" => "replayed"}}
            else
              Repo.rollback(:idempotency_conflict)
            end

          true ->
            Repo.rollback(:ownership_lost)
        end
      end)
    else
      _other -> {:error, :invalid_receipt}
    end
  end

  def record_effect_receipt(_action_key, _body, _credential), do: {:error, :unauthorized}

  defp normalize_run(run) do
    run
    |> Map.update!(:id, &uuid_string/1)
    |> Map.update!(:execution_request_id, &uuid_string/1)
    |> Map.update!(:instance_id, &uuid_string/1)
    |> Map.update!(:claim_id, &uuid_string/1)
  end

  defp uuid_string(<<_::128>> = value), do: Ecto.UUID.load!(value)
  defp uuid_string(value), do: value

  defp now, do: DateTime.truncate(DateTime.utc_now(), :microsecond)
end
