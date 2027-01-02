defmodule SymmetryControlWeb.WorkroomChannel do
  @moduledoc """
  Live `workroom:<id>` relay with authoritative snapshot/delta bootstrap.

  Protocol 2.1.0 uses Draft 2020-12 schemas with one success reply per inbound
  event. The channel handles messages, approvals, and plan-item updates; turn
  start, steer settlement, and diff writes enter over HTTP. Turn starts and room
  projection updates are relayed only after commit. Joins and event pulls include
  authoritative `active_turns` and `state_version`. A preview stream verifies the
  live fence on a cache miss; cached chunks do not open database transactions.
  """

  use Phoenix.Channel

  alias Phoenix.Socket.Broadcast
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Execution.Fence.Lease
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Threads
  alias SymmetryControlWeb.Endpoint
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.UserSocket
  alias SymmetryControlWeb.WireErrors

  @stale_approval_sweep_ms 30_000
  @max_chunk_text_bytes 65_536
  @max_chunk_text_chars 65_536
  @max_preview_streams 16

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

        :ok = Protocol.assert_channel_reply!(topic, :join, response)

        socket =
          socket
          |> assign(:workroom_id, workroom_id)
          |> assign(:pushed_floor_seq, response["room_seq"] || 0)
          |> assign(:pushed_seqs, :gb_sets.empty())
          |> assign(:preview_cache, {0, %{}})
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
    topic = topic(socket)

    case_result =
      case Protocol.decode_channel(topic, event, payload) do
        {:ok, validated} ->
          dispatch(event, validated, socket)

        {:error, :unknown_event, _detail} ->
          {:reply, WireErrors.channel_error(:unknown_event), socket}

        {:error, :invalid_request, detail} ->
          {:reply, WireErrors.channel_error("invalid_request", detail: detail), socket}
      end

    assert_error_reply!(case_result, topic)
  end

  defp topic(socket), do: "workroom:" <> socket.assigns.workroom_id

  defp reply_ok(event, payload, socket) do
    :ok = Protocol.assert_channel_reply!(topic(socket), event, payload)
    {:reply, {:ok, payload}, socket}
  end

  defp reply_error(reason, socket), do: {:reply, WireErrors.channel_error(reason), socket}

  defp assert_error_reply!({:reply, {:error, payload}, socket}, topic) do
    :ok = Protocol.assert_channel_reply!(topic, :error, payload)
    {:reply, {:error, payload}, socket}
  end

  defp assert_error_reply!(result, _topic), do: result

  defp dispatch("post_message", payload, socket) do
    if socket.assigns.credential_kind == :user_session do
      attrs = %{
        body: payload["body"],
        client_msg_id: payload["client_msg_id"],
        thread_id: payload["thread_id"],
        readonly_targets: payload["readonly_targets"]
      }

      case Messages.post_message(socket.assigns.workroom_id, socket.assigns.credential, attrs) do
        {:ok, receipt} -> reply_ok("post_message", ack(receipt), socket)
        {:error, reason} -> reply_error(reason, socket)
      end
    else
      reply_error(:unauthorized_credential_class, socket)
    end
  end

  defp dispatch("pull_commands", _payload, socket) do
    commands =
      socket.assigns.workroom_id
      |> Command.pending(socket.assigns.credential)
      |> Enum.map(&stringify/1)

    reply_ok("pull_commands", %{commands: commands}, socket)
  end

  defp dispatch("pull_events", payload, socket) do
    after_seq = payload["after_seq"] || 0
    redaction_version = payload["redaction_version"] || 0

    case Query.join(
           socket.assigns.workroom_id,
           socket.assigns.credential,
           after_seq,
           redaction_version
         ) do
      {:ok, response} -> reply_ok("pull_events", response, socket)
      {:error, reason} -> reply_error(reason, socket)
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
      {:ok, receipt} -> reply_ok("approve_tool", receipt, socket)
      {:error, reason} -> reply_error(reason, socket)
    end
  end

  defp dispatch("update_plan_item", payload, socket) do
    case Threads.update_plan_item(socket.assigns.workroom_id, socket.assigns.credential, %{
           item_key: payload["item_key"],
           state: payload["state"],
           client_command_id: payload["client_command_id"]
         }) do
      {:ok, receipt} -> reply_ok("update_plan_item", receipt, socket)
      {:error, reason} -> reply_error(reason, socket)
    end
  end

  defp dispatch("run:chunk", payload, socket) do
    run_id = payload["run_id"]
    turn_id = payload["turn_id"]
    chunk_seq = payload["chunk_seq"]
    text = payload["text"]

    if not is_binary(text) or not String.valid?(text) or byte_size(text) > @max_chunk_text_bytes or
         String.length(text) > @max_chunk_text_chars do
      reply_error(:invalid_chunk, socket)
    else
      case advance_preview(socket, run_id, turn_id, chunk_seq, payload) do
        {:publish, socket} ->
          Notify.token_delta(socket.assigns.workroom_id, %{
            run_id: run_id,
            turn_id: turn_id,
            chunk_seq: chunk_seq,
            text: text,
            tentative: true
          })

          reply_ok(
            "run:chunk",
            %{accepted: true, run_id: run_id, turn_id: turn_id, chunk_seq: chunk_seq},
            socket
          )

        {:dropped, socket} ->
          reply_ok(
            "run:chunk",
            %{accepted: true, run_id: run_id, turn_id: turn_id, chunk_seq: chunk_seq},
            socket
          )

        {:error, reason} ->
          reply_error(reason, socket)

        {:error, reason, socket} ->
          reply_error(reason, socket)
      end
    end
  end

  defp dispatch("run:command_ack", payload, socket) do
    case Command.acknowledge(socket.assigns.workroom_id, socket.assigns.credential, payload) do
      {:ok, command_id} -> reply_ok("run:command_ack", %{accepted: true, command_id: command_id}, socket)
      {:error, reason} -> reply_error(reason, socket)
    end
  end

  defp dispatch(_event, _payload, socket), do: reply_error(:unknown_event, socket)

  @impl true
  def handle_info(%Broadcast{event: "disconnect"}, socket) do
    {:stop, :normal, socket}
  end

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

  defp relay("preview_invalidate", attrs, socket) when is_map(attrs) do
    invalidate_preview_cache(socket, attrs)
  end

  defp relay("room:event", %{event: event}, socket) do
    socket =
      if event["kind"] in ["message", "held_draft", "system_notice"] and
           is_binary(event["source_run_id"]) and is_binary(event["source_turn_id"]) do
        invalidate_preview_cache(socket, %{run_id: event["source_run_id"], turn_id: event["source_turn_id"]})
      else
        socket
      end

    # Deduplicate only events at or below the contiguous pushed floor (initialized to
    # join room_seq) or exact duplicate seqs already pushed to this subscriber; never drop
    # a lower unseen seq when concurrent post-commit PubSub broadcasts arrive out of order.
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
    socket =
      invalidate_preview_cache(socket, %{run_id: Params.get(payload, :run_id), turn_id: Params.get(payload, :turn_id)})

    push(socket, "run:turn_ended", stringify(payload))
    socket
  end

  defp relay("run:command", payload, socket) do
    if command_visible?(socket, payload) do
      push(socket, "run:command", stringify(payload))
    end

    socket
  end

  defp relay("room:state_updated", payload, socket) do
    push(socket, "room:state_updated", stringify(payload))
    socket
  end

  defp relay(_event, _payload, socket), do: socket

  defp advance_preview(socket, run_id, turn_id, chunk_seq, payload) do
    key = {run_id, turn_id, payload["claim_id"]}
    {clock, cache} = socket.assigns.preview_cache
    access = clock + 1

    case Map.get(cache, key) do
      {last_seq, _entry_access, lease_expires_at} ->
        if Lease.lease_live?(lease_expires_at, Clock.now()) do
          cond do
            chunk_seq <= last_seq ->
              {:dropped,
               assign(socket, :preview_cache, {access, Map.put(cache, key, {last_seq, access, lease_expires_at})})}

            chunk_seq == last_seq + 1 ->
              {:publish,
               assign(socket, :preview_cache, {access, Map.put(cache, key, {chunk_seq, access, lease_expires_at})})}

            true ->
              {:error, {:chunk_seq_gap, last_seq + 1}}
          end
        else
          case authorize_preview_once(socket, run_id, turn_id, payload) do
            {:ok, next_expires_at} ->
              cond do
                chunk_seq <= last_seq ->
                  {:dropped,
                   assign(socket, :preview_cache, {access, Map.put(cache, key, {last_seq, access, next_expires_at})})}

                chunk_seq == last_seq + 1 ->
                  {:publish,
                   assign(socket, :preview_cache, {access, Map.put(cache, key, {chunk_seq, access, next_expires_at})})}

                true ->
                  {:error, {:chunk_seq_gap, last_seq + 1},
                   assign(socket, :preview_cache, {access, Map.put(cache, key, {last_seq, access, next_expires_at})})}
              end

            {:error, reason} ->
              remaining = Map.delete(cache, key)
              socket = assign(socket, :preview_cache, {access, remaining})
              {:error, reason, socket}
          end
        end

      nil ->
        case authorize_preview_once(socket, run_id, turn_id, payload) do
          {:ok, lease_expires_at} ->
            cache = cache |> trim_preview_cache() |> Map.put(key, {chunk_seq, access, lease_expires_at})
            {:publish, assign(socket, :preview_cache, {access, cache})}

          {:error, reason} ->
            {:error, reason}
        end
    end
  end

  defp authorize_preview_once(socket, run_id, turn_id, fence_attrs) do
    case Repo.transaction(fn ->
           case stream_fence(socket, run_id, turn_id, fence_attrs) do
             {:ok, %{lease_expires_at: lease_expires_at}} -> lease_expires_at
             {:error, reason} -> Repo.rollback(reason)
           end
         end) do
      {:ok, lease_expires_at} -> {:ok, lease_expires_at}
      {:error, reason} -> {:error, reason}
    end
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

  defp trim_preview_cache(cache) do
    if map_size(cache) >= @max_preview_streams do
      {oldest, _entry} = Enum.min_by(cache, fn {_key, {_seq, access, _expires_at}} -> access end)
      Map.delete(cache, oldest)
    else
      cache
    end
  end

  defp invalidate_preview_cache(socket, attrs) do
    {clock, cache} = socket.assigns.preview_cache
    run_id = Params.get(attrs, :run_id)
    turn_id = Params.get(attrs, :turn_id)
    claim_id = Params.get(attrs, :claim_id)

    remaining =
      if is_nil(run_id) and is_nil(turn_id) and is_nil(claim_id) do
        %{}
      else
        Map.reject(cache, fn {{cached_run, cached_turn, cached_claim}, _entry} ->
          matches?(run_id, cached_run) and matches?(turn_id, cached_turn) and
            matches?(claim_id, cached_claim)
        end)
      end

    assign(socket, :preview_cache, {clock, remaining})
  end

  defp matches?(nil, _cached), do: true
  defp matches?(expected, cached), do: expected == cached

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
    run_id = Params.get(payload, :run_id)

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
end
