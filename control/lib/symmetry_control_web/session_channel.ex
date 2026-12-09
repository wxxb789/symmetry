defmodule SymmetryControlWeb.SessionChannel do
  @moduledoc """
  Credential-bound WebSocket surface.

  Every join and every client message re-runs the same use-time credential check
  as HTTP, so revocation rejects the next WebSocket request without waiting for
  the transport heartbeat.
  """

  use Phoenix.Channel

  alias SymmetryControl.Accounts

  @impl true
  def join("session:" <> _topic, _payload, socket) do
    case reauthenticate(socket) do
      {:ok, _credential} -> {:ok, socket}
      {:error, reason} -> {:error, %{error: code(reason)}}
    end
  end

  @impl true
  def handle_in("checkin", _payload, socket) do
    case reauthenticate(socket) do
      {:ok, _credential} -> {:reply, :ok, socket}
      {:error, reason} -> {:stop, :normal, {:error, %{error: code(reason)}}, socket}
    end
  end

  defp reauthenticate(socket) do
    raw_token = socket.assigns.raw_token

    case socket.assigns.credential_kind do
      :user_session -> Accounts.authenticate_session(raw_token)
      :instance_token -> Accounts.authenticate_instance(raw_token)
      :recall_mcp_token -> Accounts.authenticate_recall(raw_token)
      :run_token -> Accounts.authenticate_run(socket.assigns.run_id, raw_token)
    end
  end

  defp code(:user_disabled), do: "user_disabled"
  defp code(:credential_revoked), do: "credential_revoked"
  defp code(:credential_expired), do: "credential_expired"
  defp code(:parent_revoked), do: "credential_revoked"
  defp code(_reason), do: "unauthenticated"
end
