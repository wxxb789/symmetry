defmodule SymmetryControlWeb.UserSocket do
  use Phoenix.Socket

  alias SymmetryControl.Accounts

  channel "session:*", SymmetryControlWeb.SessionChannel

  @impl true
  def connect(params, socket, connect_info) do
    run_id = params["run_id"]

    with token when is_binary(token) <- connect_info[:auth_token] || header_token(connect_info),
         {:ok, credential} <- authenticate(token, run_id) do
      socket =
        socket
        |> Phoenix.Socket.assign(:credential_kind, credential.kind)
        |> Phoenix.Socket.assign(:credential_id, credential.id)
        |> Phoenix.Socket.assign(:raw_token, token)
        |> Phoenix.Socket.assign(:run_id, run_id)

      {:ok, socket}
    else
      _other -> :error
    end
  end

  defp authenticate("sym_run_" <> _rest = token, run_id) when is_binary(run_id),
    do: Accounts.authenticate_run(run_id, token)

  defp authenticate("sym_run_" <> _rest, _run_id), do: {:error, :missing_run_id}
  defp authenticate("sym_inst_" <> _rest = token, _run_id), do: Accounts.authenticate_instance(token)
  defp authenticate("sym_sess_" <> _rest = token, _run_id), do: Accounts.authenticate_session(token)
  defp authenticate("sym_recall_" <> _rest = token, _run_id), do: Accounts.authenticate_recall(token)
  defp authenticate(_token, _run_id), do: {:error, :credential_invalid}

  defp header_token(connect_info) do
    connect_info
    |> Map.get(:x_headers, [])
    |> Enum.find_value(fn
      {name, <<"Bearer ", token::binary>>} -> if String.downcase(name) == "authorization", do: token
      _other -> nil
    end)
  end

  @impl true
  def id(socket), do: "credential:#{socket.assigns.credential_kind}:#{socket.assigns.credential_id}"
end
