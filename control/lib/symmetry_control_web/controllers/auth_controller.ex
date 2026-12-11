defmodule SymmetryControlWeb.AuthController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Accounts
  alias SymmetryControl.Settings
  alias SymmetryControlWeb.ContractRequest
  alias SymmetryControlWeb.SessionCookie

  def login_start(conn, _params) do
    case ContractRequest.decode(conn, :login_start_request) do
      {:ok, attrs} ->
        case Accounts.start_login(attrs["code_challenge"], attrs["return_to"]) do
          {:ok, %{state: state, binding: binding, authorize_url: url, expires_at: expires_at}} ->
            conn
            |> SessionCookie.put_login(binding, Settings.login_transaction_max_age_seconds())
            |> put_status(:created)
            |> json(%{
              "schema_version" => "symmetry.v2.login_start_response",
              "state" => state,
              "authorize_url" => url,
              "expires_at" => DateTime.to_iso8601(expires_at)
            })

          {:error, :entra_not_configured} ->
            error(conn, :service_unavailable, "entra_not_configured")
        end

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def create_session(conn, _params) do
    case ContractRequest.decode(conn, :login_session_request) do
      {:ok, attrs} ->
        binding = SessionCookie.read_login(conn)

        case Accounts.complete_login(attrs["state"], attrs["id_token"], binding) do
          {:ok, %{user: user, token: raw_token, session: session}} ->
            conn
            |> SessionCookie.delete_login()
            |> SessionCookie.put_session(raw_token, Settings.session_max_age_seconds())
            |> put_status(:created)
            |> json(SessionCookie.auth_payload(user, raw_token, session.expires_at))

          {:error, reason} ->
            login_error(conn, reason)
        end

      {:error, code, message} ->
        ContractRequest.malformed(conn, code, message)
    end
  end

  def show(conn, _params) do
    credential = conn.assigns.credential

    payload =
      credential.user
      |> SessionCookie.auth_payload(credential.raw_token, credential.expires_at)
      |> Map.put("group_revalidation_required", Accounts.group_revalidation_required?(credential))

    json(conn, payload)
  end

  def logout(conn, _params) do
    credential = conn.assigns.credential
    _ = Accounts.revoke_session(credential.id, credential.user_id)

    conn
    |> SessionCookie.delete_session()
    |> send_resp(:no_content, "")
  end

  defp login_error(conn, {:entra, reason}) when reason in [:group_claim_unresolved, :group_required] do
    error(conn, :forbidden, Atom.to_string(reason))
  end

  defp login_error(conn, {:entra, reason}) do
    conn
    |> put_status(:unauthorized)
    |> json(%{"error" => "token_rejected", "code" => Atom.to_string(reason)})
  end

  defp login_error(conn, :user_disabled), do: error(conn, :forbidden, "user_disabled")

  defp login_error(conn, reason)
       when reason in [
              :login_transaction_invalid,
              :login_transaction_consumed,
              :login_transaction_expired,
              :browser_binding_mismatch,
              :nonce_mismatch
            ] do
    error(conn, :unauthorized, Atom.to_string(reason))
  end

  defp login_error(conn, _reason), do: error(conn, :unauthorized, "login_rejected")

  defp error(conn, status, code) do
    conn
    |> put_status(status)
    |> json(%{"error" => code})
  end
end
