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
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Support

  @active_states ["claimed", "running", "stopping"]
  @steer_modes ["native_mid_turn", "next_turn", "unsupported"]

  @spec start_turn(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def start_turn(run_id, credential, attrs) do
    turn_id = fetch(attrs, :turn_id, nil)
    mode = fetch(attrs, :steer_mode, "unsupported")

    cond do
      not is_binary(turn_id) or byte_size(turn_id) not in 1..256 ->
        {:error, :invalid_turn_id}

      mode not in @steer_modes ->
        {:error, :invalid_steer_mode}

      true ->
        Repo.transaction(fn ->
          room = lock_room_for_run!(run_id)
          run = Support.lock_run!(run_id)
          request = Support.lock_request_of_run!(run)
          lease = Support.lock_run_lease!(run)

          Support.authorize_run_owner!(run, credential)
          Support.authorize_fence!(run, request, lease, attrs)

          if request.workroom_id != room.id, do: Repo.rollback(:workroom_mismatch)
          authorize_epoch!(lease, fetch(attrs, :runtime_epoch, nil))
          authorize_live_lease!(lease)

          cond do
            run.state not in @active_states ->
              Repo.rollback(:run_not_active)

            run.active_turn_id == turn_id and run.active_turn_steer_mode == mode ->
              %{replayed: true, run_id: run.id, turn_id: turn_id, observed_room_seq: run.observed_room_seq}

            not is_nil(run.active_turn_id) ->
              Repo.rollback(:turn_already_active)

            true ->
              Support.update_run!(run.id,
                active_turn_id: turn_id,
                active_turn_steer_mode: mode,
                observed_room_seq: room.room_seq,
                started_room_seq: room.room_seq,
                epoch_id: room.epoch_id,
                state: "running"
              )

              %{replayed: false, run_id: run.id, turn_id: turn_id, observed_room_seq: room.room_seq}
          end
        end)
    end
  end

  @spec ack_applied(String.t(), String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def ack_applied(run_id, command_id, credential, attrs) do
    turn_id = fetch(attrs, :turn_id, nil)

    if not is_binary(turn_id) or byte_size(turn_id) not in 1..256 do
      {:error, :invalid_turn_id}
    else
      Repo.transaction(fn ->
        room = lock_room_for_run!(run_id)
        run = Support.lock_run!(run_id)
        request = Support.lock_request_of_run!(run)
        lease = Support.lock_run_lease!(run)
        Support.authorize_run_owner!(run, credential)
        Support.authorize_fence!(run, request, lease, attrs)

        if request.workroom_id != room.id, do: Repo.rollback(:workroom_mismatch)

        command = lock_command!(run.id, command_id)
        tracker = lock_tracker!(room.id, command.covered_room_seq, request.target_agent_profile)

        if command.kind != "steer", do: Repo.rollback(:not_steer_command)

        if command.state == "applied" do
          if command.applied_in_turn_id == turn_id do
            %{replayed: true, command_id: command_id, seq: run.observed_room_seq, settled: tracker.state}
          else
            Repo.rollback(:idempotency_conflict)
          end
        else
          if tracker.disposition not in ["steer", "steer_unknown"] do
            Repo.rollback(:not_steer_tracker)
          end

          Repo.update_all(
            from(c in "run_commands", where: c.id == type(^command.id, :binary_id)),
            set: [state: "applied", applied_in_turn_id: turn_id, updated_at: Support.now()]
          )

          Support.update_request!(tracker.id, state: "applied")

          {advanced, seq} =
            if run.active_turn_id == turn_id and run.state in @active_states do
              seq_m = fetch(attrs, :covered_room_seq, command.covered_room_seq)
              contiguous!(run, seq_m)
              Support.update_run!(run.id, observed_room_seq: seq_m)
              {true, seq_m}
            else
              {false, run.observed_room_seq}
            end

          %{
            replayed: false,
            command_id: command_id,
            seq: seq,
            advanced: advanced,
            settled: "applied"
          }
        end
      end)
    end
  end

  @spec resolve_unapplied(String.t(), String.t(), Credential.t(), map()) ::
          {:ok, map()} | {:error, term()}
  def resolve_unapplied(run_id, command_id, credential, attrs) do
    status = fetch(attrs, :status, nil)

    if status in ["not_applied_proven", "receipt_unknown"] do
      Repo.transaction(fn ->
        room = lock_room_for_run!(run_id)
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
              set: [state: "dispatched", updated_at: Support.now()]
            )

            Repo.update_all(
              from(e in "execution_requests", where: e.id == type(^tracker.id, :binary_id)),
              set: [disposition: "steer_unknown", state: "pending", updated_at: Support.now()]
            )

            %{replayed: false, disposition: "steer_unknown", command_state: "dispatched"}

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

  defp lock_room_for_run!(run_id) do
    case Repo.one(
           from(r in "runs",
             join: e in "execution_requests",
             on: e.id == r.execution_request_id,
             where: r.id == type(^Support.uuid!(run_id), :binary_id),
             select: e.workroom_id
           )
         ) do
      nil -> Repo.rollback(:run_not_found)
      workroom_id -> Support.lock_room!(Support.uuid_string(workroom_id))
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
      seq_m - run.observed_room_seq > 500 -> Repo.rollback(:non_contiguous_covered_seq)
      true -> :ok
    end
  end

  defp authorize_epoch!(_lease, nil), do: :ok

  defp authorize_epoch!(lease, expected) do
    if lease.runtime_epoch == expected, do: :ok, else: Repo.rollback(:ownership_lost)
  end

  defp authorize_live_lease!(nil), do: Repo.rollback(:lease_expired)

  defp authorize_live_lease!(lease) do
    if DateTime.after?(Support.now(), lease.expires_at), do: Repo.rollback(:lease_expired), else: :ok
  end

  defp fetch(map, key, default) when is_map(map) do
    Map.get(map, key, Map.get(map, Atom.to_string(key), default))
  end
end
