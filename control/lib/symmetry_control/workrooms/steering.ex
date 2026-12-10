defmodule SymmetryControl.Workrooms.Steering do
  @moduledoc """
  Turn-bound steer application receipts and the single bounded `steer -> wake` fallback.

  `observed_room_seq` advances only from a durable application receipt whose
  `(run_id, turn_id, command_id)` matches the active native turn. A late replay after
  the turn settled records the receipt without reopening or waking it. Missing ACK
  holds `steer_unknown`; only proven non-application converts to one runnable `wake`.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Support

  @active_states ["claimed", "running", "stopping"]
  @steer_modes ["native_mid_turn", "next_turn", "unsupported"]

  @spec start_turn(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def start_turn(run_id, credential, attrs) do
    turn_id = Support.attr(attrs, :turn_id)
    mode = Support.attr(attrs, :steer_mode, "unsupported")
    requested_seed_seq = Support.attr(attrs, :seed_room_seq)
    seed_receipt = Support.attr(attrs, :seed_receipt)
    requested_redaction_version = Support.attr(attrs, :redaction_version)
    dispatch_only? = Support.attr(attrs, :dispatch_only) == true

    cond do
      not is_binary(turn_id) or byte_size(turn_id) not in 1..256 ->
        {:error, :invalid_turn_id}

      mode not in @steer_modes ->
        {:error, :invalid_steer_mode}

      not is_nil(requested_seed_seq) and (not is_integer(requested_seed_seq) or requested_seed_seq < 0) ->
        {:error, :invalid_seed_room_seq}

      not is_nil(seed_receipt) and not valid_seed_receipt_shape?(seed_receipt) ->
        {:error, :invalid_seed_receipt}

      not is_integer(requested_redaction_version) or requested_redaction_version < 0 ->
        {:error, :stale_redaction_version}

      true ->
        tx_result =
          Repo.transaction(fn ->
            # Canonical lock ordering: task -> room -> run -> request -> lease -> claim (New P2).
            {_task, room} = Support.lock_task_and_room_for_run!(run_id)
            run = Support.lock_run!(run_id)
            request = Support.lock_request_of_run!(run)
            lease = Support.lock_run_lease!(run)

            Support.authorize_run_owner!(run, credential)
            Support.authorize_fence!(run, request, lease, attrs)

            if request.workroom_id != room.id, do: Repo.rollback(:workroom_mismatch)
            authorize_epoch!(lease, Support.attr(attrs, :runtime_epoch))

            # P1-06: Enforce authoritative Control redaction_version at StartTurn!
            # Require redaction_version bound to BOTH the admitted seed's redaction_version
            # AND the room's current redaction_version so a quarantine after admission
            # or a mismatched caller version fails closed with :stale_redaction_version!
            admitted_rv = Map.get(run, :seed_redaction_version, 0)

            if requested_redaction_version != room.redaction_version or
                 (run.state == "claimed" and requested_redaction_version != admitted_rv) do
              Repo.rollback(:stale_redaction_version)
            end

            # P1-06: If dispatch authorization already committed an irreversible dispatch
            # boundary for this turn, a subsequent quarantine MUST reject StartTurn!
            # Writer runs must own the physical worktree claim (and not be switch-fenced)
            # when a task worktree is bound.
            if request.access_mode == "writer" and not is_nil(room.task_id) do
              verify_writer_claim_ownership!(room.task_id, run, lease)
            end

            # P1-06: Require the exact `dispatched_turn_id == turn_id` marker (and matching
            # `dispatched_redaction_version`) on EVERY new turn activation — regardless of
            # whether `run.state` is `"claimed"` or `"running"` with `active_turn_id == nil`.
            # Only an idempotent replay of the already-active turn may proceed without a fresh marker.
            active_replay? = run.active_turn_id == turn_id and run.active_turn_steer_mode == mode

            if not dispatch_only? and not active_replay? do
              cond do
                not is_nil(run.active_turn_id) ->
                  Repo.rollback(:turn_already_active)

                is_nil(run.dispatched_turn_id) or not is_integer(run.dispatched_redaction_version) ->
                  Repo.rollback(:dispatch_required)

                run.dispatched_turn_id != turn_id ->
                  Repo.rollback(:turn_mismatch)

                run.dispatched_redaction_version != room.redaction_version or
                    requested_redaction_version != run.dispatched_redaction_version ->
                  Repo.rollback(:stale_redaction_version)

                true ->
                  :ok
              end
            end

            cond do
              run.state not in @active_states ->
                Repo.rollback(:run_not_active)

              # P1-06: Irreversible pre-launch dispatch authorization (`dispatch_only: true`).
              # Serialized under the exact same `task -> room -> run -> request -> lease -> claim`
              # row lock as `EventLog.redact!/4`: atomically transitions the run/request to
              # `dispatched` (recording `dispatched_turn_id`, `dispatched_redaction_version`,
              # `dispatched_at`) and returns the authoritative canonical seed directly from the
              # dispatch-authorized response BEFORE the daemon launches or writes seed bytes!
              dispatch_only? ->
                if not is_nil(run.active_turn_id) and run.active_turn_id != turn_id do
                  Repo.rollback(:turn_already_active)
                end

                verified_seed = verified_seed_cut!(run, room, turn_id, requested_seed_seq, seed_receipt)
                dispatched_at = Support.now()

                canonical_seed_json =
                  room
                  |> Admission.canonical_seed_for_request(request, verified_seed)
                  |> CanonicalJson.encode()

                cond do
                  run.dispatched_turn_id == turn_id and run.dispatched_redaction_version == room.redaction_version ->
                    %{
                      replayed: true,
                      authorized: true,
                      run_id: run.id,
                      turn_id: turn_id,
                      redaction_version: room.redaction_version,
                      dispatched_redaction_version: run.dispatched_redaction_version,
                      dispatched_at: run.dispatched_at && DateTime.to_iso8601(run.dispatched_at),
                      canonical_seed_json: canonical_seed_json,
                      seed_sha256: :sha256 |> :crypto.hash(canonical_seed_json) |> Base.encode16(case: :lower),
                      observed_room_seq: run.observed_room_seq
                    }

                  not is_nil(run.dispatched_turn_id) and run.dispatched_turn_id != turn_id ->
                    Repo.rollback(:turn_already_dispatched)

                  true ->
                    Support.update_run!(run.id,
                      dispatched_turn_id: turn_id,
                      dispatched_redaction_version: room.redaction_version,
                      dispatched_at: dispatched_at
                    )

                    Support.update_request!(request.id, state: "dispatched")

                    %{
                      replayed: false,
                      authorized: true,
                      run_id: run.id,
                      turn_id: turn_id,
                      redaction_version: room.redaction_version,
                      dispatched_redaction_version: room.redaction_version,
                      dispatched_at: DateTime.to_iso8601(dispatched_at),
                      canonical_seed_json: canonical_seed_json,
                      seed_sha256: :sha256 |> :crypto.hash(canonical_seed_json) |> Base.encode16(case: :lower),
                      observed_room_seq: run.observed_room_seq
                    }
                end

              run.active_turn_id == turn_id and run.active_turn_steer_mode == mode ->
                %{replayed: true, run_id: run.id, turn_id: turn_id, observed_room_seq: run.observed_room_seq}

              not is_nil(run.active_turn_id) ->
                Repo.rollback(:turn_already_active)

              true ->
                # Preserve the request's causal epoch so delayed requests never steal a newer epoch's hop budget.
                turn_epoch = if request.epoch_id > 0, do: request.epoch_id, else: room.epoch_id

                # P1-03: Never blindly stamp current room.room_seq! Bound the starting
                # observed_room_seq strictly to the verified seed cut (runs.seed_room_seq
                # recorded at admission or daemon-proved seed_room_seq <= room.room_seq).
                verified_seed = verified_seed_cut!(run, room, turn_id, requested_seed_seq, seed_receipt)

                Support.update_run!(run.id,
                  active_turn_id: turn_id,
                  active_turn_steer_mode: mode,
                  seed_room_seq: verified_seed,
                  observed_room_seq: verified_seed,
                  started_room_seq: verified_seed,
                  dispatched_turn_id: nil,
                  dispatched_redaction_version: nil,
                  epoch_id: turn_epoch,
                  state: "running"
                )

                Support.update_request!(request.id, state: "running")

                %{replayed: false, run_id: run.id, turn_id: turn_id, observed_room_seq: verified_seed, room_id: room.id}
            end
          end)

        with {:ok, receipt} <- tx_result do
          if room_id = Map.get(receipt, :room_id), do: Query.broadcast_room_state(room_id)
          {:ok, Map.delete(receipt, :room_id)}
        end
    end
  end

  @spec ack_applied(String.t(), String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def ack_applied(run_id, command_id, credential, attrs) do
    turn_id = Support.attr(attrs, :turn_id)

    if not is_binary(turn_id) or byte_size(turn_id) not in 1..256 do
      {:error, :invalid_turn_id}
    else
      Repo.transaction(fn ->
        {_task, room} = Support.lock_task_and_room_for_run!(run_id)
        run = Support.lock_run!(run_id)
        request = Support.lock_request_of_run!(run)
        lease = Support.lock_run_lease!(run)
        Support.authorize_run_owner!(run, credential)
        Support.authorize_fence!(run, request, lease, attrs)

        if request.workroom_id != room.id, do: Repo.rollback(:workroom_mismatch)

        command = lock_command!(run.id, command_id)
        tracker = lock_tracker!(room.id, command.covered_room_seq, request.target_agent_profile)

        if command.kind != "steer", do: Repo.rollback(:not_steer_command)

        caller_covered = Support.attr(attrs, :covered_room_seq)

        if not is_nil(caller_covered) and caller_covered != command.covered_room_seq do
          Repo.rollback(:covered_seq_mismatch)
        end

        # P1-03: Compare against the intended target_turn_id stored at steer dispatch!
        if is_binary(command.target_turn_id) and command.target_turn_id != "" and command.target_turn_id != turn_id do
          Repo.rollback(:turn_mismatch)
        end

        # Bind the receipt to either the currently active turn or the run's recorded historical turn.
        turn_active? = run.active_turn_id == turn_id and run.state in @active_states
        historical_turn? = is_nil(run.active_turn_id) and run.last_turn_id == turn_id

        if not turn_active? and not historical_turn? do
          Repo.rollback(:turn_mismatch)
        end

        settle_steer_applied_locked!(run, command, tracker, turn_id, turn_active?)
      end)
    end
  end

  @doc """
  Shared atomic steer settlement path used by BOTH `Steering.ack_applied/4` and
  `Commands.acknowledge/3` so steer tracker settlement and watermark advancement
  follow ONE single verified code path (P1-03).
  """
  @spec settle_steer_applied_locked!(map(), map(), map() | nil, String.t(), boolean()) :: map()
  def settle_steer_applied_locked!(run, command, tracker, turn_id, turn_active?) do
    if command.state == "applied" do
      if command.applied_in_turn_id == turn_id do
        %{
          replayed: true,
          command_id: command.id,
          seq: run.observed_room_seq,
          settled: (tracker && tracker.state) || "applied"
        }
      else
        Repo.rollback(:idempotency_conflict)
      end
    else
      if tracker && tracker.disposition not in ["steer", "steer_unknown"] do
        Repo.rollback(:not_steer_tracker)
      end

      if command.state not in ["pending", "dispatched", "unknown"] do
        Repo.rollback(:idempotency_conflict)
      end

      # First settlement while active requires contiguous watermark advancement (K + 1 == covered_room_seq).
      if turn_active? do
        contiguous!(run, command.covered_room_seq)
      end

      Repo.update_all(
        from(c in "run_commands", where: c.id == type(^command.id, :binary_id)),
        set: [state: "applied", applied_in_turn_id: turn_id, updated_at: Support.now()]
      )

      if tracker do
        Support.update_request!(tracker.id, state: "applied")
      end

      {advanced, seq} =
        if turn_active? do
          Support.update_run!(run.id, observed_room_seq: command.covered_room_seq)
          {true, command.covered_room_seq}
        else
          {false, run.observed_room_seq}
        end

      %{
        replayed: false,
        command_id: command.id,
        seq: seq,
        advanced: advanced,
        settled: "applied"
      }
    end
  end

  @spec resolve_unapplied(String.t(), String.t(), Credential.t(), map()) ::
          {:ok, map()} | {:error, term()}
  def resolve_unapplied(run_id, command_id, credential, attrs) do
    status = Support.attr(attrs, :status)

    if status in ["not_applied_proven", "receipt_unknown"] do
      Repo.transaction(fn ->
        {_task, room} = Support.lock_task_and_room_for_run!(run_id)
        run = Support.lock_run!(run_id)
        request = Support.lock_request_of_run!(run)
        lease = Support.lock_run_lease!(run)
        Support.authorize_run_owner!(run, credential)
        Support.authorize_fence!(run, request, lease, attrs)

        if request.workroom_id != room.id, do: Repo.rollback(:workroom_mismatch)

        command = lock_command!(run.id, command_id)
        tracker = lock_tracker!(room.id, command.covered_room_seq, request.target_agent_profile)

        if command.state == "applied" or tracker.state == "applied" do
          Repo.rollback(:already_applied)
        end

        case {status, tracker.disposition} do
          {"not_applied_proven", "steer"} ->
            Repo.update_all(
              from(c in "run_commands", where: c.id == type(^command.id, :binary_id)),
              set: [state: "rejected", updated_at: Support.now()]
            )

            Repo.update_all(
              from(e in "execution_requests", where: e.id == type(^tracker.id, :binary_id)),
              set: [disposition: "wake", state: "pending", updated_at: Support.now()]
            )

            %{replayed: false, disposition: "wake", command_state: "rejected"}

          {"not_applied_proven", "wake"} ->
            %{replayed: true, disposition: "wake", command_state: command.state}

          {"not_applied_proven", "steer_unknown"} ->
            Repo.rollback(:held_steer_unknown)

          {"receipt_unknown", "steer"} ->
            Repo.update_all(
              from(c in "run_commands", where: c.id == type(^command.id, :binary_id)),
              set: [state: "unknown", updated_at: Support.now()]
            )

            Repo.update_all(
              from(e in "execution_requests", where: e.id == type(^tracker.id, :binary_id)),
              set: [disposition: "steer_unknown", state: "pending", updated_at: Support.now()]
            )

            %{replayed: false, disposition: "steer_unknown", command_state: "unknown"}

          {"receipt_unknown", "steer_unknown"} ->
            %{replayed: true, disposition: "steer_unknown", command_state: command.state}

          {"receipt_unknown", "wake"} ->
            Repo.rollback(:conflicting_disposition)
        end
      end)
    else
      {:error, :invalid_status}
    end
  end

  defp lock_command!(run_id, command_id) do
    uuid = Support.uuid!(command_id)

    case Repo.one(
           from(c in "run_commands",
             where: c.id == type(^uuid, :binary_id) and c.run_id == type(^Support.uuid!(run_id), :binary_id),
             select: %{
               id: c.id,
               kind: c.kind,
               covered_room_seq: c.covered_room_seq,
               target_turn_id: c.target_turn_id,
               state: c.state,
               applied_in_turn_id: c.applied_in_turn_id
             },
             lock: "FOR UPDATE"
           )
         ) do
      nil -> Repo.rollback(:command_not_found)
      command -> Map.update!(command, :id, &Support.uuid_string/1)
    end
  end

  defp lock_tracker!(workroom_id, covered_room_seq, target) do
    case Repo.one(
           from(e in "execution_requests",
             where:
               e.workroom_id == type(^workroom_id, :binary_id) and
                 e.cause_event_seq == ^covered_room_seq and
                 e.target_agent_profile == ^target and
                 e.disposition in ["steer", "steer_unknown", "wake"],
             order_by: [desc: e.inserted_at],
             limit: 1,
             select: %{id: e.id, disposition: e.disposition, state: e.state, reconcile_attempt: e.reconcile_attempt},
             lock: "FOR UPDATE"
           )
         ) do
      nil -> Repo.rollback(:tracker_not_found)
      tracker -> Map.update!(tracker, :id, &Support.uuid_string/1)
    end
  end

  defp contiguous!(run, seq_m) do
    cond do
      not is_integer(seq_m) -> Repo.rollback(:invalid_covered_seq)
      seq_m <= run.observed_room_seq -> Repo.rollback(:non_monotonic_covered_seq)
      seq_m != run.observed_room_seq + 1 -> Repo.rollback(:non_contiguous_covered_seq)
      true -> :ok
    end
  end

  defp verify_writer_claim_ownership!(task_id, run, lease) do
    task =
      Repo.one(
        from(t in "tasks",
          where: t.id == type(^task_id, :binary_id),
          select: %{host_instance_id: t.host_instance_id, worktree_id: t.worktree_id}
        )
      )

    case task do
      %{host_instance_id: host_id, worktree_id: wt_id} when not is_nil(host_id) and not is_nil(wt_id) ->
        claim =
          Repo.one(
            from(c in "worktree_claims",
              where: c.instance_id == ^host_id and c.worktree_id == ^wt_id,
              select: %{
                owner_run_id: c.owner_run_id,
                owner_fence: c.owner_fence,
                active_switch_id: c.active_switch_id,
                fenced_until_stop_of_run_id: c.fenced_until_stop_of_run_id
              },
              lock: "FOR UPDATE"
            )
          )

        cond do
          is_nil(claim) ->
            Repo.rollback(:worktree_claim_not_owned)

          not is_nil(claim.active_switch_id) ->
            Repo.rollback(:switch_in_progress)

          not is_nil(claim.fenced_until_stop_of_run_id) ->
            Repo.rollback(:worktree_claim_not_owned)

          Support.uuid_string(claim.owner_run_id) != run.id ->
            Repo.rollback(:worktree_claim_not_owned)

          not owner_fence_matches?(claim.owner_fence, run, lease) ->
            Repo.rollback(:ownership_lost)

          true ->
            :ok
        end

      _unbound ->
        :ok
    end
  end

  defp owner_fence_matches?(%{"claim_id" => cid, "generation" => gen, "runtime_epoch" => epoch}, run, lease) do
    cid == run.claim_id and gen == run.generation and epoch == lease.runtime_epoch
  end

  defp owner_fence_matches?(_fence, _run, _lease), do: false

  defp authorize_epoch!(_lease, nil), do: :ok

  defp authorize_epoch!(lease, expected) do
    if lease.runtime_epoch == expected, do: :ok, else: Repo.rollback(:ownership_lost)
  end

  defp valid_seed_receipt_shape?(%{
         "run_id" => run_id,
         "turn_id" => turn_id,
         "seed_room_seq" => seq,
         "seed_sha256" => sha
       })
       when is_binary(run_id) and is_binary(turn_id) and is_integer(seq) and seq >= 0 and is_binary(sha) do
    Regex.match?(~r/^[0-9a-f]{64}$/, sha)
  end

  defp valid_seed_receipt_shape?(_other), do: false

  defp verified_seed_cut!(run, room, turn_id, requested_seed_seq, seed_receipt) do
    # P1-03: On an admitted ("claimed") run, require an explicit verified `seed_receipt`
    # whose `seed_sha256` equals the exact issued seed bytes digest (when recorded at admission)
    # and NEVER stamp `admitted_cut` or accept an omitted receipt!
    receipt_seq =
      case seed_receipt do
        nil ->
          nil

        %{"run_id" => r_id, "turn_id" => t_id, "seed_room_seq" => r_seq, "seed_sha256" => r_sha} ->
          if r_id != run.id or t_id != turn_id do
            Repo.rollback(:invalid_seed_receipt)
          end

          if is_binary(run.seed_sha256) and run.seed_sha256 != "" and r_sha != run.seed_sha256 do
            Repo.rollback(:invalid_seed_receipt)
          end

          if is_integer(requested_seed_seq) and requested_seed_seq != r_seq do
            Repo.rollback(:seed_cut_mismatch)
          end

          r_seq
      end

    effective_requested = receipt_seq || requested_seed_seq

    cond do
      run.state == "claimed" ->
        if is_integer(receipt_seq) do
          # When seed_receipt is explicitly supplied, validate against room.room_seq AND
          # the authoritative admitted upper bound (even when run.seed_room_seq == 0!).
          if receipt_seq > room.room_seq do
            Repo.rollback(:invalid_seed_room_seq)
          end

          if receipt_seq > run.seed_room_seq do
            Repo.rollback(:seed_cut_mismatch)
          end

          if is_binary(run.seed_sha256) and run.seed_sha256 != "" and receipt_seq != run.seed_room_seq do
            Repo.rollback(:seed_cut_mismatch)
          end

          receipt_seq
        else
          # P1-03: Omitting seed_receipt on an admitted ("claimed") run MUST fail closed!
          Repo.rollback(:seed_receipt_required)
        end

      is_integer(effective_requested) ->
        # Reject a claimed seed cut beyond the room's current sequence.
        if effective_requested > room.room_seq do
          Repo.rollback(:invalid_seed_room_seq)
        end

        # On subsequent turns of an already-running run, freshness can advance ONLY through
        # verified steer application receipts (runs.observed_room_seq) or verified seed_receipt.
        verified_floor = max(run.observed_room_seq, run.seed_room_seq)

        if effective_requested > verified_floor and verified_floor > 0 do
          Repo.rollback(:seed_cut_mismatch)
        end

        if verified_floor == 0 and run.last_turn_id != nil and effective_requested > 0 do
          Repo.rollback(:seed_cut_mismatch)
        end

        effective_requested

      true ->
        # Subsequent turns on an already-running run stay strictly at their last verified
        # observed_room_seq / seed_room_seq (never jumping ahead without a steer receipt).
        min(max(run.observed_room_seq, run.seed_room_seq), room.room_seq)
    end
  end
end
