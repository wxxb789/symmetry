defmodule SymmetryControlWeb.WorkroomChannel do
  @moduledoc """
  Live `workroom:<id>` relay with authoritative snapshot/delta bootstrap.

  Joins return either a snapshot at `cut_seq` or contiguous delta replay in
  `(after_seq, cut_seq]`, always including `active_turns`. Client mutations are
  idempotent by `client_msg_id`; token chunks are admitted only for a live turn and
  strictly increasing `chunk_seq`. Credential revocation closes the socket.
  """

  use Phoenix.Channel

  import Ecto.Query

  alias Phoenix.Socket.Broadcast
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms
  alias SymmetryControl.Workrooms.ChunkTracker
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Support
  alias SymmetryControlWeb.Endpoint
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.UserSocket
  alias SymmetryControlWeb.WireErrors

  @stale_approval_sweep_ms 30_000
  @max_chunk_seq 9_007_199_254_740_991
  @max_chunk_text_bytes 65_536
  @max_chunk_text_chars 65_536

  intercept([
    "room:event",
    "run:token_delta",
    "run:turn_started",
    "run:turn_ended",
    "run:command",
    "room:diff_updated",
    "room:state_updated"
  ])

  @impl true
  def join("workroom:" <> workroom_id, payload, socket) do
    case Protocol.check_join("workroom:" <> workroom_id, payload) do
      :ok -> join_workroom(workroom_id, payload, socket)
      {:error, rejection} -> {:error, rejection}
    end
  end

  defp join_workroom(workroom_id, payload, socket) do
    credential = socket.assigns.credential
    topic = "workroom:" <> workroom_id

    # P2-02: Phoenix.Channel only subscribes to the room topic AFTER join/3 returns.
    # Subscribe explicitly BEFORE taking the repeatable-read snapshot cut (and
    # unsubscribe on authorization failure) so events committed during join are
    # buffered in this process mailbox and never lost in the join/subscribe gap!
    :ok = Endpoint.subscribe(topic)

    result =
      Workrooms.join_payload(
        workroom_id,
        credential,
        payload["after_seq"],
        payload["redaction_version"]
      )

    case result do
      {:ok, response} ->
        :ok = Endpoint.subscribe(UserSocket.id(socket))

        room = Workrooms.room(workroom_id)
        producer_id = Ecto.UUID.generate()
        :ok = Protocol.assert_channel_reply!(topic, :join, response)

        socket =
          socket
          |> assign(:workroom_id, workroom_id)
          |> assign(:task_id, room && room.task_id)
          |> assign(:producer_id, producer_id)
          |> assign(:last_cut_seq, response["cut_seq"] || 0)
          |> assign(:has_published_chunk, false)
          |> assign(:sweep_ref, Process.send_after(self(), :sweep_stale_approvals, @stale_approval_sweep_ms))

        send(self(), :deliver_pending_commands)
        {:ok, response, socket}

      {:error, reason} ->
        join_error(topic, reason)
    end
  rescue
    Ecto.NoResultsError ->
      join_error("workroom:" <> workroom_id, :workroom_not_found)
  end

  defp join_error(topic, reason) do
    _ = Endpoint.unsubscribe(topic)
    {:error, envelope} = WireErrors.channel_error(reason)
    :ok = Protocol.assert_channel_reply!(topic, :error, envelope)
    {:error, envelope}
  end

  @impl true
  def handle_in(event, payload, socket) do
    topic = "workroom:" <> socket.assigns.workroom_id

    case Protocol.decode_channel(topic, event, payload) do
      {:ok, validated} -> dispatch(event, validated, socket)
      {:error, :unknown_event, _detail} -> {:reply, WireErrors.channel_error(:unknown_event), socket}
      {:error, :invalid_request, detail} -> {:reply, invalid_request(detail), socket}
    end
    |> assert_channel_reply!(topic)
  end

  # Every `phx_reply` this Channel emits is asserted against its compiled reply schema in
  # `:test`, so a mutation ack or rejection can never drift from the declared contract.
  defp assert_channel_reply!({:reply, {:ok, payload}, socket}, topic) do
    :ok = Protocol.assert_channel_reply!(topic, :ok, payload)
    {:reply, {:ok, payload}, socket}
  end

  defp assert_channel_reply!({:reply, {:error, payload}, socket}, topic) do
    :ok = Protocol.assert_channel_reply!(topic, :error, payload)
    {:reply, {:error, payload}, socket}
  end

  defp assert_channel_reply!(result, _topic), do: result

  defp dispatch("post_message", payload, socket) do
    if socket.assigns.credential_kind == :user_session do
      attrs = %{
        body: payload["body"],
        client_msg_id: payload["client_msg_id"],
        thread_id: payload["thread_id"],
        readonly_targets: payload["readonly_targets"]
      }

      case Workrooms.post_message(socket.assigns.workroom_id, socket.assigns.credential, attrs) do
        {:ok, receipt} -> {:reply, {:ok, ack(receipt)}, socket}
        {:error, reason} -> {:reply, WireErrors.channel_error(reason), socket}
      end
    else
      {:reply, WireErrors.channel_error(:unauthorized_credential_class), socket}
    end
  end

  defp dispatch("take_driver", payload, socket) do
    with_task(socket, payload, fn task_id ->
      Workrooms.take_driver(task_id, socket.assigns.credential, %{
        expected_driver_user_id: payload["expected_driver_user_id"],
        expected_driver_revision: payload["expected_driver_revision"],
        client_command_id: payload["client_command_id"]
      })
    end)
  end

  defp dispatch("pause_takeover", payload, socket) do
    with_task(socket, payload, fn task_id ->
      Workrooms.pause_take_over(task_id, socket.assigns.credential, %{
        expected_driver_revision: payload["expected_driver_revision"],
        expected_mode_generation: payload["expected_mode_generation"],
        client_command_id: payload["client_command_id"]
      })
    end)
  end

  defp dispatch("switch_agent", payload, socket) do
    with_task(socket, payload, fn task_id ->
      Workrooms.initiate_switch(task_id, socket.assigns.credential, %{
        from_run_id: payload["from_run_id"],
        to_agent_profile: payload["to_agent_profile"],
        expected_driver_revision: payload["expected_driver_revision"],
        source_session_id: payload["source_session_id"],
        client_command_id: payload["client_command_id"]
      })
    end)
  end

  defp dispatch("pull_commands", _payload, socket) do
    commands =
      socket.assigns.workroom_id
      |> Workrooms.pending_commands(socket.assigns.credential)
      |> Enum.map(&stringify/1)

    {:reply, {:ok, %{commands: commands}}, socket}
  end

  # P2-02: Authoritative timeline catch-up pull so clients can heal a missed tail
  # event without waiting for subsequent room traffic or full socket reconnect.
  defp dispatch("pull_events", payload, socket) do
    after_seq = payload["after_seq"] || 0
    redaction_version = payload["redaction_version"] || 0

    case Workrooms.join_payload(
           socket.assigns.workroom_id,
           socket.assigns.credential,
           after_seq,
           redaction_version
         ) do
      {:ok, response} -> {:reply, {:ok, response}, socket}
      {:error, reason} -> {:reply, WireErrors.channel_error(reason), socket}
    end
  end

  defp dispatch("approve_tool", payload, socket) do
    case Workrooms.resolve_approval(
           socket.assigns.workroom_id,
           payload["approval_request_id"],
           socket.assigns.credential,
           payload["decision"],
           payload["client_command_id"]
         ) do
      {:ok, receipt} -> {:reply, {:ok, receipt}, socket}
      {:error, reason} -> {:reply, WireErrors.channel_error(reason), socket}
    end
  end

  defp dispatch("update_plan_item", payload, socket) do
    case Workrooms.update_plan_item(socket.assigns.workroom_id, socket.assigns.credential, %{
           item_key: payload["item_key"],
           state: payload["state"],
           client_command_id: payload["client_command_id"]
         }) do
      {:ok, receipt} -> {:reply, {:ok, receipt}, socket}
      {:error, reason} -> {:reply, WireErrors.channel_error(reason), socket}
    end
  end

  defp dispatch("redact_event", payload, socket) do
    case Workrooms.redact(
           socket.assigns.workroom_id,
           socket.assigns.credential,
           payload["seq"],
           payload["reason"],
           payload["client_command_id"]
         ) do
      {:ok, receipt} -> {:reply, {:ok, receipt}, socket}
      {:error, reason} -> {:reply, WireErrors.channel_error(reason), socket}
    end
  end

  defp dispatch("run:chunk", payload, socket) do
    run_id = payload["run_id"]
    turn_id = payload["turn_id"]
    chunk_seq = payload["chunk_seq"]
    text = payload["text"]

    cond do
      not is_binary(run_id) or not is_binary(turn_id) or byte_size(turn_id) not in 1..256 ->
        {:reply, WireErrors.channel_error(:invalid_chunk), socket}

      not is_integer(chunk_seq) or chunk_seq < 1 or chunk_seq > @max_chunk_seq ->
        {:reply, WireErrors.channel_error(:invalid_chunk), socket}

      not is_binary(text) or not String.valid?(text) or byte_size(text) > @max_chunk_text_bytes or
          String.length(text) > @max_chunk_text_chars ->
        {:reply, WireErrors.channel_error(:invalid_chunk), socket}

      true ->
        # P2-03 & P2-06: Fence active-turn authorization + ETS sequence advance inside a
        # single FOR SHARE lock on the `runs` row so settlement cannot intervene mid-chunk,
        # and emit explicit `producer_incarnation` + `reset` markers so Go consumers never
        # silently drop post-reconnect chunks!
        case authorize_and_advance_chunk(socket, run_id, turn_id, chunk_seq) do
          {:ok, %{incarnation: inc, reset: reset?}} ->
            socket = assign(socket, :has_published_chunk, true)

            frame = %{
              run_id: run_id,
              turn_id: turn_id,
              chunk_seq: chunk_seq,
              text: text,
              tentative: true,
              producer_incarnation: inc,
              reset: reset?
            }

            stream_key = {socket.assigns.workroom_id, run_id, turn_id}

            # P2-03: Publish under ChunkTracker's ordered serializer so settlement cannot
            # fan out ahead of a late chunk; if the turn settled before publication, do not
            # broadcast the stale chunk, and if settlement landed right after, invalidate it!
            case ChunkTracker.publish_chunk(socket.assigns.workroom_id, stream_key, frame) do
              :settled ->
                {:reply, WireErrors.channel_error(:turn_not_active), socket}

              :ok ->
                if !turn_still_active?(socket.assigns.workroom_id, run_id, turn_id) do
                  ChunkTracker.clear(stream_key)

                  Endpoint.broadcast("workroom:" <> socket.assigns.workroom_id, "run:token_delta", %{
                    run_id: run_id,
                    turn_id: turn_id,
                    chunk_seq: chunk_seq,
                    text: "",
                    tentative: false,
                    producer_incarnation: inc,
                    reset: false,
                    invalidated: true
                  })
                end

                {:reply, :ok, socket}
            end

          {:error, {:chunk_seq_gap, expected}} ->
            {:reply, WireErrors.channel_error({:chunk_seq_gap, expected}), socket}

          {:error, reason} ->
            {:reply, WireErrors.channel_error(reason), socket}
        end
    end
  end

  defp dispatch("run:command_ack", payload, socket) do
    case Workrooms.acknowledge_command(socket.assigns.workroom_id, socket.assigns.credential, payload) do
      :ok -> {:reply, :ok, socket}
      {:error, reason} -> {:reply, WireErrors.channel_error(reason), socket}
    end
  end

  defp dispatch("run:turn_started", payload, socket) do
    turn_id = payload["turn_id"]

    if is_binary(turn_id) and byte_size(turn_id) in 1..256 do
      # P2-02: Observe the active turn and allocate its projection_version inside ONE ordered
      # projection read, so the start is ordered against every join and `room:state_updated`.
      observed =
        Query.ordered_projection_read(socket.assigns.workroom_id, fn projection_version ->
          case authorize_run(socket, payload["run_id"]) do
            {:ok, %{active_turn_id: ^turn_id, state: state}} when state in ["claimed", "running", "stopping"] ->
              projection_version

            {:ok, _run} ->
              Repo.rollback(:turn_not_active)

            {:error, reason} ->
              Repo.rollback(reason)
          end
        end)

      case observed do
        {:ok, projection_version} ->
          Endpoint.broadcast("workroom:" <> socket.assigns.workroom_id, "run:turn_started", %{
            run_id: payload["run_id"],
            turn_id: turn_id,
            projection_version: projection_version
          })

          {:reply, :ok, socket}

        {:error, reason} ->
          {:reply, WireErrors.channel_error(reason), socket}
      end
    else
      {:reply, WireErrors.channel_error(:turn_not_active), socket}
    end
  end

  # P1-05: Exact bounded readback of one durable switch handoff, so a newer handoff in
  # `latest_switch` never masks the outcome of the switch a browser is tracking.
  defp dispatch("room:get_switch", %{"switch_id" => switch_id}, socket) when is_binary(switch_id) do
    {:reply, {:ok, %{"switch" => Query.switch_record(socket.assigns[:task_id], switch_id)}}, socket}
  end

  # P2-09: Live daemon-reported Diff projection over Channel (persists to worktrees.read_only
  # and broadcasts `room:diff_updated` to all connected Workroom subscribers).
  defp dispatch("run:diff_update", payload, socket) do
    if socket.assigns.credential_kind == :instance_token do
      room_task_id = socket.assigns[:task_id] || (Workrooms.room(socket.assigns.workroom_id) || %{})[:task_id]

      if is_nil(room_task_id) do
        {:reply, WireErrors.channel_error(:task_required), socket}
      else
        case Workrooms.report_diff_projection(room_task_id, socket.assigns.credential, payload) do
          {:ok, receipt} -> {:reply, {:ok, receipt}, socket}
          {:error, reason} -> {:reply, WireErrors.channel_error(reason), socket}
        end
      end
    else
      {:reply, WireErrors.channel_error(:unauthorized_credential_class), socket}
    end
  end

  defp dispatch(_event, _payload, socket), do: {:reply, WireErrors.channel_error(:unknown_event), socket}

  defp with_task(socket, payload, fun) do
    if socket.assigns.credential_kind == :user_session do
      room_task_id = socket.assigns[:task_id] || (Workrooms.room(socket.assigns.workroom_id) || %{})[:task_id]
      supplied_task_id = payload["task_id"]

      cond do
        is_nil(room_task_id) ->
          {:reply, WireErrors.channel_error(:task_required), socket}

        is_binary(supplied_task_id) and supplied_task_id != room_task_id ->
          {:reply, WireErrors.channel_error(:task_room_mismatch), socket}

        true ->
          case fun.(room_task_id) do
            {:ok, receipt} -> {:reply, {:ok, receipt}, socket}
            {:error, reason} -> {:reply, WireErrors.channel_error(reason), socket}
          end
      end
    else
      {:reply, WireErrors.channel_error(:unauthorized_credential_class), socket}
    end
  end

  @impl true
  def handle_info(%Broadcast{event: "disconnect"}, socket) do
    {:stop, :normal, socket}
  end

  def handle_info(:deliver_pending_commands, socket) do
    Enum.each(Workrooms.pending_commands(socket.assigns.workroom_id, socket.assigns.credential), fn command ->
      push(socket, "run:command", stringify(command))
    end)

    {:noreply, socket}
  end

  def handle_info(:sweep_stale_approvals, socket) do
    _ = Workrooms.expire_stale_approvals(socket.assigns.workroom_id)
    {:noreply, assign(socket, :sweep_ref, Process.send_after(self(), :sweep_stale_approvals, @stale_approval_sweep_ms))}
  end

  def handle_info(_message, socket), do: {:noreply, socket}

  @impl true
  def handle_out("room:event", %{event: event}, socket) do
    if event["kind"] in ["message", "held_draft", "system_notice"] and
         is_binary(event["source_run_id"]) and is_binary(event["source_turn_id"]) do
      ChunkTracker.clear({socket.assigns.workroom_id, event["source_run_id"], event["source_turn_id"]})
    end

    # Deduplicate overlapping events already included in the initial join cut (P2-02).
    last_seq = socket.assigns[:last_cut_seq] || 0
    seq = event["seq"] || 0

    if seq > last_seq do
      push(socket, "room:event", event)
      {:noreply, assign(socket, :last_cut_seq, seq)}
    else
      {:noreply, socket}
    end
  end

  def handle_out("run:token_delta", payload, socket) do
    push(socket, "run:token_delta", payload)
    {:noreply, socket}
  end

  def handle_out("run:turn_started", payload, socket) do
    push(socket, "run:turn_started", payload)
    {:noreply, socket}
  end

  def handle_out("run:turn_ended", payload, socket) do
    push(socket, "run:turn_ended", stringify(payload))
    {:noreply, socket}
  end

  def handle_out("run:command", payload, socket) do
    if command_visible?(socket, payload) do
      push(socket, "run:command", stringify(payload))
    end

    {:noreply, socket}
  end

  def handle_out("room:diff_updated", payload, socket) do
    push(socket, "room:diff_updated", stringify(payload))
    {:noreply, socket}
  end

  def handle_out("room:state_updated", payload, socket) do
    push(socket, "room:state_updated", stringify(payload))
    {:noreply, socket}
  end

  @impl true
  def terminate(_reason, socket) do
    # P2-03: Release server-owned producer lease on disconnect so a legitimate
    # reconnect can resume streaming at last+1 or reset cleanly without waiting
    # for turn finalization, while preserving monotonic watermark tracking.
    producer_id = socket.assigns[:producer_id]

    if socket.assigns[:has_published_chunk] && is_binary(producer_id) do
      ChunkTracker.release_producer(producer_id)
    end

    :ok
  end

  defp authorize_and_advance_chunk(socket, run_id, turn_id, chunk_seq) do
    stream_key = {socket.assigns.workroom_id, run_id, turn_id}
    producer_id = socket.assigns.producer_id

    Repo.transaction(fn ->
      case authorize_run_locked(socket, run_id) do
        {:ok, run} ->
          if run.active_turn_id == turn_id and run.state in ["claimed", "running", "stopping"] do
            case ChunkTracker.advance(stream_key, producer_id, chunk_seq, self()) do
              {:ok, meta} -> meta
              {:error, :producer_mismatch} -> Repo.rollback(:producer_mismatch)
              {:error, expected} -> Repo.rollback({:chunk_seq_gap, expected})
            end
          else
            Repo.rollback(:turn_not_active)
          end

        {:error, reason} ->
          Repo.rollback(reason)
      end
    end)
  end

  defp turn_still_active?(workroom_id, run_id, turn_id) do
    with {:ok, run_uuid} <- Support.cast_uuid(run_id),
         {:ok, room_uuid} <- Support.cast_uuid(workroom_id) do
      Repo.exists?(
        from(r in "runs",
          join: e in "execution_requests",
          on: e.id == r.execution_request_id,
          where:
            r.id == type(^run_uuid, :binary_id) and
              e.workroom_id == type(^room_uuid, :binary_id) and
              r.active_turn_id == ^turn_id and
              r.state in ["claimed", "running", "stopping"]
        )
      )
    else
      _ -> false
    end
  end

  defp authorize_run_locked(socket, run_id) do
    with {:ok, uuid} <- Support.cast_uuid(run_id),
         %{} = run <-
           Repo.one(
             from(r in "runs",
               join: e in "execution_requests",
               on: e.id == r.execution_request_id,
               where:
                 r.id == type(^uuid, :binary_id) and
                   e.workroom_id == type(^Support.uuid!(socket.assigns.workroom_id), :binary_id),
               select: %{
                 id: r.id,
                 instance_id: r.instance_id,
                 active_turn_id: r.active_turn_id,
                 state: r.state
               },
               lock: "FOR SHARE OF r0"
             )
           ),
         run = %{run | id: Support.uuid_string(run.id), instance_id: Support.uuid_string(run.instance_id)},
         :ok <- credential_owns_run(socket, run.id, run.instance_id) do
      {:ok, run}
    else
      nil -> {:error, :run_not_found}
      :error -> {:error, :invalid_chunk}
      {:error, reason} -> {:error, reason}
    end
  end

  defp authorize_run(socket, run_id) do
    with {:ok, uuid} <- Support.cast_uuid(run_id),
         %{} = run <-
           Repo.one(
             from(r in "runs",
               join: e in "execution_requests",
               on: e.id == r.execution_request_id,
               where:
                 r.id == type(^uuid, :binary_id) and
                   e.workroom_id == type(^Support.uuid!(socket.assigns.workroom_id), :binary_id),
               select: %{
                 id: r.id,
                 instance_id: r.instance_id,
                 active_turn_id: r.active_turn_id,
                 state: r.state
               }
             )
           ),
         run = %{run | id: Support.uuid_string(run.id), instance_id: Support.uuid_string(run.instance_id)},
         :ok <- credential_owns_run(socket, run.id, run.instance_id) do
      {:ok, run}
    else
      nil -> {:error, :run_not_found}
      :error -> {:error, :invalid_chunk}
      {:error, reason} -> {:error, reason}
    end
  end

  defp credential_owns_run(
         %{assigns: %{credential_kind: :instance_token, instance_id: instance_id}},
         _run_id,
         run_instance
       )
       when instance_id == run_instance do
    :ok
  end

  defp credential_owns_run(%{assigns: %{credential_kind: :run_token, run_id: run_id}}, run_id, _run_instance) do
    :ok
  end

  defp credential_owns_run(_socket, _run_id, _run_instance), do: {:error, :unauthorized}

  defp command_visible?(socket, payload) do
    run_id = payload[:run_id] || payload["run_id"]

    cond do
      socket.assigns.credential_kind == :user_session ->
        false

      socket.assigns.credential_kind == :run_token ->
        run_id == socket.assigns.run_id

      socket.assigns.credential_kind == :instance_token ->
        case Support.cast_uuid(run_id) do
          {:ok, uuid} ->
            case Repo.one(from(r in "runs", where: r.id == type(^uuid, :binary_id), select: r.instance_id)) do
              nil -> false
              instance_id -> Support.uuid_string(instance_id) == socket.assigns.instance_id
            end

          :error ->
            false
        end

      true ->
        false
    end
  end

  defp stringify(map) when is_map(map) do
    Map.new(map, fn {key, value} -> {to_string(key), value} end)
  end

  defp ack(receipt) do
    %{
      seq: Map.get(receipt, :seq),
      event_id: Map.get(receipt, :event_id),
      client_msg_id: Map.get(receipt, :client_msg_id),
      replayed: Map.get(receipt, :replayed, false),
      dispositions: Map.get(receipt, :dispositions, %{}),
      epoch_id: Map.get(receipt, :epoch_id),
      room_seq: Map.get(receipt, :room_seq)
    }
  end

  defp invalid_request(detail), do: WireErrors.channel_error("invalid_request", detail: detail)
end
