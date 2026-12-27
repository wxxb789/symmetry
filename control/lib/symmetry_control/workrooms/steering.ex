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
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.StateVersion
  alias SymmetryControl.Workrooms.TurnReceipts
  alias SymmetryControl.Worktrees.WriterLock

  @active_states ["claimed", "running", "stopping"]
  @startable_states ["claimed", "running"]
  @steer_modes ["native_mid_turn", "next_turn", "unsupported"]
  @spec start_turn(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def start_turn(run_id, credential, attrs) do
    turn_id = Params.get(attrs, :turn_id)
    mode = Params.get(attrs, :steer_mode, "unsupported")
    requested_seed_seq = Params.get(attrs, :seed_room_seq)
    requested_redaction_version = Params.get(attrs, :redaction_version)

    cond do
      not is_binary(turn_id) or byte_size(turn_id) not in 1..256 ->
        {:error, :invalid_turn_id}

      mode not in @steer_modes ->
        {:error, :invalid_steer_mode}

      not is_nil(requested_seed_seq) and (not is_integer(requested_seed_seq) or requested_seed_seq < 0) ->
        {:error, :invalid_seed_room_seq}

      not is_integer(requested_redaction_version) or requested_redaction_version < 0 ->
        {:error, :stale_redaction_version}

      true ->
        start_digest =
          TurnReceipts.start_digest(%{
            "turn_id" => turn_id,
            "steer_mode" => mode,
            "seed_room_seq" => requested_seed_seq,
            "redaction_version" => requested_redaction_version,
            "runtime_epoch" => Params.get(attrs, :runtime_epoch),
            "claim_id" => Params.get(attrs, :claim_id),
            "generation" => Params.get(attrs, :generation)
          })

        tx_result =
          Repo.transaction(fn ->
            # Canonical lock ordering: task -> room -> run -> request -> lease -> claim.
            fence = Fence.lock_and_verify!(run_id, credential, attrs, window: :none)
            room = fence.room
            run = fence.run
            request = fence.request
            lease = fence.lease

            if request.workroom_id != room.id, do: Repo.rollback(:workroom_mismatch)

            receipt_row = TurnReceipts.lock(run.id, turn_id)

            if receipt_row && receipt_row.status == "closed" do
              Repo.rollback(:turn_closed)
            else
              # Writer runs must own the physical worktree claim (and not be switch-fenced)
              # when a task worktree is bound. A closed turn was rejected above.
              if request.access_mode == "writer" and not is_nil(room.task_id) do
                verify_writer_claim_ownership!(room.task_id, run, lease)
              end

              active_legacy_replay? =
                is_nil(receipt_row) and run.active_turn_id == turn_id and
                  run.active_turn_steer_mode == mode

              cond do
                receipt_row ->
                  if run.active_turn_id != turn_id, do: Repo.rollback(:turn_closed)
                  if run.state not in @startable_states, do: Repo.rollback(:run_not_active)
                  Fence.verify_lease_window!(fence, :live)

                  if not TurnReceipts.digest_matches?(receipt_row.start_request_sha256, start_digest) do
                    Repo.rollback(:idempotency_conflict)
                  end

                  %{
                    receipt:
                      replay_start_receipt(
                        run,
                        room,
                        request,
                        turn_id,
                        requested_redaction_version,
                        receipt_row.start_receipt
                      ),
                    room_id: nil
                  }

                is_nil(receipt_row) and run.last_turn_id == turn_id and run.active_turn_id != turn_id ->
                  Repo.rollback(:turn_closed)

                active_legacy_replay? ->
                  if run.state not in @startable_states, do: Repo.rollback(:run_not_active)
                  Fence.verify_lease_window!(fence, :live)

                  %{
                    receipt:
                      replay_start_receipt(
                        run,
                        room,
                        request,
                        turn_id,
                        requested_redaction_version,
                        nil
                      ),
                    room_id: nil
                  }

                run.state not in @startable_states ->
                  Repo.rollback(:run_not_active)

                not is_nil(run.active_turn_id) ->
                  Repo.rollback(:turn_already_active)

                requested_redaction_version != room.redaction_version or
                    (run.state == "claimed" and
                       requested_redaction_version != Map.get(run, :seed_redaction_version, 0)) ->
                  Repo.rollback(:stale_redaction_version)

                true ->
                  Fence.verify_lease_window!(fence, :live)
                  # Preserve the request's causal epoch so delayed requests never steal a newer epoch's hop budget.
                  turn_epoch = if request.epoch_id > 0, do: request.epoch_id, else: room.epoch_id

                  verified_seed = verified_seed_cut!(run, room, requested_seed_seq)
                  {canonical_seed_json, seed_sha256} = seed_payload(room, request, verified_seed)

                  if run.state == "claimed" and is_binary(run.seed_sha256) and run.seed_sha256 != "" and
                       seed_sha256 != run.seed_sha256 do
                    Repo.rollback(:invalid_seed_receipt)
                  end

                  state_version = StateVersion.bump!(room.id)

                  receipt = %{
                    replayed: false,
                    run_id: run.id,
                    turn_id: turn_id,
                    observed_room_seq: verified_seed,
                    room_seq: room.room_seq,
                    state_version: state_version,
                    redaction_version: room.redaction_version,
                    canonical_seed_json: canonical_seed_json,
                    seed_sha256: seed_sha256
                  }

                  stored_receipt = %{
                    "turn_id" => turn_id,
                    "seed_room_seq" => verified_seed,
                    "seed_sha256" => seed_sha256,
                    "redaction_version" => room.redaction_version,
                    "state_version" => state_version,
                    "room_seq" => room.room_seq,
                    "observed_room_seq" => verified_seed
                  }

                  TurnReceipts.insert_open!(run.id, turn_id, start_digest, stored_receipt)

                  Runs.update!(run.id,
                    active_turn_id: turn_id,
                    active_turn_steer_mode: mode,
                    seed_room_seq: verified_seed,
                    seed_sha256: seed_sha256,
                    observed_room_seq: verified_seed,
                    started_room_seq: verified_seed,
                    dispatched_turn_id: nil,
                    dispatched_redaction_version: nil,
                    epoch_id: turn_epoch,
                    state: "running",
                    start_turn_receipt: stored_receipt
                  )

                  Admission.update_request!(request.id, state: "running")
                  %{receipt: receipt, room_id: room.id}
              end
            end
          end)

        with {:ok, %{receipt: receipt, room_id: room_id}} <- tx_result do
          if is_binary(room_id) do
            Notify.turn_started(room_id, %{
              "run_id" => receipt.run_id,
              "turn_id" => receipt.turn_id,
              "room_seq" => receipt.room_seq,
              "state_version" => receipt.state_version,
              "redaction_version" => receipt.redaction_version
            })

            Notify.room_state(room_id)
          end

          {:ok, receipt}
        end
    end
  end

  defp replay_start_receipt(run, room, request, turn_id, requested_redaction_version, stored_override) do
    stored = stored_override || Map.get(run, :start_turn_receipt)

    case stored do
      %{"turn_id" => ^turn_id} = stored ->
        stored_redaction_version = Map.get(stored, "redaction_version")
        seed_seq = Map.get(stored, "seed_room_seq")

        cond do
          not is_integer(stored_redaction_version) or
            requested_redaction_version != room.redaction_version or
              room.redaction_version != stored_redaction_version ->
            Repo.rollback(:stale_redaction_version)

          not is_integer(seed_seq) or seed_seq < 0 ->
            Repo.rollback(:stale_redaction_version)

          true ->
            {canonical_seed_json, seed_sha256} = seed_payload(room, request, seed_seq)

            if seed_sha256 != Map.get(stored, "seed_sha256") do
              Repo.rollback(:stale_redaction_version)
            end

            %{
              replayed: true,
              run_id: run.id,
              turn_id: turn_id,
              observed_room_seq: Map.get(stored, "observed_room_seq"),
              room_seq: Map.get(stored, "room_seq"),
              state_version: Map.get(stored, "state_version"),
              redaction_version: stored_redaction_version,
              canonical_seed_json: canonical_seed_json,
              seed_sha256: seed_sha256
            }
        end

      _other ->
        Repo.rollback(:stale_redaction_version)
    end
  end

  defp seed_payload(room, request, seed_seq) do
    json = room |> Admission.canonical_seed_for_request(request, seed_seq) |> CanonicalJson.encode()
    {json, :sha256 |> :crypto.hash(json) |> Base.encode16(case: :lower)}
  end

  @spec ack_applied(String.t(), String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def ack_applied(run_id, command_id, credential, attrs) do
    turn_id = Params.get(attrs, :turn_id)

    if not is_binary(turn_id) or byte_size(turn_id) not in 1..256 do
      {:error, :invalid_turn_id}
    else
      Repo.transaction(fn ->
        fence = Fence.lock_and_verify!(run_id, credential, attrs)
        room = fence.room
        run = fence.run
        request = fence.request

        if request.workroom_id != room.id, do: Repo.rollback(:workroom_mismatch)

        command = lock_command!(run.id, command_id)
        tracker = lock_tracker!(room.id, command.covered_room_seq, request.target_agent_profile)

        if command.kind != "steer", do: Repo.rollback(:not_steer_command)

        caller_covered = Params.get(attrs, :covered_room_seq)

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

  # Only the HTTP applied receipt settles a steer. A historical receipt can
  # settle the command, but only the active turn may advance the watermark.
  @spec settle_steer_applied_locked!(map(), map(), map() | nil, String.t(), boolean()) :: map()
  defp settle_steer_applied_locked!(run, command, tracker, turn_id, turn_active?) do
    if command.state == "applied" do
      if command.applied_in_turn_id == turn_id do
        %{
          replayed: true,
          command_id: command.id,
          seq: run.observed_room_seq,
          outcome: "applied"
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
        set: [state: "applied", applied_in_turn_id: turn_id, updated_at: Clock.now()]
      )

      if tracker do
        Admission.update_request!(tracker.id, state: "applied")
      end

      {advanced, seq} =
        if turn_active? do
          Runs.update!(run.id, observed_room_seq: command.covered_room_seq)
          {true, command.covered_room_seq}
        else
          {false, run.observed_room_seq}
        end

      %{
        replayed: false,
        command_id: command.id,
        seq: seq,
        advanced: advanced,
        outcome: "applied"
      }
    end
  end

  @spec resolve_unapplied(String.t(), String.t(), Credential.t(), map()) ::
          {:ok, map()} | {:error, term()}
  def resolve_unapplied(run_id, command_id, credential, attrs) do
    status = Params.get(attrs, :status)

    if status in ["not_applied_proven", "unknown"] do
      Repo.transaction(fn ->
        fence = Fence.lock_and_verify!(run_id, credential, attrs)
        room = fence.room
        run = fence.run
        request = fence.request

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
              set: [state: "rejected", updated_at: Clock.now()]
            )

            Repo.update_all(
              from(e in "execution_requests", where: e.id == type(^tracker.id, :binary_id)),
              set: [disposition: "wake", state: "pending", updated_at: Clock.now()]
            )

            %{replayed: false, outcome: "not_applied_proven", disposition: "wake", command_state: "rejected"}

          {"not_applied_proven", "wake"} ->
            %{replayed: true, outcome: "not_applied_proven", disposition: "wake", command_state: command.state}

          {"not_applied_proven", "steer_unknown"} ->
            Repo.rollback(:held_steer_unknown)

          {"unknown", "steer"} ->
            Repo.update_all(
              from(c in "run_commands", where: c.id == type(^command.id, :binary_id)),
              set: [state: "unknown", updated_at: Clock.now()]
            )

            Repo.update_all(
              from(e in "execution_requests", where: e.id == type(^tracker.id, :binary_id)),
              set: [disposition: "steer_unknown", state: "pending", updated_at: Clock.now()]
            )

            %{replayed: false, outcome: "unknown", disposition: "steer_unknown", command_state: "unknown"}

          {"unknown", "steer_unknown"} ->
            %{replayed: true, outcome: "unknown", disposition: "steer_unknown", command_state: command.state}

          {"unknown", "wake"} ->
            Repo.rollback(:conflicting_disposition)
        end
      end)
    else
      {:error, :invalid_status}
    end
  end

  defp lock_command!(run_id, command_id) do
    uuid = UUID.cast!(command_id)

    case Repo.one(
           from(c in "run_commands",
             where: c.id == type(^uuid, :binary_id) and c.run_id == type(^UUID.cast!(run_id), :binary_id),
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
      command -> Map.update!(command, :id, &UUID.string/1)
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
      tracker -> Map.update!(tracker, :id, &UUID.string/1)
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
        claim = WriterLock.lock!(host_id, wt_id)

        cond do
          is_nil(claim) ->
            Repo.rollback(:worktree_claim_not_owned)

          not is_nil(claim.active_switch_id) ->
            Repo.rollback(:switch_in_progress)

          not is_nil(claim.fenced_until_stop_of_run_id) ->
            Repo.rollback(:worktree_claim_not_owned)

          claim.owner_run_id != run.id ->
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

  defp verified_seed_cut!(run, room, requested_seed_seq) do
    effective_requested = requested_seed_seq

    cond do
      run.state == "claimed" ->
        cut = run.seed_room_seq

        cond do
          is_integer(effective_requested) and effective_requested > room.room_seq ->
            Repo.rollback(:invalid_seed_room_seq)

          is_integer(effective_requested) and effective_requested != cut ->
            Repo.rollback(:seed_cut_mismatch)

          true ->
            cut
        end

      is_integer(effective_requested) ->
        if effective_requested > room.room_seq do
          Repo.rollback(:invalid_seed_room_seq)
        end

        verified_floor = max(run.observed_room_seq, run.seed_room_seq)

        if effective_requested > verified_floor do
          Repo.rollback(:seed_cut_mismatch)
        end

        effective_requested

      true ->
        min(max(run.observed_room_seq, run.seed_room_seq), room.room_seq)
    end
  end
end
