defmodule SymmetryControlWeb.WsGrantController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Accounts

  def create(conn, _params) do
    case Accounts.create_ws_grant(conn.assigns.credential) do
      {:ok, %{token: token, expires_at: expires_at}} ->
        conn
        |> put_status(:created)
        |> json(%{"token" => token, "expires_at" => DateTime.to_iso8601(expires_at)})

      {:error, :unauthorized} ->
        conn |> put_status(:forbidden) |> json(%{"error" => "unauthorized_credential_class"})
    end
  end
end
