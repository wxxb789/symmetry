defmodule SymmetryControlWeb.PortalApiController do
  @moduledoc """
  Browser-session JSON endpoints for the Solid 2.0 portal surfaces.
  All projection reads and mutations require `:user_session_privileged`;
  mutations also pass `:csrf`.
  """

  use SymmetryControlWeb, :controller

  alias SymmetryControl.Portal.Archive
  alias SymmetryControl.Portal.Fleet
  alias SymmetryControl.Portal.Inbox
  alias SymmetryControl.Portal.Workspace
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

  @field_errors %{
    invalid_title: {"title", "invalid_title"},
    invalid_agent_profile: {"default_agent_profile", "invalid_agent_profile"},
    invalid_version: {"expected_lock_version", "invalid_version"},
    invalid_state: {"state", "invalid_state"}
  }

  def inbox(conn, _params) do
    respond(conn, Inbox.list_inbox(conn.assigns.credential))
  end

  def board(conn, params) do
    respond(conn, Workspace.list_board(conn.assigns.credential, params))
  end

  def create_task(conn, _params) do
    with {:ok, body} <- Protocol.decode(conn),
         {:ok, task} <- Workspace.create_task(conn.assigns.credential, body) do
      Protocol.json(conn, :created, task)
    else
      {:error, reason} ->
        respond_error(conn, reason)

      {:error, code, message} ->
        WireErrors.malformed(conn, code, message)
    end
  end

  def update_task_state(conn, %{"task_id" => task_id}) do
    with {:ok, %{"state" => state} = body} when is_binary(state) <- Protocol.decode(conn),
         {:ok, payload} <- Workspace.update_task_state(conn.assigns.credential, task_id, body) do
      respond(conn, {:ok, payload})
    else
      {:ok, _body} ->
        WireErrors.invalid_fields(conn, %{"state" => "invalid_state"}, code: "invalid_state", status: 422)

      {:error, reason} when is_atom(reason) ->
        respond_error(conn, reason)

      {:error, code, message} ->
        WireErrors.malformed(conn, code, message)
    end
  end

  def workroom_overview(conn, %{"workroom_id" => workroom_id}) do
    respond(conn, Workspace.workroom_overview(conn.assigns.credential, workroom_id))
  end

  def relay_invite(conn, %{"workroom_id" => workroom_id}) do
    case Protocol.decode(conn) do
      {:ok, body} -> respond(conn, Workspace.relay_invite(conn.assigns.credential, workroom_id, body))
      {:error, reason} when is_atom(reason) -> respond_error(conn, reason)
      {:error, code, message} -> WireErrors.malformed(conn, code, message)
    end
  end

  def sessions(conn, params) do
    respond(conn, Archive.list_sessions(conn.assigns.credential, params))
  end

  def session_turns(conn, %{"session_id" => session_id} = params) do
    respond(conn, Archive.session_turns(conn.assigns.credential, session_id, params))
  end

  def memory_notes(conn, params) do
    respond(conn, Archive.list_memory_notes(conn.assigns.credential, params))
  end

  def memory_note_revisions(conn, %{"note_id" => note_id} = params) do
    respond(conn, Archive.list_memory_note_revisions(conn.assigns.credential, note_id, params))
  end

  def pin_memory_note(conn, %{"note_id" => note_id}) do
    case Protocol.decode(conn) do
      {:ok, %{"pinned" => pinned} = body} when is_boolean(pinned) ->
        respond(conn, Archive.toggle_memory_pin(conn.assigns.credential, note_id, body))

      {:ok, _body} ->
        WireErrors.invalid_fields(conn, %{"pinned" => "invalid_request"})

      {:error, reason} when is_atom(reason) ->
        respond_error(conn, reason)

      {:error, code, message} ->
        WireErrors.malformed(conn, code, message)
    end
  end

  def fleet(conn, _params) do
    respond(conn, Fleet.fleet_overview(conn.assigns.credential))
  end

  defp respond(conn, {:ok, payload}), do: Protocol.json(conn, :ok, payload)
  defp respond(conn, {:error, reason}), do: respond_error(conn, reason)

  defp respond_error(conn, {:invalid_field, field, code}) do
    WireErrors.invalid_fields(conn, %{field => code}, code: code, status: 422)
  end

  defp respond_error(conn, reason) when is_atom(reason) do
    case Map.fetch(@field_errors, reason) do
      {:ok, {field, code}} -> WireErrors.invalid_fields(conn, %{field => code}, code: code, status: 422)
      :error -> WireErrors.error(conn, reason, status_override(reason))
    end
  end

  defp respond_error(conn, _reason), do: WireErrors.error(conn, :invalid_request)

  defp status_override(:invalid_param), do: [status: 400]
  defp status_override(:invalid_cursor), do: [status: 400]
  defp status_override(_reason), do: []
end
