defmodule SymmetryControl.Runs do
  @moduledoc """
  Fenced run progress, turn projections and bounded late-terminal settlement.

  Every terminal decision and progress write happens inside one transaction that locks the
  authoritative `runs` row and re-reads `execution_requests.current_generation` plus the
  current lease. A superseded generation, a replaced claim, a settled run, and an expired
  live lease therefore fail closed instead of writing through stale data loaded earlier.

  A new terminal transition is accepted within `lease_expires_at + 8 minutes`; an exact
  stored `(run_id, transition_id)` plus RFC 8785 canonical body replay stays idempotent
  forever, including after a daemon restart that presents only its durable
  `instance_token`.

  A live, non-ended Run renews its lease through `record_progress/3`; the Oban expiry
  reaper ends non-ended Runs strictly after `lease_expires_at + 8 minutes` without
  reviving leases, reopening Runs, or releasing writer occupancy.

  The Run state machine is `claimed` (admission), `running` (`activate_turn!/2`), then
  `stopping` and the terminal states, both owned by `SymmetryControl.Execution.RunEnd`.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Execution.Fence.Lease
  alias SymmetryControl.Execution.RunEnd
  alias SymmetryControl.Gdd.Intents
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs.Run
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.StateVersion
  alias SymmetryControl.Worktrees.Occupancy
  alias SymmetryControl.Worktrees.StopProof

  @active_states Run.active_states()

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
        case Fence.lock_terminal!(run_id, credential, transition_id, body) do
          {:replay, %{room: room, run: run}} ->
            {status, r} = replay(run, digest)
            {status, r, [], room.id}

          {:settle, fence} ->
            ended = end_run!(fence, {:settle, transition_id, body})
            {:accepted, receipt(ended.run, false), ended.approval_events, fence.room.id}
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

  defp end_run!(fence, cause) do
    ended = RunEnd.end!(fence, cause)
    Enum.each(ended.rooms, &StateVersion.bump!/1)
    ended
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
        fence = Fence.lock_holder!(run_id, credential, attrs)
        now = Clock.now()

        cond do
          not is_nil(fence.run.terminal_transition_id) ->
            Repo.rollback(:terminal_already_settled)

          not Lease.lease_live?(fence.lease.expires_at, now) ->
            # P1-08: Lease expiry observed in the run lifecycle itself expires pending approvals
            # durably even when zero Phoenix Channels are open.
            approval_events = Approvals.expire_for_run!(fence.room, fence.run.id)
            if approval_events != [], do: StateVersion.bump!(fence.room.id)
            {:lease_expired, fence.room.id, approval_events}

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
        Notify.invalidate_previews(room_id, %{run_id: run_id})
        Notify.room_state(room_id)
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
  Ends one Run strictly beyond `lease_expires_at + 8 minutes` under the same locks as
  terminal settlement.

  The Request is held for a human; the Run is not a Stop and occupancy stays untouched.
  """
  @spec expire_run(String.t()) ::
          {:ok, :expired | :already_settled | :not_expired} | {:error, term()}
  def expire_run(run_id) do
    result =
      Repo.transaction(fn ->
        case Fence.lock_expiry!(run_id) do
          {:overdue, fence} ->
            ended = end_run!(fence, :expire)
            {:expired, ended.approval_events, fence.room.id}

          untouched ->
            untouched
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
            Occupancy.lock_scope!(
              instance_id,
              worktree_uuid,
              stop_proof_task_ids(switch_uuid, from_run_uuid)
            )

          Occupancy.lock_worktree!(instance_id, worktree_uuid)

          claim = Occupancy.lock!(instance_id, worktree_uuid)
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
              verify_switch_stop_replay!(handoff, body, proof)
              {:replayed, replay_stop_receipt(switch_id)}

            handoff.state != "pending" ->
              Repo.rollback(:ownership_lost)

            true ->
              Occupancy.release!(
                {:switch_stop,
                 %{
                   claim: claim,
                   switch_id: switch_uuid,
                   run_id: from_run_uuid,
                   from_fence: handoff.from_fence,
                   proof: proof
                 }}
              )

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

              # The accepted switch Stop commits the source Run's End in the same transaction.
              ended = end_switch_source!(from_run_uuid, switch_id)
              # The handoff itself changed, so the source room is bumped even when the End was a replay.
              affected_room_ids = Enum.uniq(room_ids ++ [ended.room.id])
              Enum.each(affected_room_ids, &StateVersion.bump!/1)

              receipt = %{"kind" => "stop_proof", "id" => switch_id, "replayed" => false, "outcome" => "accepted"}
              {:accepted, receipt, affected_room_ids, ended.approval_events}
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
    case StopProof.normalize(proof) do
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
    StopProof.matches?(
      proof,
      UUID.string(handoff.from_run_id),
      handoff.from_fence["claim_id"]
    )
  end

  defp verify_switch_stop_replay!(handoff, body, proof) do
    stored_proof =
      case StopProof.normalize(handoff.stop_proof) do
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

  defp end_switch_source!(from_run_uuid, switch_id) do
    fence = Fence.lock_execution!(from_run_uuid)
    room = Query.fetch_room!(fence.request.workroom_id)
    RunEnd.end!(%{fence | room: room}, {:switch, switch_id})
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

  @doc """
  Records an idempotent GDD stage / external-effect receipt keyed by `action_key`.

  Settlement itself lives in `Gdd.Intents.record_receipt/3`; this context keeps the
  daemon-facing entry point while the Stage Intent transition has one owner.
  """
  @spec record_effect_receipt(String.t(), map(), Credential.t()) ::
          {:ok, {:accepted | :replayed, map()}} | {:error, receipt_error()}
  defdelegate record_effect_receipt(action_key, body, credential), to: Intents, as: :record_receipt

  @doc """
  Makes `turn_id` the active turn of a startable Run and moves it to `running`.

  `turn` carries the verified seed cut (`seed_room_seq`, `seed_sha256`), the causal
  `epoch_id` and the `steer_mode`. The caller holds the Run lock.
  """
  @spec activate_turn!(String.t(), map()) :: :ok
  def activate_turn!(run_id, %{turn_id: turn_id, seed_room_seq: seed_room_seq} = turn) do
    {1, _rows} =
      Repo.update_all(
        from(r in "runs",
          where: r.id == type(^UUID.cast!(run_id), :binary_id) and r.state in ["claimed", "running"]
        ),
        set: [
          state: "running",
          active_turn_id: turn_id,
          active_turn_steer_mode: turn.steer_mode,
          seed_room_seq: seed_room_seq,
          seed_sha256: turn.seed_sha256,
          observed_room_seq: seed_room_seq,
          started_room_seq: seed_room_seq,
          dispatched_turn_id: nil,
          dispatched_redaction_version: nil,
          epoch_id: turn.epoch_id,
          updated_at: Clock.now()
        ]
      )

    :ok
  end

  @doc "Clears the active turn after its reply or Held Draft. The Run state is unchanged."
  @spec close_turn!(String.t(), String.t(), String.t() | nil) :: :ok
  def close_turn!(run_id, turn_id, observed_native_session_id) do
    project!(run_id,
      active_turn_id: nil,
      active_turn_steer_mode: nil,
      last_turn_id: turn_id,
      observed_native_session_id: observed_native_session_id
    )
  end

  @doc "Advances the Run's authoritative observed room sequence."
  @spec advance_observed_seq!(String.t(), non_neg_integer()) :: :ok
  def advance_observed_seq!(run_id, seq), do: project!(run_id, observed_room_seq: seq)

  defp project!(run_id, changes) do
    Repo.update_all(
      from(r in "runs", where: r.id == type(^UUID.cast!(run_id), :binary_id)),
      set: Keyword.put(changes, :updated_at, Clock.now())
    )

    :ok
  end
end
