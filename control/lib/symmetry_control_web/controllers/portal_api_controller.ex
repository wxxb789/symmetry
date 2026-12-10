defmodule SymmetryControlWeb.PortalApiController do
  @moduledoc """
  Browser-session JSON endpoints for the Solid 2.0 portal surfaces.
  All reads require `:user_session`; mutations also pass `:csrf`.
  """

  use SymmetryControlWeb, :controller

  alias SymmetryControl.Portal
  alias SymmetryControlWeb.ContractRequest

  def inbox(conn, _params) do
    respond(conn, Portal.list_inbox(conn.assigns.credential))
  end

  def board(conn, params) do
    respond(conn, Portal.list_board(conn.assigns.credential, params))
  end

  def create_task(conn, _params) do
    case ContractRequest.decode_map(conn) do
      {:ok, body} ->
        case Portal.create_task(conn.assigns.credential, body) do
          {:ok, task} -> conn |> put_status(:created) |> json(task)
          {:error, reason} -> error(conn, reason)
        end

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def update_task_state(conn, %{"task_id" => task_id}) do
    case ContractRequest.decode_map(conn) do
      {:ok, %{"state" => state}} when is_binary(state) ->
        respond(conn, Portal.update_task_state(conn.assigns.credential, task_id, state))

      {:ok, _} ->
        error(conn, :invalid_state)

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def workroom_overview(conn, %{"workroom_id" => workroom_id}) do
    respond(conn, Portal.workroom_overview(conn.assigns.credential, workroom_id))
  end

  def sessions(conn, params) do
    respond(conn, Portal.list_sessions(conn.assigns.credential, params))
  end

  def session_turns(conn, %{"session_id" => session_id} = params) do
    respond(conn, Portal.session_turns(conn.assigns.credential, session_id, params))
  end

  def memory_notes(conn, _params) do
    respond(conn, Portal.list_memory_notes(conn.assigns.credential))
  end

  def pin_memory_note(conn, %{"note_id" => note_id}) do
    case ContractRequest.decode_map(conn) do
      {:ok, %{"pinned" => pinned}} when is_boolean(pinned) ->
        respond(conn, Portal.toggle_memory_pin(conn.assigns.credential, note_id, pinned))

      {:ok, _} ->
        error(conn, :invalid_request)

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def fleet(conn, _params) do
    respond(conn, Portal.fleet_overview(conn.assigns.credential))
  end

  defp respond(conn, {:ok, payload}), do: json(conn, payload)
  defp respond(conn, {:error, reason}), do: error(conn, reason)

  defp error(conn, :forbidden), do: conn |> put_status(:forbidden) |> json(%{"error" => "forbidden"})
  defp error(conn, :not_found), do: conn |> put_status(:not_found) |> json(%{"error" => "not_found"})
  defp error(conn, :project_not_found), do: conn |> put_status(:not_found) |> json(%{"error" => "project_not_found"})
  defp error(conn, :invalid_title), do: conn |> put_status(:unprocessable_entity) |> json(%{"error" => "invalid_title"})
  defp error(conn, :invalid_state), do: conn |> put_status(:unprocessable_entity) |> json(%{"error" => "invalid_state"})
  defp error(conn, _), do: conn |> put_status(:bad_request) |> json(%{"error" => "invalid_request"})
end
