defmodule SymmetryControl.Workrooms.Driver do
  @moduledoc """
  Compare-and-set driver seat and atomic Pause & Take Over.

  Viewing a room never transfers authority. A stale `driver_revision` fails closed
  with `driver_revision_mismatch`, and both transitions append a durable
  `driver_changed` receipt in the same transaction as the mutation.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Commands
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Support

  @spec take_driver(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def take_driver(task_id, credential, attrs) do
    Support.authorize_human!(credential)
    expected_user = fetch(attrs, :expected_driver_user_id, nil)
    expected_revision = fetch(attrs, :expected_driver_revision, nil)

    if not is_integer(expected_revision) or expected_revision < 1 do
      {:error, :invalid_driver_revision}
    else
      result =
        Repo.transaction(fn ->
          task = Support.lock_task!(task_id)
          authorize_task_member!(task, credential)
          room = Support.lock_room!(room_id_for_task!(task.id))

          cond do
            task.driver_revision != expected_revision ->
              Repo.rollback(:driver_revision_mismatch)

            task.driver_user_id != expected_user ->
              Repo.rollback(:driver_revision_mismatch)

            task.driver_user_id == credential.user_id ->
              event =
                EventLog.append!(room, %{
                  kind: "driver_changed",
                  author_kind: "user",
                  author_user_id: credential.user_id,
                  payload: %{
                    "previous_driver_user_id" => task.driver_user_id,
                    "driver_user_id" => credential.user_id,
                    "driver_revision" => task.driver_revision,
                    "mode_generation" => task.mode_generation,
                    "reason" => "already_driver"
                  }
                })

              %{driver_revision: task.driver_revision, event: event, replayed: true}

            true ->
              Repo.update_all(
                from(t in "tasks", where: t.id == type(^task.id, :binary_id)),
                set: [
                  driver_user_id: Ecto.UUID.dump!(credential.user_id),
                  driver_revision: task.driver_revision + 1,
                  updated_at: Support.now()
                ]
              )

              event =
                EventLog.append!(room, %{
                  kind: "driver_changed",
                  author_kind: "user",
                  author_user_id: credential.user_id,
                  payload: %{
                    "previous_driver_user_id" => task.driver_user_id,
                    "driver_user_id" => credential.user_id,
                    "driver_revision" => task.driver_revision + 1,
                    "mode_generation" => task.mode_generation,
                    "reason" => "take_driver"
                  }
                })

              %{driver_revision: task.driver_revision + 1, event: event, replayed: false}
          end
        end)

      with {:ok, receipt} <- result do
        EventLog.broadcast(receipt.event)
        {:ok, detail(receipt)}
      end
    end
  end

  @spec pause_take_over(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def pause_take_over(task_id, credential, attrs) do
    Support.authorize_human!(credential)
    expected_driver = fetch(attrs, :expected_driver_revision, nil)
    expected_mode = fetch(attrs, :expected_mode_generation, nil)

    if not is_integer(expected_driver) or not is_integer(expected_mode) do
      {:error, :invalid_revision}
    else
      result =
        Repo.transaction(fn ->
          task = Support.lock_task!(task_id)
          authorize_task_member!(task, credential)
          room = Support.lock_room!(room_id_for_task!(task.id))

          cond do
            task.driver_revision != expected_driver ->
              Repo.rollback(:driver_revision_mismatch)

            task.mode_generation != expected_mode ->
              Repo.rollback(:mode_generation_mismatch)

            task.execution_mode == "interactive" and task.driver_user_id == credential.user_id ->
              event =
                EventLog.append!(room, %{
                  kind: "driver_changed",
                  author_kind: "user",
                  author_user_id: credential.user_id,
                  payload: %{
                    "previous_driver_user_id" => task.driver_user_id,
                    "driver_user_id" => credential.user_id,
                    "driver_revision" => task.driver_revision,
                    "mode_generation" => task.mode_generation,
                    "reason" => "already_interactive"
                  }
                })

              %{event: event, abort_commands: [], replayed: true, mode_generation: task.mode_generation, room_id: room.id}

            true ->
              Repo.update_all(
                from(t in "tasks", where: t.id == type(^task.id, :binary_id)),
                set: [
                  execution_mode: "interactive",
                  mode_generation: task.mode_generation + 1,
                  driver_user_id: Ecto.UUID.dump!(credential.user_id),
                  driver_revision: task.driver_revision + 1,
                  updated_at: Support.now()
                ]
              )

              event =
                EventLog.append!(room, %{
                  kind: "driver_changed",
                  author_kind: "user",
                  author_user_id: credential.user_id,
                  payload: %{
                    "previous_driver_user_id" => task.driver_user_id,
                    "driver_user_id" => credential.user_id,
                    "driver_revision" => task.driver_revision + 1,
                    "mode_generation" => task.mode_generation + 1,
                    "execution_mode" => "interactive",
                    "reason" => "pause_take_over"
                  }
                })

              run_ids =
                Repo.all(
                  from(r in "runs",
                    join: e in "execution_requests",
                    on: e.id == r.execution_request_id,
                    where:
                      e.workroom_id == type(^room.id, :binary_id) and r.access_mode == "writer" and
                        r.state in ["claimed", "running", "stopping"],
                    select: r.id
                  )
                )

              commands =
                Enum.map(run_ids, fn run_id ->
                  Support.insert_command!(Support.uuid_string(run_id), "abort", payload: %{"reason" => "pause_take_over"})
                end)

              {approval_events, _seq} =
                Enum.map_reduce(run_ids, event["seq"], fn run_id, seq ->
                  events = Approvals.expire_for_run!(%{room | room_seq: seq}, Support.uuid_string(run_id))
                  {events, last_event_seq(events, seq)}
                end)

              %{
                event: event,
                abort_commands: commands,
                approval_events: List.flatten(approval_events),
                replayed: false,
                mode_generation: task.mode_generation + 1,
                room_id: room.id
              }
          end
        end)

      with {:ok, receipt} <- result do
        EventLog.broadcast(receipt.event)
        Enum.each(Map.get(receipt, :abort_commands, []), &Commands.broadcast(receipt.room_id, &1))
        Enum.each(Map.get(receipt, :approval_events, []), &EventLog.broadcast/1)
        {:ok, detail(receipt)}
      end
    end
  end

  @spec authorize_task_member!(map(), Credential.t()) :: :ok
  def authorize_task_member!(task, %Credential{user_id: user_id}) when is_binary(user_id) do
    team_id =
      Repo.one(
        from(p in "projects",
          where: p.id == type(^task.project_id, :binary_id),
          select: p.team_id
        )
      )

    user_team =
      Repo.one(
        from(u in "users",
          where: u.id == type(^Support.uuid!(user_id), :binary_id),
          select: u.team_id
        )
      )

    if is_nil(team_id) or team_id != user_team, do: Repo.rollback(:unauthorized), else: :ok
  end

  def authorize_task_member!(_task, _credential), do: Repo.rollback(:unauthorized)

  defp room_id_for_task!(task_id) do
    uuid = Support.uuid!(task_id)

    case Repo.one(from(w in "workrooms", where: w.task_id == type(^uuid, :binary_id), select: w.id)) do
      nil -> Repo.rollback(:workroom_not_found)
      id -> Support.uuid_string(id)
    end
  end

  defp detail(receipt) do
    %{
      driver_revision: Map.get(receipt, :driver_revision) || get_in(receipt.event, ["payload", "driver_revision"]),
      event: receipt.event,
      event_seq: receipt.event["seq"],
      replayed: receipt.replayed,
      abort_commands: Map.get(receipt, :abort_commands, []),
      mode_generation: Map.get(receipt, :mode_generation)
    }
  end

  defp last_event_seq([], fallback), do: fallback
  defp last_event_seq(events, _fallback), do: List.last(events)["seq"]

  defp fetch(map, key, default) when is_map(map) do
    Map.get(map, key, Map.get(map, Atom.to_string(key), default))
  end
end
