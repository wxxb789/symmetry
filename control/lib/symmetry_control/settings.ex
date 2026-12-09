defmodule SymmetryControl.Settings do
  @moduledoc """
  Runtime configuration access for v2 auth, session cookies, key rings, and contract paths.

  Entra, cookie, and vault settings are read at call time so a release can rotate tenants,
  the public origin, or a cipher key without recompiling the auth boundary. Boot-time
  validation pins GUID identifiers, the exact v2 issuer, fixed-tenant JWKS pinning, the
  loopback development exception, and the production bypass refusal.
  """

  @guid_regex ~r/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/
  @max_clock_skew_seconds 60
  @ws_grant_seconds 300
  @default_group_revalidation_seconds 86_400
  @default_jwks_max_key_age_seconds 86_400
  @default_jwks_refresh_interval_ms 900_000

  def entra, do: Application.get_env(:symmetry_control, :entra, [])
  def entra(key, default \\ nil), do: Keyword.get(entra(), key, default)

  def client_id, do: entra(:client_id)

  def guid?(value), do: is_binary(value) and Regex.match?(@guid_regex, value)

  def tenant_ids do
    [entra(:tenant_id) | List.wrap(entra(:allowed_tenant_ids))]
    |> Enum.reject(&(&1 in [nil, ""]))
    |> Enum.uniq()
  end

  def issuer_for_tid(tid), do: "https://login.microsoftonline.com/#{tid}/v2.0"

  def required_group_id do
    case entra(:required_group_id) do
      value when is_binary(value) -> if String.trim(value) == "", do: nil, else: String.trim(value)
      value -> value
    end
  end

  def clock_skew_seconds, do: entra(:clock_skew_seconds, 60)

  def group_revalidation_seconds, do: entra(:group_revalidation_seconds, @default_group_revalidation_seconds)

  def jwks_url, do: entra(:jwks_url)

  def jwks_max_key_age_seconds, do: entra(:jwks_max_key_age_seconds, @default_jwks_max_key_age_seconds)

  def jwks_refresh_interval_ms, do: entra(:jwks_refresh_interval_ms, @default_jwks_refresh_interval_ms)

  def ws_grant_seconds, do: entra(:ws_grant_seconds, @ws_grant_seconds)

  def enrollment_rate_limit_per_hour, do: entra(:enrollment_rate_limit_per_hour, 20)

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

  def allow_loopback_jwks? do
    Application.get_env(:symmetry_control, :allow_loopback_jwks, false) == true
  end

  @doc """
  Raises unless the configured Entra surface is a single pinned v2 tenant.

  A fixed-tenant deployment keeps one issuer-specific JWKS source, so per-key issuer
  validation is unnecessary. Multi-tenant configuration is rejected until the signing
  key issuer rule can be enforced for each `kid`.
  """
  def validate_entra! do
    client_id = client_id()
    tenant_id = entra(:tenant_id)
    tenant_ids = tenant_ids()
    required_group_id = required_group_id()

    if !guid?(client_id), do: invalid!(:client_id, client_id)
    if !guid?(tenant_id), do: invalid!(:tenant_id, tenant_id)

    for tid <- tenant_ids, not guid?(tid), do: invalid!(:allowed_tenant_ids, tid)

    if length(tenant_ids) > 1 do
      raise "ENTRA_ALLOWED_TENANT_IDS must name only the fixed tenant #{tenant_id}; " <>
              "multi-tenant key issuer pinning is not implemented"
    end

    case entra(:issuer) do
      nil -> :ok
      issuer -> if issuer != issuer_for_tid(tenant_id), do: invalid!(:issuer, issuer)
    end

    if !(required_group_id in [nil] or guid?(required_group_id)),
      do: invalid!(:required_group_id, required_group_id)

    if clock_skew_seconds() > @max_clock_skew_seconds,
      do: invalid!(:clock_skew_seconds, clock_skew_seconds())

    case jwks_url() do
      nil -> :ok
      url -> validate_jwks_url!(url)
    end

    :ok
  end

  defp validate_jwks_url!(url) do
    tenant_id = entra(:tenant_id)
    expected_path = "/#{tenant_id}/discovery/v2.0/keys"

    case URI.parse(url) do
      %URI{scheme: "https", host: "login.microsoftonline.com", path: ^expected_path} ->
        :ok

      %URI{scheme: "http", host: host} when host in ["localhost", "127.0.0.1", "::1"] ->
        if allow_loopback_jwks?() do
          :ok
        else
          invalid!(:jwks_url, url)
        end

      _other ->
        invalid!(:jwks_url, url)
    end
  end

  defp invalid!(key, value) do
    raise ArgumentError, "invalid Entra setting #{inspect(key)}: #{inspect(value)}"
  end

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
