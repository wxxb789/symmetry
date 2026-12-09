defmodule SymmetryControlWeb.RecallTokenController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Accounts

  def create(conn, params) do
    ttl = parse_ttl(params["expires_in_seconds"])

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
  end

  defp parse_ttl(value) when is_integer(value) and value > 0 and value <= 43_200, do: value
  defp parse_ttl(_value), do: 3_600
end
