defmodule SymmetryControlWeb.AuthController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Accounts
  alias SymmetryControl.Settings
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.SessionCookie
  alias SymmetryControlWeb.WireErrors

  def login_start(conn, _params) do
    case Protocol.decode(conn) do
      {:ok, attrs} ->
        case Accounts.start_login(attrs["code_challenge"], attrs["return_to"]) do
          {:ok, %{state: state, binding: binding, authorize_url: url, expires_at: expires_at}} ->
            conn
            |> SessionCookie.put_login(binding, Settings.login_transaction_max_age_seconds())
            |> Protocol.json(:created, %{
              "schema_version" => "symmetry.v2.login_start_response",
              "state" => state,
              "authorize_url" => url,
              "expires_at" => DateTime.to_iso8601(expires_at)
            })

          {:error, :entra_not_configured} ->
            WireErrors.error(conn, :entra_not_configured)
        end

      {:error, code, message} ->
        malformed(conn, code, message)
    end
  end

  def create_session(conn, _params) do
    case Protocol.decode(conn) do
      {:ok, attrs} ->
        binding = SessionCookie.read_login(conn)

        case Accounts.complete_login(attrs["state"], attrs["id_token"], binding) do
          {:ok, %{user: user, token: raw_token, session: session}} ->
            conn
            |> SessionCookie.delete_login()
            |> SessionCookie.put_session(raw_token, Settings.session_max_age_seconds())
            |> Protocol.json(:created, SessionCookie.auth_payload(user, raw_token, session.expires_at))

          {:error, reason} ->
            login_error(conn, reason)
        end

      {:error, code, message} ->
        malformed(conn, code, message)
    end
  end

  def show(conn, _params) do
    credential = conn.assigns.credential

    payload =
      credential.user
      |> SessionCookie.auth_payload(credential.raw_token, credential.expires_at)
      |> Map.put("group_revalidation_required", Accounts.group_revalidation_required?(credential))

    Protocol.json(conn, :ok, payload)
  end

  def logout(conn, _params) do
    credential = conn.assigns.credential
    _ = Accounts.revoke_session(credential.id, credential.user_id)

    conn
    |> SessionCookie.delete_session()
    |> send_resp(:no_content, "")
  end

  defp login_error(conn, {:entra, reason}) when reason in [:group_claim_unresolved, :group_required] do
    WireErrors.error(conn, reason, status: 403)
  end

  defp login_error(conn, {:entra, reason}) do
    WireErrors.error(conn, :token_rejected, status: 401, context: %{code: entra_code(reason)})
  end

  defp login_error(conn, :user_disabled), do: WireErrors.error(conn, :user_disabled)
  defp login_error(conn, :login_rejected), do: WireErrors.error(conn, :login_rejected)

  defp login_error(conn, reason)
       when reason in [
              :login_transaction_invalid,
              :login_transaction_consumed,
              :login_transaction_expired,
              :browser_binding_mismatch,
              :nonce_mismatch
            ] do
    WireErrors.error(conn, reason, status: 401)
  end

  defp login_error(conn, _reason), do: WireErrors.error(conn, :login_rejected)

  defp entra_code(:access_token_rejected_on_browser_login), do: "access_token_rejected_on_browser_login"
  defp entra_code(:authorized_party_mismatch), do: "authorized_party_mismatch"
  defp entra_code(:missing_subject), do: "missing_subject"
  defp entra_code(:jwks_stale), do: "jwks_stale"
  defp entra_code(:token_expired), do: "token_expired"
  defp entra_code(:token_invalid), do: "token_invalid"
  defp entra_code(:login_rejected), do: "login_rejected"
  defp entra_code(:token_not_yet_valid), do: "token_not_yet_valid"
  defp entra_code(:tenant_not_allowed), do: "tenant_not_allowed"
  defp entra_code(:issuer_mismatch), do: "issuer_mismatch"
  defp entra_code(:audience_mismatch), do: "audience_mismatch"
  defp entra_code(:unsupported_token_version), do: "unsupported_token_version"
  defp entra_code(_reason), do: "token_rejected"

  defp malformed(conn, code, message) do
    WireErrors.error(conn, Protocol.malformed_code(code),
      status: 400,
      context: %{class: to_string(code)},
      detail: message
    )
  end
end
