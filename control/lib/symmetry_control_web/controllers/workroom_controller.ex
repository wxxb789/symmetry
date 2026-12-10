defmodule SymmetryControlWeb.WorkroomController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Workrooms
  alias SymmetryControlWeb.ContractRequest
  alias SymmetryControlWeb.WorkroomError

  def events(conn, %{"workroom_id" => workroom_id} = params) do
    case page_opts(params) do
      {:ok, opts} ->
        workroom_id
        |> Workrooms.events(conn.assigns.credential, opts)
        |> then(&WorkroomError.respond(conn, &1))

      {:error, reason} ->
        conn |> put_status(:bad_request) |> json(%{"error" => Atom.to_string(reason)})
    end
  end

  def redact(conn, %{"workroom_id" => workroom_id, "seq" => seq}) do
    with {:ok, seq} <- integer(seq),
         {:ok, body} <- optional_body(conn) do
      workroom_id
      |> Workrooms.redact(conn.assigns.credential, seq, body["reason"], body["client_command_id"])
      |> then(&WorkroomError.respond(conn, &1))
    else
      {:error, {:malformed, code, message}} ->
        ContractRequest.malformed(conn, code, message)

      {:error, reason} ->
        conn |> put_status(:bad_request) |> json(%{"error" => Atom.to_string(reason)})
    end
  end

  def switch_completion(conn, %{"switch_id" => switch_id}) do
    case ContractRequest.decode(conn, :switch_completion) do
      {:ok, %{"schema_version" => "symmetry.v2.switch_completion"} = body} ->
        switch_id
        |> Workrooms.complete_switch(conn.assigns.credential, body)
        |> then(&WorkroomError.respond(conn, &1))

      {:ok, _wrong_variant} ->
        conn |> put_status(:bad_request) |> json(%{"error" => "invalid_receipt"})

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def show_switch_handoff(conn, %{"switch_id" => switch_id}) do
    switch_id
    |> Workrooms.get_switch_handoff(conn.assigns.credential)
    |> then(&WorkroomError.respond(conn, &1))
  end

  def record_switch_resumed(conn, %{"switch_id" => switch_id}) do
    case ContractRequest.decode_map(conn) do
      {:ok, body} ->
        switch_id
        |> Workrooms.record_switch_resumed(conn.assigns.credential, body)
        |> then(&WorkroomError.respond(conn, &1))

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def admit_next(conn, %{"workroom_id" => workroom_id}) do
    case optional_body(conn) do
      {:ok, body} ->
        workroom_id
        |> Workrooms.admit_next(conn.assigns.credential, %{
          request_id: body["request_id"],
          target_agent_profile: body["target_agent_profile"],
          launch_id: body["launch_id"],
          receipt_id: body["receipt_id"]
        })
        |> then(&WorkroomError.respond(conn, &1))

      {:error, {:malformed, code, message}} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def subscribe_thread(conn, %{"workroom_id" => workroom_id, "thread_id" => thread_id}) do
    workroom_id
    |> Workrooms.subscribe_thread(thread_id, conn.assigns.credential)
    |> then(&WorkroomError.respond(conn, &1))
  end

  def summarize_thread(conn, %{"workroom_id" => workroom_id, "thread_id" => thread_id}) do
    case ContractRequest.decode_map(conn) do
      {:ok, body} ->
        workroom_id
        |> Workrooms.summarize_thread(thread_id, conn.assigns.credential, body)
        |> then(&WorkroomError.respond(conn, &1))

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def stage_relay_candidate(conn, %{"task_id" => task_id}) do
    case ContractRequest.decode_map(conn) do
      {:ok, body} ->
        task_id
        |> Workrooms.stage_relay_candidate(conn.assigns.credential, body)
        |> then(&WorkroomError.respond(conn, &1))

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def show_relay_transfer(conn, %{"transfer_id" => transfer_id}) do
    transfer_id
    |> Workrooms.get_relay_transfer(conn.assigns.credential)
    |> then(&WorkroomError.respond(conn, &1))
  end

  def consent_relay_transfer(conn, %{"transfer_id" => transfer_id}) do
    case ContractRequest.decode_map(conn) do
      {:ok, body} ->
        transfer_id
        |> Workrooms.consent_relay_transfer(conn.assigns.credential, body)
        |> then(&WorkroomError.respond(conn, &1))

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def complete_relay_transfer(conn, %{"transfer_id" => transfer_id}) do
    case ContractRequest.decode_map(conn) do
      {:ok, body} ->
        transfer_id
        |> Workrooms.complete_relay_transfer(conn.assigns.credential, body)
        |> then(&WorkroomError.respond(conn, &1))

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def reserve_relay_transfer(conn, %{"transfer_id" => transfer_id}) do
    case ContractRequest.decode_map(conn) do
      {:ok, body} ->
        transfer_id
        |> Workrooms.reserve_relay_transfer(conn.assigns.credential, body)
        |> then(&WorkroomError.respond(conn, &1))

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def reconcile_relay_transfer(conn, %{"transfer_id" => transfer_id}) do
    case optional_body(conn) do
      {:ok, body} ->
        transfer_id
        |> Workrooms.reconcile_relay_transfer(conn.assigns.credential, body)
        |> then(&WorkroomError.respond(conn, &1))

      {:error, {:malformed, code, message}} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def update_diff_projection(conn, %{"task_id" => task_id}) do
    case ContractRequest.decode_map(conn) do
      {:ok, body} ->
        task_id
        |> Workrooms.report_diff_projection(conn.assigns.credential, body)
        |> then(&WorkroomError.respond(conn, &1))

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def pin_artifact(conn, %{"task_id" => task_id}) do
    case ContractRequest.decode_map(conn) do
      {:ok, body} ->
        task_id
        |> Workrooms.pin_artifact(conn.assigns.credential, body)
        |> then(&WorkroomError.respond(conn, &1))

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def inbox(conn, _params) do
    conn.assigns.credential
    |> Workrooms.list_inbox()
    |> then(&WorkroomError.respond(conn, &1))
  end

  defp page_opts(params) do
    with {:ok, after_seq} <- optional_integer(params["after_seq"]),
         {:ok, before_seq} <- optional_integer(params["before_seq"]),
         {:ok, to_seq} <- optional_integer(params["to_seq"]),
         {:ok, limit} <- optional_integer(params["limit"]) do
      {:ok, [after_seq: after_seq, before_seq: before_seq, to_seq: to_seq, limit: limit || 100]}
    end
  end

  defp optional_integer(nil), do: {:ok, nil}

  defp optional_integer(value) when is_binary(value) do
    case Integer.parse(value) do
      {parsed, ""} when parsed >= 0 -> {:ok, parsed}
      _other -> {:error, :invalid_pagination}
    end
  end

  defp optional_integer(value) when is_integer(value) and value >= 0, do: {:ok, value}
  defp optional_integer(_value), do: {:error, :invalid_pagination}

  defp integer(value) when is_binary(value) do
    case Integer.parse(value) do
      {parsed, ""} when parsed >= 1 -> {:ok, parsed}
      _other -> {:error, :invalid_seq}
    end
  end

  defp integer(value) when is_integer(value) and value >= 1, do: {:ok, value}
  defp integer(_value), do: {:error, :invalid_seq}

  defp optional_body(conn) do
    case conn.assigns[:raw_body] do
      empty when empty in ["", nil] ->
        {:ok, %{}}

      _body ->
        case ContractRequest.decode_map(conn) do
          {:ok, body} -> {:ok, body}
          {:error, code, message} -> {:error, {:malformed, code, message}}
        end
    end
  end
end
