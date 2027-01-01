defmodule SymmetryControl.Accounts.EntraVerifierTest do
  @moduledoc "The two Entra token classes. Pure verification, no database."
  use ExUnit.Case, async: true

  alias SymmetryControl.Accounts.EntraVerifier
  alias SymmetryControl.EntraStub

  setup do
    EntraStub.ensure_jwks!()
  end

  test "enrollment accepts only a delegated Instance.Enroll access token" do
    refusals = [
      {EntraStub.id_token(), :invalid_enrollment_token_class},
      {%{"aud" => "https://graph.microsoft.com"}, :audience_mismatch},
      {%{"idtyp" => "app"}, :invalid_enrollment_token_class},
      {%{"scp" => ["Instance.Enroll"]}, :invalid_enrollment_token_class},
      {%{"scp" => "User.Read"}, :invalid_enrollment_token_class},
      {%{"azp" => Ecto.UUID.generate()}, :authorized_party_mismatch},
      {%{"sub" => ""}, :missing_subject},
      {%{"exp" => System.system_time(:second) - 600}, :token_expired}
    ]

    for {input, reason} <- refusals do
      token = if is_binary(input), do: input, else: EntraStub.enrollment_token(input)
      assert EntraVerifier.verify_enrollment_token(token) == {:error, reason}, inspect(input)
    end

    assert {:ok, _} = EntraVerifier.verify_enrollment_token(EntraStub.enrollment_token(%{"scp" => "a Instance.Enroll"}))
  end

  test "a token's lifetime is judged by the control clock" do
    token = EntraStub.enrollment_token()
    SymmetryControl.Clock.put_test_time(DateTime.shift(DateTime.utc_now(), day: 1))

    assert EntraVerifier.verify_enrollment_token(token) == {:error, :token_expired}
  end

  test "browser login accepts only an identity token with a subject and numeric lifetime" do
    refusals = [
      {%{"nbf" => nil}, :token_invalid},
      {%{"iat" => "now"}, :token_invalid},
      {%{"sub" => ""}, :missing_subject},
      {%{"scp" => "openid"}, :access_token_rejected_on_browser_login},
      {%{"scp" => nil}, :access_token_rejected_on_browser_login},
      {%{"idtyp" => "app"}, :access_token_rejected_on_browser_login}
    ]

    for {claims, reason} <- refusals do
      assert EntraVerifier.verify_id_token(EntraStub.id_token(claims)) == {:error, reason}, inspect(claims)
    end

    assert {:ok, _} = EntraVerifier.verify_id_token(EntraStub.id_token(%{"roles" => ["Admin"]}))
  end
end
