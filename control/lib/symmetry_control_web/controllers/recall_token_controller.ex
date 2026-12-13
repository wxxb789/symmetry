defmodule SymmetryControlWeb.RecallTokenController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Accounts
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

  def create(conn, _params) do
    case Protocol.decode(conn) do
      {:ok, attrs} ->
        ttl = attrs["expires_in_seconds"] || 3_600

        case Accounts.create_recall_token(conn.assigns.credential, ttl) do
          {:ok, %{token: token, raw_token: raw_token}} ->
            Protocol.json(conn, :created, %{
              "token" => raw_token,
              "expires_at" => DateTime.to_iso8601(token.expires_at)
            })

          {:error, :unauthorized} ->
            WireErrors.error(conn, :unauthorized_credential_class)

          {:error, _reason} ->
            WireErrors.error(conn, :recall_token_rejected)
        end

      {:error, code, message} ->
        malformed(conn, code, message)
    end
  end

  defp malformed(conn, code, message) do
    WireErrors.error(conn, Protocol.malformed_code(code),
      status: 400,
      context: %{class: to_string(code)},
      detail: message
    )
  end
end
