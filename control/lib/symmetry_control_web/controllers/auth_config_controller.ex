defmodule SymmetryControlWeb.AuthConfigController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Settings
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

  def show(conn, _params) do
    tenant_id = Settings.entra(:tenant_id)
    client_id = Settings.client_id()

    if is_binary(tenant_id) and is_binary(client_id) do
      payload =
        maybe_put_jwks_url(
          %{
            "schema_version" => "symmetry.v2.auth_config",
            "authority_url" => Settings.issuer_for_tid(tenant_id),
            "client_id" => client_id,
            "tenant_id" => tenant_id,
            "browser_scopes" => ["openid", "profile", "email"],
            "enroll_scope" => "api://#{client_id}/Instance.Enroll"
          },
          Settings.jwks_url()
        )

      Protocol.json(conn, :ok, payload)
    else
      WireErrors.error(conn, :entra_not_configured)
    end
  end

  defp maybe_put_jwks_url(payload, "https://" <> _rest = url), do: Map.put(payload, "jwks_url", url)
  defp maybe_put_jwks_url(payload, _url), do: payload
end
