defmodule SymmetryControlWeb.UserSocket do
  use Phoenix.Socket

  alias SymmetryControl.Accounts

  channel "session:*", SymmetryControlWeb.SessionChannel
  channel "workroom:*", SymmetryControlWeb.WorkroomChannel
  channel "fleet:*", SymmetryControlWeb.FleetChannel

  @impl true
  def connect(params, socket, connect_info) do
    run_id = params["run_id"]

    with token when is_binary(token) <- transport_token(connect_info, params),
         {:ok, credential} <- authenticate(token, run_id),
         :ok <- check_live_and_groups(credential) do
      socket =
        socket
        |> Phoenix.Socket.assign(:credential_kind, credential.kind)
        |> Phoenix.Socket.assign(:credential_id, credential.id)
        |> Phoenix.Socket.assign(:credential, credential)
        |> Phoenix.Socket.assign(:user_id, credential.user_id)
        |> Phoenix.Socket.assign(:instance_id, credential.instance_id)
        |> Phoenix.Socket.assign(:raw_token, token)
        |> Phoenix.Socket.assign(:run_id, run_id)

      {:ok, socket}
    else
      _other -> :error
    end
  end

  # Override Phoenix.Socket.Transport lifecycle callbacks so expiry, revocation, and
  # heartbeat enforcement happen at the WebSocket transport layer—even for sockets
  # that never join a channel.
  def revalidate_transport(socket) do
    with {:ok, credential} <- authenticate(socket.assigns.raw_token, socket.assigns.run_id) do
      check_live_and_groups(credential)
    end
  end

  # Long-lived bearers (`sym_inst_`, `sym_recall_`, `sym_run_`) must travel via Phoenix's
  # subprotocol/header auth_token, never URL query strings that land in proxy access logs.
  # Only short-lived WS grants (`sym_ws_`) are permitted via query param if auth_token is absent.
  defp transport_token(connect_info, params) do
    case connect_info[:auth_token] do
      token when is_binary(token) and token != "" ->
        token

      _none ->
        case params["token"] || params["access_token"] do
          "sym_ws_" <> _rest = grant -> grant
          _other -> nil
        end
    end
  end

  defp check_live_and_groups(credential) do
    cond do
      not Accounts.live_run_credential?(credential) -> {:error, :lease_expired}
      Accounts.group_revalidation_required?(credential) -> {:error, :group_revalidation_required}
      true -> :ok
    end
  end

  defp authenticate("sym_ws_" <> _rest = token, _run_id), do: Accounts.authenticate_ws_grant(token)

  defp authenticate("sym_run_" <> _rest = token, run_id) when is_binary(run_id),
    do: Accounts.authenticate_run(run_id, token)

  defp authenticate("sym_run_" <> _rest, _run_id), do: {:error, :missing_run_id}
  defp authenticate("sym_inst_" <> _rest = token, _run_id), do: Accounts.authenticate_instance(token)
  defp authenticate("sym_recall_" <> _rest = token, _run_id), do: Accounts.authenticate_recall(token)
  defp authenticate(_token, _run_id), do: {:error, :credential_invalid}

  @impl true
  def id(socket), do: Accounts.socket_topic(socket.assigns.credential_kind, socket.assigns.credential_id)
end
