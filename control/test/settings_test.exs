defmodule SymmetryControl.SettingsTest do
  use ExUnit.Case, async: false

  alias SymmetryControl.Settings

  @tenant "11111111-2222-3333-4444-555555555555"

  setup do
    previous = Application.get_env(:symmetry_control, :entra)
    on_exit(fn -> Application.put_env(:symmetry_control, :entra, previous) end)
    :ok
  end

  test "blank and omitted required group ids normalize to nil" do
    configure(required_group_id: nil)
    assert Settings.required_group_id() == nil

    configure(required_group_id: "")
    assert Settings.required_group_id() == nil

    configure(required_group_id: "   ")
    assert Settings.required_group_id() == nil
  end

  test "a configured group id stays fail-closed and is returned verbatim" do
    group = "22222222-3333-4444-5555-666666666666"
    configure(required_group_id: group)

    assert Settings.required_group_id() == group
    assert :ok = Settings.validate_entra!()
  end

  test "boot validation rejects non-GUID identifiers and a non-v2 issuer" do
    configure(client_id: "not-a-guid")
    assert_raise ArgumentError, ~r/client_id/, fn -> Settings.validate_entra!() end

    configure(issuer: "https://sts.windows.net/#{@tenant}/")
    assert_raise ArgumentError, ~r/issuer/, fn -> Settings.validate_entra!() end
  end

  test "boot validation rejects multi-tenant configuration" do
    configure(allowed_tenant_ids: ["33333333-4444-5555-6666-777777777777"])
    assert_raise RuntimeError, ~r/fixed tenant/, fn -> Settings.validate_entra!() end
  end

  test "boot validation rejects an insecure non-loopback JWKS URL and a wide clock skew" do
    configure(jwks_url: "http://keys.example.com/jwks")
    assert_raise ArgumentError, ~r/jwks_url/, fn -> Settings.validate_entra!() end

    configure(jwks_url: "https://evil.example.com/jwks")
    assert_raise ArgumentError, ~r/jwks_url/, fn -> Settings.validate_entra!() end

    configure(jwks_url: "https://login.microsoftonline.com/33333333-4444-5555-6666-777777777777/discovery/v2.0/keys")
    assert_raise ArgumentError, ~r/jwks_url/, fn -> Settings.validate_entra!() end

    configure(jwks_url: "https://login.microsoftonline.com/#{@tenant}/discovery/v2.0/keys", clock_skew_seconds: 600)
    assert_raise ArgumentError, ~r/clock_skew_seconds/, fn -> Settings.validate_entra!() end
  end

  test "boot validation rejects loopback JWKS URL when allow_loopback_jwks is false (production)" do
    previous_allow = Application.get_env(:symmetry_control, :allow_loopback_jwks)
    Application.put_env(:symmetry_control, :allow_loopback_jwks, false)
    on_exit(fn -> Application.put_env(:symmetry_control, :allow_loopback_jwks, previous_allow) end)

    configure(jwks_url: "http://127.0.0.1:4009/jwks")
    assert_raise ArgumentError, ~r/jwks_url/, fn -> Settings.validate_entra!() end
  end

  defp configure(overrides) do
    base = [
      tenant_id: @tenant,
      allowed_tenant_ids: [],
      client_id: @tenant,
      required_group_id: nil,
      clock_skew_seconds: 60,
      jwks_url: "https://login.microsoftonline.com/#{@tenant}/discovery/v2.0/keys",
      issuer: "https://login.microsoftonline.com/#{@tenant}/v2.0"
    ]

    Application.put_env(:symmetry_control, :entra, Keyword.merge(base, overrides))
  end
end
