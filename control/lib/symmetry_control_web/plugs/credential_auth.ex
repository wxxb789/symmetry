defmodule SymmetryControlWeb.Plugs.CredentialAuth do
  @moduledoc """
  Resolves exactly the credential classes a route accepts and re-checks the
  durable row, its owning user, and any parent credential on every request.
  """

  @behaviour Plug

  import Plug.Conn

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Settings
  alias SymmetryControlWeb.SessionCookie

  @impl true
  def init(opts) do
    %{kinds: Keyword.fetch!(opts, :kinds), privileged: Keyword.get(opts, :privileged, false)}
  end

  @impl true
  def call(conn, %{kinds: kinds, privileged: privileged}) do
    with {:ok, credential} <- authenticate(conn, kinds),
         :ok <- check_privilege(credential, privileged) do
      assign(conn, :credential, credential)
    else
      {:error, reason} -> reject(conn, reason)
    end
  end

  def authenticate(conn, kinds) do
    cookie = SessionCookie.read_session(conn)

    cond do
      :user_session in kinds and is_binary(cookie) ->
        normalize(Accounts.authenticate_session(cookie))

      credential = bearer(conn) ->
        authenticate_bearer(conn, credential, kinds)

      true ->
        {:error, :missing_credential}
    end
  end

  defp authenticate_bearer(_conn, "sym_inst_" <> _rest = token, kinds) do
    if :instance_token in kinds,
      do: normalize(Accounts.authenticate_instance(token)),
      else: {:error, :unauthorized_credential_class}
  end

  defp authenticate_bearer(_conn, "sym_sess_" <> _rest = token, kinds) do
    if :user_session in kinds,
      do: normalize(Accounts.authenticate_session(token)),
      else: {:error, :unauthorized_credential_class}
  end

  defp authenticate_bearer(_conn, "sym_recall_" <> _rest = token, kinds) do
    if :recall_mcp_token in kinds,
      do: normalize(Accounts.authenticate_recall(token)),
      else: {:error, :unauthorized_credential_class}
  end

  defp authenticate_bearer(conn, "sym_run_" <> _rest = token, kinds) do
    if :run_token in kinds do
      run_id = conn.path_params["run_id"] || conn.path_params["id"]
      normalize(Accounts.authenticate_run(run_id || "", token))
    else
      {:error, :unauthorized_credential_class}
    end
  end

  defp authenticate_bearer(_conn, _token, _kinds), do: {:error, :credential_invalid}

  defp normalize({:ok, credential}), do: {:ok, credential}
  defp normalize({:error, reason}), do: {:error, reason}

  defp check_privilege(_credential, false), do: :ok

  defp check_privilege(%Credential{} = credential, true) do
    if Accounts.group_revalidation_required?(credential) do
      {:error, :group_revalidation_required}
    else
      :ok
    end
  end

  defp bearer(conn) do
    case get_req_header(conn, "authorization") do
      [<<"Bearer ", token::binary>>] -> token
      [<<"bearer ", token::binary>>] -> token
      _other -> nil
    end
  end

  defp reject(conn, reason) do
    {status, code} = error_for(reason)

    conn
    |> put_status(status)
    |> Phoenix.Controller.json(%{"error" => code})
    |> halt()
  end

  def error_for(:missing_credential), do: {401, "unauthenticated"}
  def error_for(:credential_not_found), do: {401, "unauthenticated"}
  def error_for(:credential_invalid), do: {401, "unauthenticated"}
  def error_for(:credential_expired), do: {401, "credential_expired"}
  def error_for(:credential_revoked), do: {401, "credential_revoked"}
  def error_for(:parent_revoked), do: {401, "credential_revoked"}
  def error_for(:parent_expired), do: {401, "credential_revoked"}
  def error_for(:user_disabled), do: {403, "user_disabled"}
  def error_for(:unauthorized_credential_class), do: {403, "unauthorized_credential_class"}
  def error_for(:group_revalidation_required), do: {403, "group_revalidation_required"}
  def error_for(_other), do: {401, "unauthenticated"}

  def settings_cookie_name, do: Settings.session_cookie_name()
end
