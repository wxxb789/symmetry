defmodule SymmetryControlWeb.WorkroomChannel do
  @moduledoc """
  Live `workroom:<id>` relay with authoritative snapshot/delta bootstrap.

  Joins return either a snapshot at `cut_seq` or contiguous delta replay in
  `(after_seq, cut_seq]`, always including `active_turns`. Client mutations are
  idempotent by `client_msg_id`; token chunks are admitted only for a live turn and
  strictly increasing `chunk_seq`. Credential revocation closes the socket.
  """

  use Phoenix.Channel

  alias Phoenix.Socket.Broadcast
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.ChunkTracker
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Redaction
  alias SymmetryControl.Workrooms.SnapshotRelay
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Workrooms.Threads
  alias SymmetryControlWeb.Endpoint
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.UserSocket
  alias SymmetryControlWeb.WireErrors

  @stale_approval_sweep_ms 30_000
  @max_chunk_seq 9_007_199_254_740_991
  @max_chunk_text_bytes 65_536
  @max_chunk_text_chars 65_536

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

    # Subscribe BEFORE the snapshot read: Phoenix only wires its own subscription after
    # `join/3` returns, so an event committed between snapshot and join return would
    # otherwise be neither replayed nor delivered. Frames never travel on `topic`, so this
    # early subscription cannot duplicate Phoenix's post-join one.
    :ok = Notify.subscribe(workroom_id)

    result =
      Query.join(
        workroom_id,
        credential,
        payload["after_seq"],
        payload["redaction_version"]
      )

    case result do
      {:ok, response} ->
        :ok = Endpoint.subscribe(UserSocket.id(socket))

        room = Query.room(workroom_id)
        producer_id = Ecto.UUID.generate()
        :ok = Protocol.assert_channel_reply!(topic, :join, response)

        socket =
          socket
          |> assign(:workroom_id, workroom_id)
          |> assign(:task_id, room && room.task_id)
          |> assign(:producer_id, producer_id)
          |> assign(:pushed_floor_seq, response["cut_seq"] || 0)
          |> assign(:pushed_seqs, :gb_sets.empty())
          |> assign(:has_published_chunk, false)
          |> assign(:sweep_ref, Process.send_after(self(), :sweep_stale_approvals, @stale_approval_sweep_ms))

        send(self(), :deliver_pending_commands)
        {:ok, response, socket}

      {:error, reason} ->
        :ok = Notify.unsubscribe(workroom_id)
        join_error(topic, reason)
    end
  rescue
    Ecto.NoResultsError ->
      :ok = Notify.unsubscribe(workroom_id)
      join_error("workroom:" <> workroom_id, :workroom_not_found)
  end

  defp join_error(topic, reason) do
    {:error, envelope} = WireErrors.channel_error(reason)
    :ok = Protocol.assert_channel_reply!(topic, :error, envelope)
    {:error, envelope}
  end

  @impl true
  def handle_in(event, payload, socket) do
    topic = "workroom:" <> socket.assigns.workroom_id

    case_result =
      case Protocol.decode_channel(topic, event, payload) do
        {:ok, validated} -> dispatch(event, validated, socket)
        {:error, :unknown_event, _detail} -> {:reply, WireErrors.channel_error(:unknown_event), socket}
        {:error, :invalid_request, detail} -> {:reply, invalid_request(detail), socket}
      end

    assert_channel_reply!(case_result, topic)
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

      case Messages.post_message(socket.assigns.workroom_id, socket.assigns.credential, attrs) do
        {:ok, receipt} -> {:reply, {:ok, ack(receipt)}, socket}
        {:error, reason} -> {:reply, WireErrors.channel_error(reason), socket}
      end
    else
      {:reply, WireErrors.channel_error(:unauthorized_credential_class), socket}
    end
  end

  defp dispatch("take_driver", payload, socket) do
    with_task(socket, payload, fn task_id ->
      Driver.take_driver(task_id, socket.assigns.credential, %{
        expected_driver_user_id: payload["expected_driver_user_id"],
        expected_driver_revision: payload["expected_driver_revision"],
        client_command_id: payload["client_command_id"]
      })
    end)
  end

  defp dispatch("pause_takeover", payload, socket) do
    with_task(socket, payload, fn task_id ->
      Driver.pause_take_over(task_id, socket.assigns.credential, %{
        expected_driver_revision: payload["expected_driver_revision"],
        expected_mode_generation: payload["expected_mode_generation"],
        client_command_id: payload["client_command_id"]
      })
    end)
  end

  defp dispatch("switch_agent", payload, socket) do
    with_task(socket, payload, fn task_id ->
      Switches.initiate(task_id, socket.assigns.credential, %{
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
      |> Command.pending(socket.assigns.credential)
      |> Enum.map(&stringify/1)

    {:reply, {:ok, %{commands: commands}}, socket}
  end

  # P2-02: Authoritative timeline catch-up pull so clients can heal a missed tail
  # event without waiting for subsequent room traffic or full socket reconnect.
  defp dispatch("pull_events", payload, socket) do
    after_seq = payload["after_seq"] || 0
    redaction_version = payload["redaction_version"] || 0

    case Query.join(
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
    case Approvals.resolve(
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
    case Threads.update_plan_item(socket.assigns.workroom_id, socket.assigns.credential, %{
           item_key: payload["item_key"],
           state: payload["state"],
           client_command_id: payload["client_command_id"]
         }) do
      {:ok, receipt} -> {:reply, {:ok, receipt}, socket}
      {:error, reason} -> {:reply, WireErrors.channel_error(reason), socket}
    end
  end

  defp dispatch("redact_event", payload, socket) do
    case Redaction.redact(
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
        # P2-03 & P2-06: Fence active-turn authorization + ETS sequence advance inside
        # `Fence.verify_stream!/3` (`FOR KEY SHARE` on run + lease) so settlement cannot intervene mid-chunk,
        # and emit explicit `producer_incarnation` + `reset` markers so Go consumers never
        # silently drop post-reconnect chunks!
        case authorize_and_advance_chunk(socket, run_id, turn_id, chunk_seq, payload) do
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
                if not Fence.turn_active?(socket.assigns.workroom_id, run_id, turn_id) do
                  ChunkTracker.clear(stream_key)

                  Notify.token_delta(socket.assigns.workroom_id, %{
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
    case Command.acknowledge(socket.assigns.workroom_id, socket.assigns.credential, payload) do
      :ok -> {:reply, :ok, socket}
      {:error, reason} -> {:reply, WireErrors.channel_error(reason), socket}
    end
  end

  defp dispatch("run:turn_started", payload, socket) do
    turn_id = payload["turn_id"]

    if is_binary(turn_id) and byte_size(turn_id) in 1..256 do
      # P2-02: Observe the active turn and allocate its projection_version inside ONE ordered
      # projection read, so the start is ordered against every join and `room:state_updated`.
      # P1: that read takes `FOR KEY SHARE` on run+lease, so it must be a read-write snapshot
      # (a `READ ONLY` transaction would reject the lock in production).
      observed =
        Query.ordered_projection_read(
          socket.assigns.workroom_id,
          fn projection_version ->
            case stream_fence(socket, payload["run_id"], turn_id, payload) do
              {:ok, _run} -> projection_version
              {:error, reason} -> Repo.rollback(reason)
            end
          end,
          row_locks: true
        )

      case observed do
        {:ok, projection_version} ->
          Notify.turn_started(socket.assigns.workroom_id, %{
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
      room_task_id = socket.assigns[:task_id] || (Query.room(socket.assigns.workroom_id) || %{})[:task_id]

      if is_nil(room_task_id) do
        {:reply, WireErrors.channel_error(:task_required), socket}
      else
        case SnapshotRelay.report_diff_projection(room_task_id, socket.assigns.credential, payload) do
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
      room_task_id = socket.assigns[:task_id] || (Query.room(socket.assigns.workroom_id) || %{})[:task_id]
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

  # Room frames arrive on the dedicated `workroom:events:<id>` topic this channel
  # subscribed to before its join snapshot; Phoenix's own channel-topic subscription
  # never carries them, so each frame is relayed exactly once.
  def handle_info(%Broadcast{topic: "workroom:events:" <> _, event: event, payload: payload}, socket) do
    {:noreply, relay(event, payload, socket)}
  end

  def handle_info(:deliver_pending_commands, socket) do
    Enum.each(Command.pending(socket.assigns.workroom_id, socket.assigns.credential), fn command ->
      push(socket, "run:command", stringify(command))
    end)

    {:noreply, socket}
  end

  def handle_info(:sweep_stale_approvals, socket) do
    _ = Approvals.expire_stale_for_room(socket.assigns.workroom_id)
    {:noreply, assign(socket, :sweep_ref, Process.send_after(self(), :sweep_stale_approvals, @stale_approval_sweep_ms))}
  end

  def handle_info(_message, socket), do: {:noreply, socket}

  defp relay("room:event", %{event: event}, socket) do
    if event["kind"] in ["message", "held_draft", "system_notice"] and
         is_binary(event["source_run_id"]) and is_binary(event["source_turn_id"]) do
      ChunkTracker.clear({socket.assigns.workroom_id, event["source_run_id"], event["source_turn_id"]})
    end

    # Deduplicate only events at or below the contiguous pushed floor (initialized to
    # join cut_seq) or exact duplicate seqs already pushed to this subscriber; never drop
    # a lower unseen seq when concurrent post-commit PubSub broadcasts arrive out of order (F5).
    pushed_floor = socket.assigns.pushed_floor_seq
    pushed_seqs = socket.assigns.pushed_seqs
    seq = event["seq"] || 0

    if seq > pushed_floor and not :gb_sets.is_member(seq, pushed_seqs) do
      push(socket, "room:event", event)
      {next_seqs, next_floor} = track_pushed_seq(pushed_seqs, pushed_floor, seq)

      socket
      |> assign(:pushed_seqs, next_seqs)
      |> assign(:pushed_floor_seq, next_floor)
    else
      socket
    end
  end

  defp relay("run:token_delta", payload, socket) do
    push(socket, "run:token_delta", payload)
    socket
  end

  defp relay("run:turn_started", payload, socket) do
    push(socket, "run:turn_started", payload)
    socket
  end

  defp relay("run:turn_ended", payload, socket) do
    push(socket, "run:turn_ended", stringify(payload))
    socket
  end

  defp relay("run:command", payload, socket) do
    if command_visible?(socket, payload) do
      push(socket, "run:command", stringify(payload))
    end

    socket
  end

  defp relay("room:diff_updated", payload, socket) do
    push(socket, "room:diff_updated", stringify(payload))
    socket
  end

  defp relay("room:state_updated", payload, socket) do
    push(socket, "room:state_updated", stringify(payload))
    socket
  end

  defp relay(_event, _payload, socket), do: socket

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

  defp authorize_and_advance_chunk(socket, run_id, turn_id, chunk_seq, fence_attrs) do
    stream_key = {socket.assigns.workroom_id, run_id, turn_id}
    producer_id = socket.assigns.producer_id

    Repo.transaction(fn ->
      case stream_fence(socket, run_id, turn_id, fence_attrs) do
        {:ok, _run} ->
          case ChunkTracker.advance(stream_key, producer_id, chunk_seq, self()) do
            {:ok, meta} -> meta
            {:error, :producer_mismatch} -> Repo.rollback(:producer_mismatch)
            {:error, expected} -> Repo.rollback({:chunk_seq_gap, expected})
          end

        {:error, reason} ->
          Repo.rollback(reason)
      end
    end)
  end

  defp stream_fence(socket, run_id, turn_id, fence_attrs) do
    case UUID.cast(run_id) do
      {:ok, _uuid} ->
        Fence.verify_stream!(run_id, socket.assigns.credential,
          workroom_id: socket.assigns.workroom_id,
          turn_id: turn_id,
          fence: fence_attrs
        )

      :error ->
        {:error, :invalid_chunk}
    end
  end

  @max_tracked_pushed_seqs 512
  defp track_pushed_seq(pushed_seqs, floor_seq, seq) do
    next = :gb_sets.add(seq, pushed_seqs)
    {compacted, next_floor} = compact_pushed_floor(next, floor_seq)

    if :gb_sets.size(compacted) > @max_tracked_pushed_seqs do
      {min_seq, trimmed} = :gb_sets.take_smallest(compacted)
      {trimmed, max(next_floor, min_seq)}
    else
      {compacted, next_floor}
    end
  end

  defp compact_pushed_floor(pushed_seqs, floor_seq) do
    next_seq = floor_seq + 1

    if :gb_sets.is_member(next_seq, pushed_seqs) do
      compact_pushed_floor(:gb_sets.delete(next_seq, pushed_seqs), next_seq)
    else
      {pushed_seqs, floor_seq}
    end
  end

  defp command_visible?(socket, payload) do
    run_id = payload[:run_id] || payload["run_id"]

    cond do
      socket.assigns.credential_kind == :user_session ->
        false

      socket.assigns.credential_kind == :run_token ->
        run_id == socket.assigns.run_id

      socket.assigns.credential_kind == :instance_token ->
        Fence.run_instance_id(run_id) == socket.assigns.instance_id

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
