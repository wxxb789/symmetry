if Mix.env() in [:dev, :test] do
  defmodule SymmetryControlWeb.DevAuthController do
    @moduledoc """
    Loopback development login, compiled only for `:dev` and `:test`.

    Production builds do not contain this module or its route.
    """

    use SymmetryControlWeb, :controller

    alias SymmetryControl.Accounts
    alias SymmetryControl.Repo
    alias SymmetryControl.Settings
    alias SymmetryControlWeb.Protocol
    alias SymmetryControlWeb.SessionCookie
    alias SymmetryControlWeb.WireErrors

    @claims %{
      "tid" => "dev",
      "oid" => "dev-user",
      "email" => "dev@localhost",
      "name" => "Dev User"
    }

    def create(conn, _params) do
      with :ok <- enabled(),
           :ok <- loopback(conn),
           {:ok, user} <- Repo.transaction(fn -> Accounts.upsert_user!(@claims) end),
           {:ok, session, raw_token} <- Accounts.create_session(user) do
        conn
        |> SessionCookie.put_session(raw_token, Settings.session_max_age_seconds())
        |> Protocol.json(:created, SessionCookie.auth_payload(user, raw_token, session.expires_at))
      else
        {:error, :disabled} -> WireErrors.error(conn, :not_found)
        {:error, :not_loopback} -> WireErrors.error(conn, :not_found)
        {:error, _reason} -> WireErrors.error(conn, :dev_login_failed)
      end
    end

    defp enabled do
      if Settings.dev_auth_bypass?(), do: :ok, else: {:error, :disabled}
    end

    defp loopback(conn) do
      if conn.remote_ip in [{127, 0, 0, 1}, {0, 0, 0, 0, 0, 0, 0, 1}], do: :ok, else: {:error, :not_loopback}
    end
  end
end
