defmodule SymmetryControl.SettingsTest do
  # async: false - rewrites the global :entra and :allow_loopback_jwks application env.
  use ExUnit.Case, async: false

  import SymmetryControl.TestEnv

  alias SymmetryControl.Settings

  @tenant "11111111-2222-3333-4444-555555555555"
  @other "33333333-4444-5555-6666-777777777777"
  @group "22222222-3333-4444-5555-666666666666"
  @keys "https://login.microsoftonline.com/#{@tenant}/discovery/v2.0/keys"

  defp configure(overrides) do
    base = [
      tenant_id: @tenant,
      allowed_tenant_ids: [],
      client_id: @tenant,
      required_group_id: nil,
      clock_skew_seconds: 60,
      jwks_url: @keys,
      issuer: "https://login.microsoftonline.com/#{@tenant}/v2.0"
    ]

    put_env(:entra, Keyword.merge(base, overrides))
  end

  test "a blank required group means none; a GUID is kept and passes boot validation" do
    for {configured, expected} <- [{nil, nil}, {"", nil}, {"   ", nil}, {@group, @group}] do
      configure(required_group_id: configured)
      assert Settings.required_group_id() == expected
      assert :ok = Settings.validate_entra!()
    end
  end

  test "boot rejects anything but a single pinned v2 tenant" do
    for {override, error, message} <- [
          {[client_id: "not-a-guid"], ArgumentError, ~r/client_id/},
          {[issuer: "https://sts.windows.net/#{@tenant}/"], ArgumentError, ~r/issuer/},
          {[allowed_tenant_ids: [@other]], RuntimeError, ~r/fixed tenant/},
          {[clock_skew_seconds: 61], ArgumentError, ~r/clock_skew_seconds/}
        ] do
      configure(override)
      assert_raise error, message, &Settings.validate_entra!/0
    end
  end

  test "the JWKS URL is pinned to the tenant; loopback http needs the explicit opt-in" do
    loopback = "http://127.0.0.1:4009/jwks"

    for {url, allow_loopback?, result} <- [
          {@keys, false, :ok},
          {"http://keys.example.com/jwks", true, :rejected},
          {"https://evil.example.com/#{@tenant}/discovery/v2.0/keys", true, :rejected},
          {"https://login.microsoftonline.com/#{@other}/discovery/v2.0/keys", true, :rejected},
          {loopback, true, :ok},
          {loopback, false, :rejected}
        ] do
      configure(jwks_url: url)
      put_env(:allow_loopback_jwks, allow_loopback?)

      case result do
        :ok -> assert :ok = Settings.validate_entra!()
        :rejected -> assert_raise ArgumentError, ~r/jwks_url/, &Settings.validate_entra!/0
      end
    end
  end
end
