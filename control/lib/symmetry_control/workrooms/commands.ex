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

    with {:ok, run_uuid} <- Support.cast_uuid(run_id),
         {:ok, command_uuid} <- Support.cast_uuid(command_id),
         true <- is_integer(command_seq) and command_seq >= 1,
         true <- is_nil(outcome) or outcome in @ackable_states do
      fn ->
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
              select: %{id: c.id, kind: c.kind, state: c.state, instance_id: r.instance_id},
              lock: "FOR UPDATE"
            )
          )

        cond do
          is_nil(command) ->
            Repo.rollback(:command_not_found)

          not owns_run?(credential, run_id, Support.uuid_string(command.instance_id)) ->
            Repo.rollback(:unauthorized)

          outcome in @ackable_states ->
            if command.state in ["pending", "dispatched"] do
              Repo.update_all(
                from(c in "run_commands", where: c.id == ^command.id),
                set: [state: outcome, updated_at: Support.now()]
              )
            end

            :ok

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
