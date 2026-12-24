defmodule SymmetryControl.Workrooms.Driver do
  @moduledoc """
  Compare-and-set driver seat and atomic Pause & Take Over.

  Viewing a room never transfers authority. A stale `driver_revision` fails closed
  with `driver_revision_mismatch`, and both transitions append a durable
  `driver_changed` receipt in the same transaction as the mutation.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Clock
  alias SymmetryControl.Gdd
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.RoomAccess
  alias SymmetryControl.Workrooms.StateVersion
  alias SymmetryControl.Worktrees.RunStops
  alias SymmetryControl.Worktrees.WriterLock

  @spec take_driver(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def take_driver(task_id, credential, attrs) do
    if credential.kind == :user_session do
      expected_user = Params.get(attrs, :expected_driver_user_id)
      expected_revision = Params.get(attrs, :expected_driver_revision)

      if not is_integer(expected_revision) or expected_revision < 1 do
        {:error, :invalid_driver_revision}
      else
        cmd_attrs = %{
          client_command_id: Params.get(attrs, :client_command_id),
          digest: %{
            "task_id" => task_id,
            "expected_driver_user_id" => expected_user,
            "expected_driver_revision" => expected_revision
          }
        }

        {:task, task_id}
        |> Command.run(
          credential,
          "take_driver",
          cmd_attrs,
          fn ctx -> authorize_task_member!(ctx.task, credential) end,
          fn ctx -> apply_take_driver(ctx.task, ctx.room, credential, expected_user, expected_revision) end
        )
        |> case do
          {:ok, stored} -> {:ok, detail(stored)}
          {:error, reason} -> {:error, reason}
        end
      end
    else
      {:error, :unauthorized_credential_class}
    end
  end

  defp apply_take_driver(task, room, credential, expected_user, expected_revision) do
    cond do
      task.driver_revision != expected_revision or task.driver_user_id != expected_user ->
        Repo.rollback(:driver_revision_mismatch)

      task.driver_user_id == credential.user_id ->
        stored = %{
          "driver_revision" => task.driver_revision,
          "event" => nil,
          "event_seq" => room.room_seq
        }

        {:replay_store, stored, stored, []}

      true ->
        next_revision = task.driver_revision + 1

        Repo.update_all(
          from(t in "tasks", where: t.id == type(^task.id, :binary_id)),
          set: [
            driver_user_id: Ecto.UUID.dump!(credential.user_id),
            driver_revision: next_revision,
            updated_at: Clock.now()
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
              "driver_revision" => next_revision,
              "mode_generation" => task.mode_generation,
              "reason" => "take_driver"
            }
          })

        StateVersion.bump!(room.id)

        {%{"driver_revision" => next_revision, "event" => event, "event_seq" => event["seq"]},
         [{:event, event}, {:room_state, room.id}]}
    end
  end

  @spec pause_take_over(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def pause_take_over(task_id, credential, attrs) do
    if credential.kind == :user_session do
      expected_driver = Params.get(attrs, :expected_driver_revision)
      expected_mode = Params.get(attrs, :expected_mode_generation)

      if not is_integer(expected_driver) or not is_integer(expected_mode) do
        {:error, :invalid_revision}
      else
        cmd_attrs = %{
          client_command_id: Params.get(attrs, :client_command_id),
          digest: %{
            "task_id" => task_id,
            "expected_driver_revision" => expected_driver,
            "expected_mode_generation" => expected_mode
          }
        }

        {:task, task_id}
        |> Command.run(
          credential,
          "pause_take_over",
          cmd_attrs,
          fn ctx -> authorize_task_member!(ctx.task, credential) end,
          fn ctx -> apply_pause_take_over(ctx.task, ctx.room, credential, expected_driver, expected_mode) end,
          lock_worktree_scope: true
        )
        |> case do
          {:ok, stored} -> {:ok, detail(stored)}
          {:error, reason} -> {:error, reason}
        end
      end
    else
      {:error, :unauthorized_credential_class}
    end
  end

  defp apply_pause_take_over(task, room, credential, expected_driver, expected_mode) do
    cond do
      task.driver_revision != expected_driver ->
        Repo.rollback(:driver_revision_mismatch)

      task.mode_generation != expected_mode ->
        Repo.rollback(:mode_generation_mismatch)

      task.execution_mode == "interactive" and task.driver_user_id == credential.user_id ->
        stored = %{
          "driver_revision" => task.driver_revision,
          "mode_generation" => task.mode_generation,
          "event" => nil,
          "event_seq" => room.room_seq,
          "fenced_effects" => [],
          "pausing" => RunStops.pause_blocked?(task)
        }

        {:replay_store, stored, stored, []}

      true ->
        run_ids =
          Repo.all(
            from(r in "runs",
              join: e in "execution_requests",
              on: e.id == r.execution_request_id,
              where:
                e.workroom_id == type(^room.id, :binary_id) and r.access_mode == "writer" and
                  r.state in ["claimed", "running", "stopping"],
              order_by: [desc: r.inserted_at],
              select: r.id
            )
          )

        active_writer_run_ids = Enum.map(run_ids, &UUID.string/1)

        {pausing_run_id, pausing_launch_id} =
          if RunStops.pause_blocked?(task) do
            {task.pausing_until_stop_of_run_id, task.pausing_until_stop_of_launch_id}
          else
            WriterLock.pause_target!(task.host_instance_id, task.worktree_id, active_writer_run_ids)
          end

        next_mode = task.mode_generation + 1
        next_revision = task.driver_revision + 1

        Repo.update_all(
          from(t in "tasks", where: t.id == type(^task.id, :binary_id)),
          set: [
            execution_mode: "interactive",
            mode_generation: next_mode,
            driver_user_id: Ecto.UUID.dump!(credential.user_id),
            driver_revision: next_revision,
            pausing_until_stop_of_run_id: UUID.dump(pausing_run_id),
            pausing_until_stop_of_launch_id: pausing_launch_id,
            updated_at: Clock.now()
          ]
        )

        Repo.update_all(
          from(e in "execution_requests",
            where:
              e.workroom_id == type(^room.id, :binary_id) and e.disposition == "stage" and
                e.state == "pending"
          ),
          set: [state: "superseded", updated_at: Clock.now()]
        )

        fenced_effects = Gdd.fence_generation!(task.id, next_mode)

        event =
          EventLog.append!(room, %{
            kind: "driver_changed",
            author_kind: "user",
            author_user_id: credential.user_id,
            payload: %{
              "previous_driver_user_id" => task.driver_user_id,
              "driver_user_id" => credential.user_id,
              "driver_revision" => next_revision,
              "mode_generation" => next_mode,
              "execution_mode" => "interactive",
              "reason" => "pause_take_over"
            }
          })

        commands =
          Enum.map(run_ids, fn run_id ->
            Repo.update_all(
              from(r in "runs", where: r.id == ^run_id and r.state in ["claimed", "running"]),
              set: [state: "stopping", updated_at: Clock.now()]
            )

            Command.insert_run_command!(UUID.string(run_id), "abort", payload: %{"reason" => "pause_take_over"})
          end)

        {approval_events, _seq} =
          Enum.map_reduce(run_ids, event["seq"], fn run_id, seq ->
            events = Approvals.expire_for_run!(%{room | room_seq: seq}, UUID.string(run_id))
            {events, last_event_seq(events, seq)}
          end)

        compact_fenced = compact_fenced_effects(fenced_effects)
        pausing? = not is_nil(pausing_run_id)
        StateVersion.bump!(room.id)

        stored = %{
          "driver_revision" => next_revision,
          "mode_generation" => next_mode,
          "event" => event,
          "event_seq" => event["seq"],
          "fenced_effects" => compact_fenced,
          "pausing" => pausing?
        }

        notifications =
          [{:event, event}, {:events, List.flatten(approval_events)}] ++
            Enum.map(commands, &{:run_command, room.id, &1}) ++
            [{:room_state, room.id}]

        {:store, stored, Map.put(stored, "abort_commands", commands), notifications}
    end
  end

  @spec authorize_task_member!(map(), Credential.t()) :: :ok
  def authorize_task_member!(task, %Credential{user_id: user_id}) when is_binary(user_id) do
    if RoomAccess.project_member?(task.project_id, user_id), do: :ok, else: Repo.rollback(:unauthorized)
  end

  def authorize_task_member!(_task, _credential), do: Repo.rollback(:unauthorized)

  @doc "Requires the credential's user to hold the task driver seat (no seat means unrestricted)."
  @spec authorize_driver!(map() | nil, Credential.t()) :: :ok
  def authorize_driver!(nil, _credential), do: :ok

  def authorize_driver!(%{driver_user_id: driver_user_id}, %Credential{user_id: user_id}) do
    if driver_user_id == user_id, do: :ok, else: Repo.rollback(:driver_required)
  end

  defp detail(stored) do
    event = stored["event"]

    %{
      driver_revision:
        stored["driver_revision"] ||
          (event && get_in(event, ["payload", "driver_revision"])),
      event: event,
      event_seq: stored["event_seq"] || (event && event["seq"]),
      replayed: stored["replayed"] == true,
      abort_commands: stored["abort_commands"] || [],
      mode_generation: stored["mode_generation"],
      fenced_effects: stored["fenced_effects"] || [],
      pausing: stored["pausing"] == true
    }
  end

  defp compact_fenced_effects(effects) when is_list(effects) do
    Enum.map(effects, fn effect ->
      Map.new(effect, fn {k, v} -> {to_string(k), v} end)
    end)
  end

  defp last_event_seq([], fallback), do: fallback
  defp last_event_seq(events, _fallback), do: List.last(events)["seq"]
end
