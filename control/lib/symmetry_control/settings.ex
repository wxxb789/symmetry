defmodule SymmetryControl.Settings do
  @moduledoc """
  Runtime configuration access for v2 auth, session cookies, and contract paths.

  Entra and cookie settings are read at call time so a release can rotate tenants
  or the public origin without recompiling the auth boundary.
  """

  @default_group_revalidation_seconds 86_400

  def entra, do: Application.get_env(:symmetry_control, :entra, [])
  def entra(key, default \\ nil), do: Keyword.get(entra(), key, default)

  def client_id, do: entra(:client_id)

  def tenant_ids do
    [entra(:tenant_id) | List.wrap(entra(:allowed_tenant_ids))]
    |> Enum.reject(&(&1 in [nil, ""]))
    |> Enum.uniq()
  end

  def issuer_for_tid(tid), do: "https://login.microsoftonline.com/#{tid}/v2.0"

  def required_group_id, do: entra(:required_group_id)

  def clock_skew_seconds, do: entra(:clock_skew_seconds, 60)

  def group_revalidation_seconds, do: entra(:group_revalidation_seconds, @default_group_revalidation_seconds)

  def jwks_url, do: entra(:jwks_url)

  def session(key, default \\ nil) do
    :symmetry_control
    |> Application.get_env(:session, [])
    |> Keyword.get(key, default)
  end

  def public_origin, do: :public_origin |> session("http://localhost:4000") |> String.trim_trailing("/")

  def secure_cookies?, do: session(:secure_cookies, false) == true

  def session_cookie_name, do: cookie_name("sym_sess")
  def login_cookie_name, do: cookie_name("sym_login")

  defp cookie_name(name), do: if(secure_cookies?(), do: "__Host-" <> name, else: name)

  def session_max_age_seconds, do: session(:session_max_age_seconds, 604_800)

  def login_transaction_max_age_seconds, do: session(:login_transaction_max_age_seconds, 300)

  def dev_auth_bypass?, do: Application.get_env(:symmetry_control, :dev_auth_bypass, false) == true

  def contracts_dir do
    Application.get_env(:symmetry_control, :contracts, [])[:directory] ||
      System.get_env("SYMMETRY_CONTRACTS_DIR") ||
      Path.expand("../../contracts", File.cwd!())
  end

  def secret_key_base do
    :symmetry_control
    |> Application.get_env(SymmetryControlWeb.Endpoint, [])
    |> Keyword.get(:secret_key_base)
    |> case do
      nil -> raise "SymmetryControlWeb.Endpoint secret_key_base is not configured"
      secret -> secret
    end
  end
end
