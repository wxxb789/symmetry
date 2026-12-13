defmodule SymmetryControlWeb.WsGrantController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Accounts
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

  def create(conn, _params) do
    case Accounts.create_ws_grant(conn.assigns.credential) do
      {:ok, %{token: token, expires_at: expires_at}} ->
        Protocol.json(conn, :created, %{"token" => token, "expires_at" => DateTime.to_iso8601(expires_at)})

      {:error, :unauthorized} ->
        WireErrors.error(conn, :unauthorized_credential_class)
    end
  end
end
