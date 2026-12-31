defmodule SymmetryControlWeb.AuthConfigTest do
  use SymmetryControlWeb.ConnCase

  test "a plaintext loopback JWKS endpoint is not advertised to browsers", %{conn: conn} do
    assert "http://127.0.0.1" <> _ = SymmetryControl.Settings.jwks_url()

    body = conn |> get("/api/v2/auth/config") |> json_response(200)

    assert body["client_id"] == SymmetryControl.EntraStub.client()
    refute Map.has_key?(body, "jwks_url")
  end
end
