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

  A live, non-ended Run renews its lease through `record_progress/3`; the Oban expiry
  reaper ends non-ended Runs strictly after `lease_expires_at + 8 minutes` through the
  same locked settlement boundary without reviving leases, reopening Runs, or releasing
  writer occupancy.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Gdd.Intents
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.StateVersion
  alias SymmetryControl.Workrooms.TurnReceipts
  alias SymmetryControl.Worktrees.RunStops
  alias SymmetryControl.Worktrees.WriterLock

  @active_states ["claimed", "running", "stopping"]

  @type receipt_error ::
          :receipt_not_found
          | :unauthorized
          | :credential_revoked
          | :idempotency_conflict
          | :invalid_receipt
          | :unproven_stop
          | :ownership_lost

  @type settlement_error ::
          :run_not_found
          | :unauthorized
          | :ownership_lost
          | :idempotency_conflict
          | :terminal_already_settled
          | :terminal_grace_expired
          | :lease_expired
          | :credential_revoked

  @spec settle_terminal(String.t(), String.t(), map(), Credential.t()) ::
          {:ok, {:accepted | :replayed, map()}} | {:error, settlement_error()}
  def settle_terminal(run_id, transition_id, body, credential) do
    digest = CanonicalJson.sha256(body)

    result =
      Repo.transaction(fn ->
        # Canonical lock ordering: task -> room -> run -> request -> lease -> approval.
        {_task, room} = Fence.lock_task_and_room_for_run!(run_id)
        run = Fence.lock_run!(run_id)
        Fence.authorize_owner!(run, credential)

        cond do
          run.terminal_transition_id == transition_id ->
            lease = Fence.lock_lease!(run)
            Fence.verify_lease_token!(%Fence{room: room, run: run, lease: lease}, credential)
            {status, r} = replay(run, digest)
            {status, r, [], room && room.id}

          not is_nil(run.terminal_transition_id) ->
            Repo.rollback(:terminal_already_settled)

          true ->
            request = Fence.lock_request!(run.execution_request_id)
            fence = Fence.verify_identity!(%Fence{room: room, run: run, request: request}, body)
            # Enforce global `run -> session -> credential -> lease` lock order:
            # lock linked collected_sessions in ascending UUID order BEFORE
            # acquiring the lease lock so concurrent Runs.settle_terminal +
            # Quarantine + Credentials.fetch + Ingest form a strict DAG.
            locked_session_ids = lock_run_sessions!(run.id, body["state"])
            lease = Fence.lock_lease!(run)

            fence
            |> Map.put(:lease, lease)
            |> Fence.verify_lease_binding!()
            |> Fence.verify_lease_token!(credential)
            |> Fence.verify_lease_window!(:grace)

            {status, r, approval_events} =
              settle(room, run, request, locked_session_ids, transition_id, body, digest)

            {status, r, approval_events, room && room.id}
        end
      end)

    case result do
      {:ok, {status, r, approval_events, room_id}} ->
        Notify.events(approval_events)
        Notify.invalidate_previews(room_id, %{run_id: run_id})
        Notify.room_state(room_id)

        {:ok, {status, r}}

      {:error, reason} ->
        {:error, reason}
    end
  end

  defp settle(room, run, request, locked_session_ids, transition_id, body, digest) do
    {1, _rows} =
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
          terminal_accepted_at: Clock.now(),
          active_turn_id: nil,
          active_turn_steer_mode: nil,
          updated_at: Clock.now()
        ]
      )

    settle_request!(request, body["state"])

    TurnReceipts.close_open_for_run!(
      run.id,
      if(String.starts_with?(transition_id, "expire-"), do: "expired", else: "terminal")
    )

    approval_events = expire_pending_approvals!(room, run.id)
    if room, do: StateVersion.bump!(room.id)
    propagate_run_outcome_to_sessions!(locked_session_ids, body["state"])
    accepted = %{run | terminal_transition_id: transition_id, state: body["state"], terminal_body_sha256: digest}
    {:accepted, receipt(accepted, false), approval_events}
  end

  defp settle_request!(%{state: "superseded"}, _run_state), do: :ok

  defp settle_request!(request, run_state) do
    target = request_terminal_state(run_state)

    if request.state != target do
      Admission.update_request!(request.id, state: target)
    end

    :ok
  end

  defp request_terminal_state("succeeded"), do: "done"
  defp request_terminal_state("stopped"), do: "done"
  defp request_terminal_state("failed"), do: "held_for_human"
  defp request_terminal_state(_other), do: "held_for_human"

  defp lock_run_sessions!(run_id, state) when state in ["succeeded", "failed"] do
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

  defp propagate_run_outcome_to_sessions!(session_uuids, state) when state in ["succeeded", "failed"] do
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
    now_ts = Clock.now()

    Repo.update_all(
      from(a in "approval_requests",
        where: a.run_id == type(^run_id, :binary_id) and a.status == "pending"
      ),
      set: [status: "expired", resolved_at: now_ts]
    )

    []
  end

  defp replay(run, digest) do
    stored = run.terminal_body_sha256 || <<>>

    if byte_size(stored) == byte_size(digest) and Token.secure_compare(stored, digest) do
      {:replayed, receipt(run, true)}
    else
      Repo.rollback(:idempotency_conflict)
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

  @spec record_progress(String.t(), map(), Credential.t()) ::
          {:ok, map()} | {:error, settlement_error()}
  def record_progress(run_id, attrs, %Credential{kind: :run_token, id: run_id} = credential) do
    run_id
    |> progress_transaction(attrs, credential)
    |> case do
      {:ok, receipt} -> {:ok, receipt}
      {:error, reason} -> {:error, reason}
    end
  end

  def record_progress(_run_id, _attrs, _credential), do: {:error, :unauthorized}

  defp progress_transaction(run_id, attrs, credential) do
    result =
      Repo.transaction(fn ->
        fence = Fence.lock_and_authorize!(run_id, credential)
        now = Clock.now()

        fence =
          fence
          |> Fence.verify_identity!(attrs)
          |> Fence.verify_lease_binding!()
          |> Fence.verify_lease_token!(credential)

        cond do
          not is_nil(fence.run.terminal_transition_id) ->
            Repo.rollback(:terminal_already_settled)

          not Fence.lease_live?(fence.lease.expires_at, now) ->
            # P1-08: Lease expiry observed in the run lifecycle itself expires pending approvals
            # durably even when zero Phoenix Channels are open.
            approval_events = expire_pending_approvals!(fence.room, fence.run.id)
            if fence.room && approval_events != [], do: StateVersion.bump!(fence.room.id)
            {:lease_expired, fence.room && fence.room.id, approval_events}

          true ->
            observed_room_seq = observed_room_seq!(attrs)
            expires_at = DateTime.shift(now, second: Fence.lease_ttl_seconds())
            renew_lease!(fence.run, expires_at)
            apply_progress(fence.run, observed_room_seq, now)

            {:ok,
             %{
               "run_id" => fence.run.id,
               "observed_room_seq" => observed_room_seq,
               "lease_expires_at" => DateTime.to_iso8601(expires_at)
             }}
        end
      end)

    case result do
      {:ok, {:ok, receipt}} ->
        {:ok, receipt}

      {:ok, {:lease_expired, room_id, approval_events}} ->
        if is_binary(room_id) do
          Notify.invalidate_previews(room_id, %{run_id: run_id})
          Notify.room_state(room_id)
        end

        Notify.events(approval_events)
        {:error, :lease_expired}

      {:error, reason} ->
        {:error, reason}
    end
  end

  defp observed_room_seq!(attrs) do
    value = Map.get(attrs, :observed_room_seq, Map.get(attrs, "observed_room_seq", 0))
    if is_integer(value) and value >= 0, do: value, else: 0
  end

  defp renew_lease!(run, expires_at) do
    {1, _rows} =
      Repo.update_all(
        from(l in "leases",
          where: l.run_id == type(^run.id, :binary_id) and l.claim_id == type(^run.claim_id, :binary_id)
        ),
        set: [expires_at: expires_at]
      )

    :ok
  end

  defp apply_progress(run, observed_room_seq, now) do
    %{num_rows: 1} =
      Repo.query!(
        """
        UPDATE runs
        SET advisory_progress_seq = GREATEST(advisory_progress_seq, $1), updated_at = $2
        WHERE id = $3
        """,
        [observed_room_seq, now, Ecto.UUID.dump!(run.id)]
      )

    :ok
  end

  @doc """
  Ends every non-ended Run strictly beyond `lease_expires_at + 8 minutes`.

  Called by the Oban expiry reaper. Returns the number of Runs it ended.
  """
  @spec expire_overdue_runs() :: non_neg_integer()
  def expire_overdue_runs do
    cutoff = DateTime.shift(Clock.now(), second: -Fence.terminal_grace_seconds())

    run_ids =
      Repo.all(
        from(r in "runs",
          join: l in "leases",
          on: l.run_id == r.id,
          where:
            is_nil(r.terminal_transition_id) and r.state in ^@active_states and
              l.expires_at < ^cutoff,
          order_by: [asc: r.id],
          select: r.id
        )
      )

    Enum.reduce(run_ids, 0, fn run_id, count ->
      case expire_run(UUID.string(run_id)) do
        {:ok, :expired} -> count + 1
        _other -> count
      end
    end)
  end

  @doc """
  Ends one Run strictly beyond `lease_expires_at + 8 minutes` through the same locked
  settlement boundary as terminal settlement.

  The Request is held for a human; the Run is not a Stop and occupancy stays untouched.
  """
  @spec expire_run(String.t()) ::
          {:ok, :expired | :already_settled | :not_expired} | {:error, term()}
  def expire_run(run_id) do
    result =
      Repo.transaction(fn ->
        # Canonical lock ordering: task -> room -> run -> request -> sessions -> lease.
        {_task, room} = Fence.lock_task_and_room_for_run!(run_id)
        run = Fence.lock_run!(run_id)

        if not is_nil(run.terminal_transition_id) do
          :already_settled
        else
          request = Fence.lock_request!(run.execution_request_id)
          locked_session_ids = lock_run_sessions!(run.id, "failed")
          lease = Fence.lock_lease!(run)
          deadline = DateTime.shift(lease.expires_at, second: Fence.terminal_grace_seconds())

          if not DateTime.after?(Clock.now(), deadline) do
            :not_expired
          else
            transition_id = "expire-" <> run.id
            body = canonical_terminal_body(run, transition_id, "failed")
            digest = CanonicalJson.sha256(body)

            {:accepted, _receipt, approval_events} =
              settle(room, run, request, locked_session_ids, transition_id, body, digest)

            {:expired, approval_events, room && room.id}
          end
        end
      end)

    case result do
      {:ok, :already_settled} ->
        {:ok, :already_settled}

      {:ok, :not_expired} ->
        {:ok, :not_expired}

      {:ok, {:expired, approval_events, room_id}} ->
        Notify.events(approval_events)
        Notify.invalidate_previews(room_id, %{run_id: run_id})
        Notify.room_state(room_id)
        {:ok, :expired}

      {:error, reason} ->
        {:error, reason}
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
  def record_stop_proof(switch_id, body, %Credential{kind: :instance_token, instance_id: instance_id} = credential) do
    with {:ok, switch_uuid} <- Ecto.UUID.cast(switch_id),
         true <- body["switch_id"] == switch_id,
         {:ok, preview} <- preview_switch_handoff(switch_uuid),
         :ok <- authorize_switch_instance(preview.instance_id, instance_id),
         {:ok, proof} <- normalize_switch_proof(body["stop_proof"]) do
      tx_result =
        Repo.transaction(fn ->
          worktree_uuid = preview.worktree_id
          from_run_uuid = preview.from_run_id

          room_ids =
            WriterLock.lock_scope_for_worktree!(
              instance_id,
              worktree_uuid,
              stop_proof_task_ids(switch_uuid, from_run_uuid)
            )

          Repo.one(
            from(w in "worktrees",
              where: w.id == type(^UUID.cast!(worktree_uuid), :binary_id),
              select: w.id,
              lock: "FOR UPDATE"
            )
          ) || Repo.rollback(:worktree_not_found)

          claim = WriterLock.lock!(instance_id, worktree_uuid)
          Fence.verify_instance_active!(credential)
          handoff = lock_switch_handoff!(switch_uuid)

          cond do
            is_nil(handoff) ->
              Repo.rollback(:receipt_not_found)

            UUID.string(handoff.instance_id) != instance_id ->
              Repo.rollback(:unauthorized)

            not switch_proof_matches_handoff?(proof, handoff) ->
              Repo.rollback(:stop_proof_mismatch)

            handoff.state in ["stop_proven", "completed", "aborted", "superseded"] and
                not is_nil(handoff.stop_proof) ->
              verify_switch_stop_replay!(handoff, body, proof, switch_id)
              {:replayed, replay_stop_receipt(switch_id)}

            handoff.state != "pending" ->
              Repo.rollback(:ownership_lost)

            true ->
              authorize_active_switch_claim!(claim, handoff, switch_uuid, from_run_uuid, proof)
              lock_version = claim.lock_version + 1

              case RunStops.match_stop(worktree_uuid, from_run_uuid, proof["claim_id"], proof) do
                :none ->
                  RunStops.insert_stop!(worktree_uuid, from_run_uuid, proof["claim_id"], proof, lock_version)

                  Repo.update_all(
                    from(h in "agent_switch_handoffs", where: h.id == ^handoff.id),
                    set: [
                      state: "stop_proven",
                      stop_proof: proof,
                      fidelity: body["fidelity"],
                      stop_receipt_body: body,
                      updated_at: Clock.now()
                    ]
                  )

                  WriterLock.clear_on_stop_proof!(claim)

                  {approval_events, source_room_id} = settle_switch_source!(from_run_uuid, switch_id)
                  affected_room_ids = Enum.uniq(room_ids ++ [source_room_id])
                  Enum.each(affected_room_ids, &StateVersion.bump!/1)

                  receipt = %{"kind" => "stop_proof", "id" => switch_id, "replayed" => false, "outcome" => "accepted"}
                  {:accepted, receipt, affected_room_ids, approval_events}

                _other ->
                  Repo.rollback(:idempotency_conflict)
              end
          end
        end)

      case tx_result do
        {:ok, {:accepted, receipt, room_ids, approval_events}} ->
          invalidation = %{run_id: preview.from_run_id}
          Notify.events(approval_events)
          Enum.each(room_ids, &Notify.room_state/1)
          Enum.each(room_ids, &Notify.invalidate_previews(&1, invalidation))
          {:ok, {:accepted, receipt}}

        {:ok, {:replayed, receipt}} ->
          {:ok, {:replayed, receipt}}

        {:error, reason} ->
          {:error, reason}
      end
    else
      {:error, reason} -> {:error, reason}
      _other -> {:error, :invalid_receipt}
    end
  end

  def record_stop_proof(_switch_id, _body, _credential), do: {:error, :unauthorized}

  defp preview_switch_handoff(switch_uuid) do
    row =
      Repo.one(
        from(h in "agent_switch_handoffs",
          join: r in "runs",
          on: r.id == h.from_run_id,
          where: h.switch_id == type(^switch_uuid, :binary_id),
          select: %{
            worktree_id: h.worktree_id,
            from_run_id: h.from_run_id,
            instance_id: r.instance_id
          }
        )
      )

    if row do
      {:ok,
       %{
         worktree_id: UUID.string(row.worktree_id),
         from_run_id: UUID.string(row.from_run_id),
         instance_id: UUID.string(row.instance_id)
       }}
    else
      {:error, :receipt_not_found}
    end
  end

  defp authorize_switch_instance(preview_instance_id, instance_id) do
    if preview_instance_id == instance_id, do: :ok, else: {:error, :unauthorized}
  end

  defp normalize_switch_proof(nil), do: {:error, :unproven_stop}

  defp normalize_switch_proof(proof) do
    case RunStops.normalize_proof(proof) do
      {:ok, normalized} -> {:ok, normalized}
      _ -> {:error, :unproven_stop}
    end
  end

  defp lock_switch_handoff!(switch_uuid) do
    Repo.one(
      from(h in "agent_switch_handoffs",
        join: r in "runs",
        on: r.id == h.from_run_id,
        where: h.switch_id == type(^switch_uuid, :binary_id),
        select: %{
          id: h.id,
          switch_id: h.switch_id,
          task_id: h.task_id,
          worktree_id: h.worktree_id,
          from_run_id: h.from_run_id,
          from_fence: h.from_fence,
          instance_id: r.instance_id,
          state: h.state,
          stop_proof: h.stop_proof,
          stop_receipt_body: h.stop_receipt_body
        },
        lock: "FOR UPDATE"
      )
    )
  end

  defp switch_proof_matches_handoff?(proof, handoff) do
    RunStops.proof_matches?(
      proof,
      UUID.string(handoff.from_run_id),
      handoff.from_fence["claim_id"]
    )
  end

  defp verify_switch_stop_replay!(handoff, body, proof, _switch_id) do
    stored_proof =
      case RunStops.normalize_proof(handoff.stop_proof) do
        {:ok, normalized} -> normalized
        _ -> nil
      end

    cond do
      stored_proof != proof ->
        Repo.rollback(:stop_proof_mismatch)

      not is_nil(handoff.stop_receipt_body) and
          CanonicalJson.sha256(handoff.stop_receipt_body) != CanonicalJson.sha256(body) ->
        Repo.rollback(:idempotency_conflict)

      true ->
        :ok
    end
  end

  defp replay_stop_receipt(switch_id) do
    %{"kind" => "stop_proof", "id" => switch_id, "replayed" => true, "outcome" => "replayed"}
  end

  # The accepted switch Stop commits the source Run's End in the same transaction.
  # The stored canonical TerminalTransition lets the existing terminal endpoint replay
  # the exact outcome (including after grace with an instance token).
  defp settle_switch_source!(from_run_uuid, switch_id) do
    run = Fence.lock_run!(from_run_uuid)
    request = Fence.lock_request!(run.execution_request_id)
    source_room_id = request.workroom_id

    if is_nil(run.terminal_transition_id) do
      transition_id = "switch-stop-" <> switch_id
      body = canonical_terminal_body(run, transition_id, "stopped")
      digest = CanonicalJson.sha256(body)
      now = Clock.now()

      {1, _rows} =
        Repo.update_all(
          from(r in "runs",
            where: r.id == type(^run.id, :binary_id) and is_nil(r.terminal_transition_id)
          ),
          set: [
            state: "stopped",
            terminal_transition_id: transition_id,
            terminal_body_sha256: digest,
            terminal_body: body,
            terminal_accepted_at: now,
            active_turn_id: nil,
            active_turn_steer_mode: nil,
            updated_at: now
          ]
        )

      settle_request!(request, "stopped")
      TurnReceipts.close_open_for_run!(run.id, "switched")
      room = Query.fetch_room!(source_room_id)
      {expire_pending_approvals!(room, run.id), source_room_id}
    else
      # Preserve an existing terminal. Legacy terminal rows may still have an active
      # request; settle only that projection without reopening or changing the Run.
      settle_request!(request, run.state)
      {[], source_room_id}
    end
  end

  defp canonical_terminal_body(run, transition_id, state) do
    %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "claim_id" => run.claim_id,
      "transition_id" => transition_id,
      "state" => state
    }
  end

  defp stop_proof_task_ids(switch_uuid, from_run_uuid) do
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

    (handoff_tasks ++ run_tasks)
    |> Enum.reject(&is_nil/1)
    |> Enum.map(&UUID.string/1)
    |> Enum.uniq()
    |> Enum.sort()
  end

  defp authorize_active_switch_claim!(nil, _handoff, _switch_uuid, _from_run_uuid, _stop_proof),
    do: Repo.rollback(:ownership_lost)

  defp authorize_active_switch_claim!(claim, handoff, switch_uuid, from_run_uuid, stop_proof) do
    owner_matches? =
      if is_nil(claim.owner_run_id) do
        claim.fenced_until_stop_of_run_id == from_run_uuid
      else
        claim.owner_run_id == from_run_uuid
      end

    fence_matches? =
      valid_fence?(handoff.from_fence) and
        valid_fence?(claim.owner_fence) and
        handoff.from_fence["claim_id"] == claim.owner_fence["claim_id"] and
        CanonicalJson.sha256(handoff.from_fence) == CanonicalJson.sha256(claim.owner_fence)

    proof_matches? =
      RunStops.proof_matches?(stop_proof, UUID.string(from_run_uuid), claim.owner_fence["claim_id"])

    if claim.active_switch_id == switch_uuid and owner_matches? and fence_matches? and proof_matches? do
      :ok
    else
      Repo.rollback(:ownership_lost)
    end
  end

  defp valid_fence?(%{"claim_id" => cid} = fence) when map_size(fence) == 1,
    do: WriterLock.valid_fence?(cid)

  defp valid_fence?(_fence), do: false

  @doc """
  Records an idempotent GDD stage / external-effect receipt keyed by `action_key`.

  Settlement itself lives in `Gdd.Intents.record_receipt/3`; this context keeps the
  daemon-facing entry point while the Stage Intent transition has one owner.
  """
  @spec record_effect_receipt(String.t(), map(), Credential.t()) ::
          {:ok, {:accepted | :replayed, map()}} | {:error, receipt_error()}
  defdelegate record_effect_receipt(action_key, body, credential), to: Intents, as: :record_receipt

  @doc """
  Applies a bounded run-row projection update inside the caller's transaction.

  Run lifecycle writes (turn activation, dispatch markers, observed sequence) all pass
  through here so `runs.updated_at` and the fenced write boundary stay identical.
  """
  @spec update!(String.t(), keyword()) :: :ok
  def update!(run_id, changes) do
    Repo.update_all(
      from(r in "runs", where: r.id == type(^UUID.cast!(run_id), :binary_id)),
      set: Keyword.put(changes, :updated_at, Clock.now())
    )

    :ok
  end
end
