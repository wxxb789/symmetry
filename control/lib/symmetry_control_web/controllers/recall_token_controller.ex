defmodule SymmetryControlWeb.RecallTokenController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Accounts
  alias SymmetryControlWeb.ContractRequest

  def create(conn, _params) do
    case ContractRequest.decode(conn, :recall_token_request) do
      {:ok, attrs} ->
        ttl = attrs["expires_in_seconds"] || 3_600

        case Accounts.create_recall_token(conn.assigns.credential, ttl) do
          {:ok, %{token: token, raw_token: raw_token}} ->
            conn
            |> put_status(:created)
            |> json(%{
              "token" => raw_token,
              "expires_at" => DateTime.to_iso8601(token.expires_at)
            })

          {:error, :unauthorized} ->
            conn |> put_status(:forbidden) |> json(%{"error" => "unauthorized_credential_class"})

          {:error, _reason} ->
            conn |> put_status(:unprocessable_entity) |> json(%{"error" => "recall_token_rejected"})
        end

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end
end
