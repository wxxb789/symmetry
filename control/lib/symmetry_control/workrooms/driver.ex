defmodule SymmetryControl.Workrooms.Driver do
  @moduledoc """
  Compare-and-set driver seat and atomic Pause & Take Over.

  Viewing a room never transfers authority. A stale `driver_revision` fails closed
  with `driver_revision_mismatch`, and both transitions append a durable
  `driver_changed` receipt in the same transaction as the mutation.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Gdd
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Commands
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Support

  @spec take_driver(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def take_driver(task_id, credential, attrs) do
    if credential.kind == :user_session do
      expected_user = Support.attr(attrs, :expected_driver_user_id)
      expected_revision = Support.attr(attrs, :expected_driver_revision)
      client_cmd_id = Support.attr(attrs, :client_command_id)

      if not is_integer(expected_revision) or expected_revision < 1 do
        {:error, :invalid_driver_revision}
      else
        req_digest =
          CanonicalJson.sha256(%{
            "task_id" => task_id,
            "expected_driver_user_id" => expected_user,
            "expected_driver_revision" => expected_revision
          })

        result =
          Repo.transaction(fn ->
            task = Support.lock_task!(task_id)
            authorize_task_member!(task, credential)
            room = Support.lock_room!(Support.room_id_for_task!(task.id))

            case Support.lookup_mutation_receipt(room.id, credential.user_id, "take_driver", client_cmd_id, req_digest) do
              :conflict ->
                Repo.rollback(:idempotency_conflict)

              {:replay, stored} ->
                %{
                  driver_revision: stored["driver_revision"],
                  event: stored["event"],
                  event_seq: stored["event_seq"],
                  replayed: true,
                  broadcast: false
                }

              :none ->
                cond do
                  task.driver_revision != expected_revision ->
                    Repo.rollback(:driver_revision_mismatch)

                  task.driver_user_id != expected_user ->
                    Repo.rollback(:driver_revision_mismatch)

                  task.driver_user_id == credential.user_id ->
                    receipt = %{
                      driver_revision: task.driver_revision,
                      event: nil,
                      event_seq: room.room_seq,
                      replayed: true,
                      broadcast: false
                    }

                    Support.store_mutation_receipt!(
                      room.id,
                      credential.user_id,
                      "take_driver",
                      client_cmd_id,
                      req_digest,
                      %{
                        "driver_revision" => task.driver_revision,
                        "event" => nil,
                        "event_seq" => room.room_seq
                      }
                    )

                    receipt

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

                    Support.store_mutation_receipt!(
                      room.id,
                      credential.user_id,
                      "take_driver",
                      client_cmd_id,
                      req_digest,
                      %{
                        "driver_revision" => task.driver_revision + 1,
                        "event" => event,
                        "event_seq" => event["seq"]
                      }
                    )

                    %{driver_revision: task.driver_revision + 1, event: event, replayed: false, broadcast: true}
                end
            end
          end)

        with {:ok, receipt} <- result do
          if Map.get(receipt, :broadcast, false) and receipt.event, do: EventLog.broadcast(receipt.event)
          {:ok, detail(receipt)}
        end
      end
    else
      {:error, :unauthorized_credential_class}
    end
  end

  @spec pause_take_over(String.t(), Credential.t(), map()) :: {:ok, map()} | {:error, term()}
  def pause_take_over(task_id, credential, attrs) do
    if credential.kind == :user_session do
      expected_driver = Support.attr(attrs, :expected_driver_revision)
      expected_mode = Support.attr(attrs, :expected_mode_generation)
      client_cmd_id = Support.attr(attrs, :client_command_id)

      if not is_integer(expected_driver) or not is_integer(expected_mode) do
        {:error, :invalid_revision}
      else
        req_digest =
          CanonicalJson.sha256(%{
            "task_id" => task_id,
            "expected_driver_revision" => expected_driver,
            "expected_mode_generation" => expected_mode
          })

        result =
          Repo.transaction(fn ->
            task = Support.lock_task!(task_id)
            authorize_task_member!(task, credential)
            room = Support.lock_room!(Support.room_id_for_task!(task.id))

            case Support.lookup_mutation_receipt(
                   room.id,
                   credential.user_id,
                   "pause_take_over",
                   client_cmd_id,
                   req_digest
                 ) do
              :conflict ->
                Repo.rollback(:idempotency_conflict)

              {:replay, stored} ->
                %{
                  driver_revision: stored["driver_revision"],
                  mode_generation: stored["mode_generation"],
                  event: stored["event"],
                  event_seq: stored["event_seq"],
                  fenced_effects: stored["fenced_effects"] || [],
                  pausing: stored["pausing"] == true,
                  abort_commands: [],
                  approval_events: [],
                  replayed: true,
                  broadcast: false,
                  room_id: room.id
                }

              :none ->
                cond do
                  task.driver_revision != expected_driver ->
                    Repo.rollback(:driver_revision_mismatch)

                  task.mode_generation != expected_mode ->
                    Repo.rollback(:mode_generation_mismatch)

                  task.execution_mode == "interactive" and task.driver_user_id == credential.user_id ->
                    Support.store_mutation_receipt!(
                      room.id,
                      credential.user_id,
                      "pause_take_over",
                      client_cmd_id,
                      req_digest,
                      %{
                        "driver_revision" => task.driver_revision,
                        "mode_generation" => task.mode_generation,
                        "event" => nil,
                        "event_seq" => room.room_seq,
                        "fenced_effects" => [],
                        "pausing" => not is_nil(task.pausing_until_stop_of_run_id)
                      }
                    )

                    %{
                      driver_revision: task.driver_revision,
                      event: nil,
                      event_seq: room.room_seq,
                      fenced_effects: [],
                      pausing: not is_nil(task.pausing_until_stop_of_run_id),
                      abort_commands: [],
                      approval_events: [],
                      replayed: true,
                      broadcast: false,
                      mode_generation: task.mode_generation,
                      room_id: room.id
                    }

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

                    pausing_run_id = List.first(run_ids)

                    Repo.update_all(
                      from(t in "tasks", where: t.id == type(^task.id, :binary_id)),
                      set: [
                        execution_mode: "interactive",
                        mode_generation: task.mode_generation + 1,
                        driver_user_id: Ecto.UUID.dump!(credential.user_id),
                        driver_revision: task.driver_revision + 1,
                        pausing_until_stop_of_run_id: pausing_run_id,
                        updated_at: Support.now()
                      ]
                    )

                    Repo.update_all(
                      from(e in "execution_requests",
                        where:
                          e.workroom_id == type(^room.id, :binary_id) and e.disposition == "stage" and
                            e.state == "pending"
                      ),
                      set: [state: "superseded", updated_at: Support.now()]
                    )

                    fenced_effects = Gdd.fence_generation!(task.id, task.mode_generation + 1)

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

                    commands =
                      Enum.map(run_ids, fn run_id ->
                        Repo.update_all(
                          from(r in "runs", where: r.id == ^run_id and r.state in ["claimed", "running"]),
                          set: [state: "stopping", updated_at: Support.now()]
                        )

                        Support.insert_command!(Support.uuid_string(run_id), "abort",
                          payload: %{"reason" => "pause_take_over"}
                        )
                      end)

                    {approval_events, _seq} =
                      Enum.map_reduce(run_ids, event["seq"], fn run_id, seq ->
                        events = Approvals.expire_for_run!(%{room | room_seq: seq}, Support.uuid_string(run_id))
                        {events, last_event_seq(events, seq)}
                      end)

                    compact_fenced = compact_fenced_effects(fenced_effects)
                    pausing? = not is_nil(pausing_run_id)

                    Support.store_mutation_receipt!(
                      room.id,
                      credential.user_id,
                      "pause_take_over",
                      client_cmd_id,
                      req_digest,
                      %{
                        "driver_revision" => task.driver_revision + 1,
                        "mode_generation" => task.mode_generation + 1,
                        "event" => event,
                        "event_seq" => event["seq"],
                        "fenced_effects" => compact_fenced,
                        "pausing" => pausing?
                      }
                    )

                    %{
                      driver_revision: task.driver_revision + 1,
                      event: event,
                      abort_commands: commands,
                      approval_events: List.flatten(approval_events),
                      fenced_effects: compact_fenced,
                      pausing: pausing?,
                      replayed: false,
                      broadcast: true,
                      mode_generation: task.mode_generation + 1,
                      room_id: room.id
                    }
                end
            end
          end)

        with {:ok, receipt} <- result do
          if Map.get(receipt, :broadcast, false) and receipt.event, do: EventLog.broadcast(receipt.event)
          Enum.each(Map.get(receipt, :abort_commands, []), &Commands.broadcast(receipt.room_id, &1))
          Enum.each(Map.get(receipt, :approval_events, []), &EventLog.broadcast/1)
          {:ok, detail(receipt)}
        end
      end
    else
      {:error, :unauthorized_credential_class}
    end
  end

  @spec authorize_task_member!(map(), Credential.t()) :: :ok
  def authorize_task_member!(task, %Credential{user_id: user_id}) when is_binary(user_id) do
    if Support.project_member?(task.project_id, user_id), do: :ok, else: Repo.rollback(:unauthorized)
  end

  def authorize_task_member!(_task, _credential), do: Repo.rollback(:unauthorized)

  defp detail(receipt) do
    %{
      driver_revision:
        Map.get(receipt, :driver_revision) ||
          (receipt.event && get_in(receipt.event, ["payload", "driver_revision"])),
      event: receipt.event,
      event_seq: Map.get(receipt, :event_seq) || (receipt.event && receipt.event["seq"]),
      replayed: receipt.replayed,
      abort_commands: Map.get(receipt, :abort_commands, []),
      mode_generation: Map.get(receipt, :mode_generation),
      fenced_effects: Map.get(receipt, :fenced_effects, []),
      pausing: Map.get(receipt, :pausing, false)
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
