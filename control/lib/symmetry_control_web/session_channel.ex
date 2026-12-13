defmodule SymmetryControlWeb.SessionChannel do
  @moduledoc """
  Credential-bound WebSocket surface.

  `join/3` runs the same use-time credential check as HTTP, including lease expiry for
  run tokens and bounded group age. `SymmetryControlWeb.UserSocketTransport` revalidates
  every frame and repeats the check on its transport timer; the channel subscribes to
  its credential's socket topic so a revocation `disconnect` closes it immediately.
  """

  use Phoenix.Channel

  alias Phoenix.Socket.Broadcast
  alias SymmetryControl.Accounts
  alias SymmetryControlWeb.Endpoint
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.UserSocket
  alias SymmetryControlWeb.WireErrors

  @impl true
  def join("session:" <> _topic, payload, socket) do
    with :ok <- Protocol.check_join(socket.topic || "session:unknown", payload) do
      case revalidate(socket) do
        :ok ->
          :ok = Endpoint.subscribe(UserSocket.id(socket))
          {:ok, socket}

        {:error, reason} ->
          WireErrors.channel_error(session_code(reason))
      end
    end
  end

  @impl true
  def handle_in("checkin", payload, socket) do
    case Protocol.decode_channel(socket.topic || "session:unknown", "checkin", payload) do
      {:ok, _validated} -> {:reply, :ok, socket}
      {:error, :unknown_event, _detail} -> {:reply, WireErrors.channel_error(:unknown_event), socket}
      {:error, :invalid_request, detail} -> {:reply, WireErrors.channel_error("invalid_request", detail: detail), socket}
    end
  end

  def handle_in(_event, _payload, socket) do
    {:reply, WireErrors.channel_error(:unknown_event), socket}
  end

  @impl true
  def handle_info(%Broadcast{event: "disconnect"}, socket) do
    push(socket, "session_disconnect", %{"reason" => "credential_revoked"})
    {:stop, :normal, socket}
  end

  def handle_info(_message, socket), do: {:noreply, socket}

  defp revalidate(socket) do
    with {:ok, credential} <- authenticate(socket),
         :ok <- live(credential) do
      fresh_groups(credential)
    end
  end

  defp authenticate(socket) do
    raw_token = socket.assigns.raw_token

    case socket.assigns.credential_kind do
      :user_session -> authenticate_session(raw_token)
      :instance_token -> Accounts.authenticate_instance(raw_token)
      :recall_mcp_token -> Accounts.authenticate_recall(raw_token)
      :run_token -> Accounts.authenticate_run(socket.assigns.run_id, raw_token)
    end
  end

  defp authenticate_session("sym_ws_" <> _rest = token), do: Accounts.authenticate_ws_grant(token)
  defp authenticate_session(_token), do: {:error, :credential_invalid}

  defp live(credential) do
    if Accounts.live_run_credential?(credential), do: :ok, else: {:error, :lease_expired}
  end

  defp fresh_groups(credential) do
    if Accounts.group_revalidation_required?(credential), do: {:error, :group_revalidation_required}, else: :ok
  end

  defp session_code(:lease_expired), do: :credential_expired
  defp session_code(:credential_invalid), do: :unauthenticated
  defp session_code(:credential_revoked), do: :credential_revoked
  defp session_code(:parent_revoked), do: :credential_revoked
  defp session_code(:parent_expired), do: :credential_revoked
  defp session_code(:user_disabled), do: :user_disabled
  defp session_code(:group_revalidation_required), do: :group_revalidation_required
  defp session_code(_reason), do: :unauthenticated
end
