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
  alias SymmetryControl.Accounts
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms
  alias SymmetryControl.Workrooms.Support
  alias SymmetryControlWeb.Endpoint

  @revalidate_interval_ms 60_000

  intercept(["room:event", "run:token_delta", "run:turn_started", "run:command"])

  @impl true
  def join("workroom:" <> workroom_id, payload, socket) do
    credential = socket.assigns.credential

    case Workrooms.join_payload(
           workroom_id,
           credential,
           payload["after_seq"],
           payload["redaction_version"]
         ) do
      {:ok, response} ->
        :ok = Endpoint.subscribe(SymmetryControlWeb.UserSocket.id(socket))

        socket =
          socket
          |> assign(:workroom_id, workroom_id)
          |> assign(:chunk_marks, %{})
          |> assign(:revalidate_ref, Process.send_after(self(), :revalidate, @revalidate_interval_ms))

        send(self(), :deliver_pending_commands)
        {:ok, response, socket}

      {:error, :workroom_not_found} ->
        {:error, %{error: "workroom_not_found"}}

      {:error, :unauthorized} ->
        {:error, %{error: "unauthorized"}}

      {:error, reason} ->
        {:error, %{error: code(reason)}}
    end
  rescue
    Ecto.NoResultsError -> {:error, %{error: "workroom_not_found"}}
  end

  @impl true
  def handle_in(event, payload, socket) do
    case revalidate(socket) do
      :ok -> dispatch(event, payload, socket)
      {:error, reason} -> {:stop, :normal, {:error, %{error: code(reason)}}, socket}
    end
  end

  defp dispatch("post_message", payload, socket) do
    attrs = %{
      body: payload["body"],
      client_msg_id: payload["client_msg_id"],
      thread_id: payload["thread_id"]
    }

    case Workrooms.post_message(socket.assigns.workroom_id, socket.assigns.credential, attrs) do
      {:ok, receipt} -> {:reply, {:ok, ack(receipt)}, socket}
      {:error, reason} -> {:reply, error(reason), socket}
    end
  end

  defp dispatch("take_driver", payload, socket) do
    with_task(socket, payload, fn task_id ->
      Workrooms.take_driver(task_id, socket.assigns.credential, %{
        expected_driver_user_id: payload["expected_driver_user_id"],
        expected_driver_revision: payload["expected_driver_revision"]
      })
    end)
  end

  defp dispatch("pause_takeover", payload, socket) do
    with_task(socket, payload, fn task_id ->
      Workrooms.pause_take_over(task_id, socket.assigns.credential, %{
        expected_driver_revision: payload["expected_driver_revision"],
        expected_mode_generation: payload["expected_mode_generation"]
      })
    end)
  end

  defp dispatch("switch_agent", payload, socket) do
    with_task(socket, payload, fn task_id ->
      Workrooms.initiate_switch(task_id, socket.assigns.credential, %{
        from_run_id: payload["from_run_id"],
        to_agent_profile: payload["to_agent_profile"],
        expected_driver_revision: payload["expected_driver_revision"],
        source_session_id: payload["source_session_id"]
      })
    end)
  end

  defp dispatch("approve_tool", payload, socket) do
    case Workrooms.resolve_approval(
           socket.assigns.workroom_id,
           payload["approval_request_id"],
           socket.assigns.credential,
           payload["decision"]
         ) do
      {:ok, receipt} -> {:reply, {:ok, receipt}, socket}
      {:error, reason} -> {:reply, error(reason), socket}
    end
  end

  defp dispatch("redact_event", payload, socket) do
    case Workrooms.redact(
           socket.assigns.workroom_id,
           socket.assigns.credential,
           payload["seq"],
           payload["reason"]
         ) do
      {:ok, receipt} -> {:reply, {:ok, receipt}, socket}
      {:error, reason} -> {:reply, error(reason), socket}
    end
  end

  defp dispatch("run:chunk", payload, socket) do
    run_id = payload["run_id"]
    turn_id = payload["turn_id"]
    chunk_seq = payload["chunk_seq"]
    text = payload["text"]

    cond do
      not is_binary(run_id) or not is_binary(turn_id) ->
        {:reply, error(:invalid_chunk), socket}

      not is_integer(chunk_seq) or chunk_seq < 1 ->
        {:reply, error(:invalid_chunk), socket}

      not is_binary(text) ->
        {:reply, error(:invalid_chunk), socket}

      true ->
        case authorize_chunk(socket, run_id, turn_id) do
          :ok ->
            key = run_id <> ":" <> turn_id
            last = Map.get(socket.assigns.chunk_marks, key, 0)

            if chunk_seq == last + 1 do
              Endpoint.broadcast(
                "workroom:" <> socket.assigns.workroom_id,
                "run:token_delta",
                %{
                  run_id: run_id,
                  turn_id: turn_id,
                  chunk_seq: chunk_seq,
                  text: text,
                  tentative: true
                }
              )

              {:reply, :ok, assign(socket, :chunk_marks, Map.put(socket.assigns.chunk_marks, key, chunk_seq))}
            else
              {:reply, {:error, %{error: "chunk_seq_gap", expected: last + 1}}, socket}
            end

          {:error, reason} ->
            {:reply, error(reason), socket}
        end
    end
  end

  defp dispatch("run:command_ack", payload, socket) do
    case Workrooms.acknowledge_command(socket.assigns.workroom_id, socket.assigns.credential, payload) do
      :ok -> {:reply, :ok, socket}
      {:error, reason} -> {:reply, error(reason), socket}
    end
  end

  defp dispatch("run:turn_started", payload, socket) do
    with true <- is_binary(payload["turn_id"]) and byte_size(payload["turn_id"]) in 1..256,
         {:ok, _run} <- authorize_run(socket, payload["run_id"]) do
      Endpoint.broadcast("workroom:" <> socket.assigns.workroom_id, "run:turn_started", %{
        run_id: payload["run_id"],
        turn_id: payload["turn_id"]
      })

      {:reply, :ok, socket}
    else
      false -> {:reply, error(:invalid_chunk), socket}
      {:error, reason} -> {:reply, error(reason), socket}
    end
  end

  defp dispatch(_event, _payload, socket), do: {:reply, {:error, %{error: "unknown_event"}}, socket}

  defp with_task(socket, payload, fun) do
    case payload["task_id"] do
      task_id when is_binary(task_id) ->
        case fun.(task_id) do
          {:ok, receipt} -> {:reply, {:ok, receipt}, socket}
          {:error, reason} -> {:reply, error(reason), socket}
        end

      _missing ->
        {:reply, error(:task_required), socket}
    end
  end

  @impl true
  def handle_info(%Broadcast{event: "disconnect"}, socket) do
    {:stop, :normal, socket}
  end

  def handle_info(:deliver_pending_commands, socket) do
    Enum.each(Workrooms.pending_commands(socket.assigns.workroom_id, socket.assigns.credential), fn command ->
      payload = stringify(command)
      if command_visible?(socket, payload), do: push(socket, "run:command", payload)
    end)

    {:noreply, socket}
  end

  def handle_info(:revalidate, socket) do
    case revalidate(socket) do
      :ok -> {:noreply, assign(socket, :revalidate_ref, Process.send_after(self(), :revalidate, @revalidate_interval_ms))}
      {:error, _reason} -> {:stop, :normal, socket}
    end
  end

  def handle_info(_message, socket), do: {:noreply, socket}

  @impl true
  def handle_out("room:event", %{event: event}, socket) do
    push(socket, "room:event", event)
    {:noreply, socket}
  end

  def handle_out("run:token_delta", payload, socket) do
    push(socket, "run:token_delta", payload)
    {:noreply, socket}
  end

  def handle_out("run:turn_started", payload, socket) do
    push(socket, "run:turn_started", payload)
    {:noreply, socket}
  end

  def handle_out("run:command", payload, socket) do
    if command_visible?(socket, payload) do
      push(socket, "run:command", stringify(payload))
    end

    {:noreply, socket}
  end

  @impl true
  def terminate(_reason, _socket), do: :ok

  defp revalidate(socket) do
    raw = socket.assigns.raw_token

    result =
      case socket.assigns.credential_kind do
        :user_session -> Accounts.authenticate_ws_grant(raw)
        :instance_token -> Accounts.authenticate_instance(raw)
        :recall_mcp_token -> Accounts.authenticate_recall(raw)
        :run_token -> Accounts.authenticate_run(socket.assigns.run_id, raw)
      end

    case result do
      {:ok, credential} ->
        cond do
          not Accounts.live_run_credential?(credential) -> {:error, :lease_expired}
          Accounts.group_revalidation_required?(credential) -> {:error, :group_revalidation_required}
          true -> :ok
        end

      {:error, reason} ->
        {:error, reason}
    end
  end

  defp authorize_chunk(socket, run_id, turn_id) do
    with {:ok, run} <- authorize_run(socket, run_id),
         true <- run.active_turn_id == turn_id and run.state in ["claimed", "running", "stopping"] do
      :ok
    else
      false -> {:error, :turn_not_active}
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

  defp error(reason), do: {:error, %{error: code(reason)}}

  defp code({:stale_room_seq, seq}), do: "stale_room_seq:#{seq}"
  defp code(reason) when is_atom(reason), do: Atom.to_string(reason)
  defp code(reason), do: inspect(reason)
end
