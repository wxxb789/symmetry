defmodule SymmetryControl.Workrooms.Commands do
  @moduledoc """
  Supervisory command delivery hints and acknowledgement.

  PostgreSQL `run_commands` stays authoritative; the workroom channel push is a
  wakeup hint. Rejoining daemon sockets receive every unapplied command again, and
  acknowledgements are idempotent by `(run_id, command_seq, command_id)`.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Support

  @deliverable_states ["pending", "dispatched"]
  @ackable_states ["applied", "rejected", "unknown"]

  @spec broadcast(String.t(), map()) :: :ok
  def broadcast(workroom_id, command) do
    SymmetryControlWeb.Endpoint.broadcast(
      "workroom:" <> workroom_id,
      "run:command",
      %{
        run_id: command.run_id,
        id: command.id,
        command_seq: command.command_seq,
        kind: command.kind,
        covered_room_seq: command.covered_room_seq,
        payload: command.payload || %{}
      }
    )
  end

  @spec pending(String.t(), Credential.t()) :: [map()]
  def pending(workroom_id, credential) do
    base =
      from(c in "run_commands",
        join: r in "runs",
        on: r.id == c.run_id,
        join: e in "execution_requests",
        on: e.id == r.execution_request_id,
        where:
          e.workroom_id == type(^Support.uuid!(workroom_id), :binary_id) and
            c.state in ^@deliverable_states,
        order_by: [asc: c.command_seq],
        select: %{
          id: c.id,
          run_id: c.run_id,
          command_seq: c.command_seq,
          kind: c.kind,
          covered_room_seq: c.covered_room_seq,
          payload: c.payload
        }
      )

    base
    |> scope(credential)
    |> Repo.all()
    |> Enum.map(fn command ->
      %{
        run_id: Support.uuid_string(command.run_id),
        id: Support.uuid_string(command.id),
        command_seq: command.command_seq,
        kind: command.kind,
        covered_room_seq: command.covered_room_seq,
        payload: command.payload || %{}
      }
    end)
  end

  @spec acknowledge(String.t(), Credential.t(), map()) :: :ok | {:error, term()}
  def acknowledge(workroom_id, credential, attrs) do
    run_id = Support.attr(attrs, :run_id)
    command_id = Support.attr(attrs, :command_id)
    command_seq = Support.attr(attrs, :command_seq)
    outcome = Support.attr(attrs, :outcome)
    applied_in_turn_id = Support.attr(attrs, :applied_in_turn_id) || Support.attr(attrs, :turn_id)

    with {:ok, run_uuid} <- Support.cast_uuid(run_id),
         {:ok, command_uuid} <- Support.cast_uuid(command_id),
         true <- is_integer(command_seq) and command_seq >= 1,
         true <- is_nil(outcome) or outcome in @ackable_states do
      fn ->
        # Canonical lock ordering: task -> room -> run -> command -> tracker (New P2).
        {_task, room} = Support.lock_task_and_room!(workroom_id)
        run = Support.lock_run!(run_id)

        command =
          Repo.one(
            from(c in "run_commands",
              join: r in "runs",
              on: r.id == c.run_id,
              join: e in "execution_requests",
              on: e.id == r.execution_request_id,
              where:
                c.id == type(^command_uuid, :binary_id) and c.run_id == type(^run_uuid, :binary_id) and
                  c.command_seq == ^command_seq and
                  e.workroom_id == type(^Support.uuid!(workroom_id), :binary_id),
              select: %{
                id: c.id,
                kind: c.kind,
                state: c.state,
                covered_room_seq: c.covered_room_seq,
                target_turn_id: c.target_turn_id,
                applied_in_turn_id: c.applied_in_turn_id,
                instance_id: r.instance_id,
                target_agent_profile: e.target_agent_profile
              },
              lock: "FOR UPDATE"
            )
          )

        cond do
          is_nil(command) ->
            Repo.rollback(:command_not_found)

          not owns_run?(credential, run_id, Support.uuid_string(command.instance_id)) ->
            Repo.rollback(:unauthorized)

          outcome in @ackable_states ->
            settle_command_outcome!(room, run, command, outcome, applied_in_turn_id)

          command.state == "pending" ->
            Repo.update_all(
              from(c in "run_commands", where: c.id == ^command.id),
              set: [state: "dispatched", updated_at: Support.now()]
            )

            :ok

          true ->
            :ok
        end
      end
      |> Repo.transaction()
      |> case do
        {:ok, :ok} -> :ok
        {:error, reason} -> {:error, reason}
      end
    else
      _other -> {:error, :invalid_command}
    end
  end

  # P1-03 & P1-07: One verified steer-settlement policy matching Steering.ack_applied/4.
  # NEVER substitute command.target_turn_id or run.active_turn_id for daemon-reported
  # applied_in_turn_id, and NEVER accept `applied` unless the reported turn matches the
  # intended target_turn_id AND is either the live active turn or the verified last_turn_id.
  defp settle_command_outcome!(room, run, %{kind: "steer"} = command, outcome, applied_in_turn_id) do
    tracker =
      Repo.one(
        from(e in "execution_requests",
          where:
            e.workroom_id == type(^room.id, :binary_id) and
              e.cause_event_seq == ^command.covered_room_seq and
              e.target_agent_profile == ^command.target_agent_profile and
              e.disposition in ["steer", "steer_unknown", "wake"],
          order_by: [desc: e.inserted_at],
          limit: 1,
          select: %{id: e.id, disposition: e.disposition, state: e.state},
          lock: "FOR UPDATE"
        )
      )

    case outcome do
      "applied" ->
        turn_active? = run.active_turn_id == applied_in_turn_id and run.state in ["claimed", "running", "stopping"]
        historical_turn? = is_nil(run.active_turn_id) and run.last_turn_id == applied_in_turn_id

        cond do
          not is_binary(applied_in_turn_id) or byte_size(applied_in_turn_id) not in 1..256 ->
            Repo.rollback(:invalid_turn_id)

          is_binary(command.target_turn_id) and command.target_turn_id != "" and
              command.target_turn_id != applied_in_turn_id ->
            Repo.rollback(:turn_mismatch)

          not turn_active? and not historical_turn? ->
            Repo.rollback(:turn_mismatch)

          command.state == "applied" ->
            if command.applied_in_turn_id == applied_in_turn_id, do: :ok, else: Repo.rollback(:idempotency_conflict)

          command.state in ["pending", "dispatched", "unknown"] ->
            if tracker && tracker.disposition not in ["steer", "steer_unknown"] do
              Repo.rollback(:not_steer_tracker)
            end

            if turn_active? and command.covered_room_seq != run.observed_room_seq + 1 do
              Repo.rollback(:non_contiguous_covered_seq)
            end

            Repo.update_all(
              from(c in "run_commands", where: c.id == ^command.id),
              set: [state: "applied", applied_in_turn_id: applied_in_turn_id, updated_at: Support.now()]
            )

            if tracker do
              Repo.update_all(
                from(e in "execution_requests", where: e.id == ^tracker.id),
                set: [state: "applied", updated_at: Support.now()]
              )
            end

            if turn_active? do
              Support.update_run!(run.id, observed_room_seq: command.covered_room_seq)
            end

            :ok

          true ->
            Repo.rollback(:idempotency_conflict)
        end

      "unknown" ->
        if command.state in ["pending", "dispatched"] do
          Repo.update_all(
            from(c in "run_commands", where: c.id == ^command.id),
            set: [state: "unknown", updated_at: Support.now()]
          )

          if tracker && tracker.disposition == "steer" do
            Repo.update_all(
              from(e in "execution_requests", where: e.id == ^tracker.id),
              set: [disposition: "steer_unknown", state: "pending", updated_at: Support.now()]
            )
          end
        end

        :ok

      "rejected" ->
        if command.state in ["pending", "dispatched"] do
          Repo.update_all(
            from(c in "run_commands", where: c.id == ^command.id),
            set: [state: "rejected", updated_at: Support.now()]
          )

          if tracker && tracker.disposition == "steer" do
            Repo.update_all(
              from(e in "execution_requests", where: e.id == ^tracker.id),
              set: [disposition: "wake", state: "pending", updated_at: Support.now()]
            )
          end
        end

        :ok
    end
  end

  defp settle_command_outcome!(_room, _run, command, outcome, turn_id) do
    if command.state in ["pending", "dispatched"] do
      updates =
        if outcome == "applied" and is_binary(turn_id) and turn_id != "" do
          [state: outcome, applied_in_turn_id: turn_id, updated_at: Support.now()]
        else
          [state: outcome, updated_at: Support.now()]
        end

      Repo.update_all(from(c in "run_commands", where: c.id == ^command.id), set: updates)
    end

    :ok
  end

  defp scope(query, %Credential{kind: :instance_token, instance_id: instance_id}) do
    where(query, [c, r, _e], r.instance_id == type(^instance_id, :binary_id))
  end

  defp scope(query, %Credential{kind: :run_token, id: run_id}) do
    where(query, [c, _r, _e], c.run_id == type(^run_id, :binary_id))
  end

  defp scope(query, _credential), do: where(query, [c, _r, _e], false)

  defp owns_run?(%Credential{kind: :instance_token, instance_id: instance_id}, _run_id, run_instance) do
    instance_id == run_instance
  end

  defp owns_run?(%Credential{kind: :run_token, id: run_id}, run_id, _run_instance), do: true
  defp owns_run?(_credential, _run_id, _run_instance), do: false
end
