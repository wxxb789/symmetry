defmodule SymmetryControlWeb.SessionChannel do
  @moduledoc """
  Credential-bound WebSocket surface.

  Every join and every client message re-runs the same use-time credential check as HTTP,
  including lease expiry for run tokens and bounded group age. An independent timer repeats
  the check while the socket is idle, and revocation broadcasts `disconnect` to the
  credential's socket topic so an idle socket cannot outlive its credential.
  """

  use Phoenix.Channel

  alias SymmetryControl.Accounts

  @revalidate_interval_ms 60_000

  @impl true
  def join("session:" <> _topic, _payload, socket) do
    socket = assign(socket, :revalidate_ref, schedule_revalidation())

    case revalidate(socket) do
      :ok -> {:ok, socket}
      {:error, reason} -> {:error, %{error: code(reason)}}
    end
  end

  @impl true
  def handle_in("checkin", _payload, socket) do
    case revalidate(socket) do
      :ok -> {:reply, :ok, socket}
      {:error, reason} -> {:stop, :normal, {:error, %{error: code(reason)}}, socket}
    end
  end

  @impl true
  def handle_info(:revalidate, socket) do
    case revalidate(socket) do
      :ok -> {:noreply, assign(socket, :revalidate_ref, schedule_revalidation())}
      {:error, _reason} -> {:stop, :normal, socket}
    end
  end

  def handle_info(_message, socket), do: {:noreply, socket}

  defp schedule_revalidation, do: Process.send_after(self(), :revalidate, @revalidate_interval_ms)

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

  defp code(:user_disabled), do: "user_disabled"
  defp code(:credential_revoked), do: "credential_revoked"
  defp code(:credential_expired), do: "credential_expired"
  defp code(:lease_expired), do: "credential_expired"
  defp code(:parent_revoked), do: "credential_revoked"
  defp code(:group_revalidation_required), do: "group_revalidation_required"
  defp code(_reason), do: "unauthenticated"
end
