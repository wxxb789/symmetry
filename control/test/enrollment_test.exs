defmodule SymmetryControlWeb.EnrollmentTest do
  use SymmetryControl.AuthCase, async: false

  alias SymmetryControl.Accounts.Instance
  alias SymmetryControl.Accounts.User
  alias SymmetryControl.Repo
  alias SymmetryControl.Settings

  test "delegated v2 API access token enrolls a member instance", %{conn: conn} do
    response = enroll(conn, enrollment_token())

    assert response.status == 201
    body = json_body(response)
    assert body["schema_version"] == "symmetry.v2.enroll_response"
    assert body["instance_token"] =~ ~r/^sym_inst_/
    assert {:ok, _expiry, _offset} = DateTime.from_iso8601(body["token_expires_at"])
  end

  test "browser ID tokens, Graph tokens, expired tokens, and app-only tokens are rejected", %{conn: conn} do
    browser = enroll(conn, id_token())
    assert browser.status == 401
    assert json_body(browser)["error"] == "invalid_enrollment_token_class"

    graph = enroll(conn, sign(enrollment_claims(%{"aud" => "https://graph.microsoft.com"})))
    assert graph.status == 401
    assert json_body(graph)["error"] == "invalid_enrollment_token_class"

    expired = enroll(conn, enrollment_token(%{"exp" => System.system_time(:second) - 600}))
    assert expired.status == 401
    assert json_body(expired)["code"] == "token_expired"

    app_only = enroll(conn, enrollment_token(%{"idtyp" => "app"}))
    assert app_only.status == 401
    assert json_body(app_only)["error"] == "invalid_enrollment_token_class"

    wrong_party = enroll(conn, enrollment_token(%{"azp" => "22222222-2222-2222-2222-222222222222"}))
    assert wrong_party.status == 401
    assert json_body(wrong_party)["code"] == "authorized_party_mismatch"
  end

  test "revoking an instance immediately rejects HTTP and MCP requests", %{conn: conn} do
    oid = Ecto.UUID.generate()
    enrollment = enroll(conn, enrollment_token(%{"oid" => oid}))
    assert enrollment.status == 201
    %{"instance_id" => instance_id, "instance_token" => instance_token} = json_body(enrollment)

    user = Repo.get_by!(User, entra_oid: oid)
    {_session, raw_session} = session_token(user)
    {_recall, raw_recall} = recall_token(user, Repo.get!(Instance, instance_id))

    assert mcp(conn, raw_recall).status == 200

    revoke =
      conn
      |> send_cookie(Settings.session_cookie_name(), raw_session)
      |> send_csrf(raw_session)
      |> post("/api/v2/instances/#{instance_id}/revoke")

    assert revoke.status == 204

    http = conn |> send_bearer(instance_token) |> json_post("/api/v2/recall-tokens", %{})
    assert http.status == 401
    assert json_body(http)["error"] == "credential_revoked"

    mcp_response = mcp(conn, raw_recall)
    assert mcp_response.status == 401
    assert json_body(mcp_response)["error"] == "credential_revoked"
  end

  test "disabling a user rejects derived recall tokens", %{conn: conn} do
    oid = Ecto.UUID.generate()
    enrollment = enroll(conn, enrollment_token(%{"oid" => oid}))
    %{"instance_token" => instance_token, "instance_id" => instance_id} = json_body(enrollment)

    user = Repo.get_by!(User, entra_oid: oid)
    {_recall, raw_recall} = recall_token(user, Repo.get!(Instance, instance_id))

    assert mcp(conn, raw_recall).status == 200

    Repo.update_all(from(u in User, where: u.id == ^user.id), set: [disabled_at: DateTime.utc_now()])

    response = mcp(conn, raw_recall)
    assert response.status == 403
    assert json_body(response)["error"] == "user_disabled"

    rejected = conn |> send_bearer(instance_token) |> json_post("/api/v2/recall-tokens", %{})
    assert rejected.status == 403
    assert json_body(rejected)["error"] == "user_disabled"
  end

  defp enroll(conn, access_token) do
    json_post(conn, "/api/v2/instances/enroll", %{
      "schema_version" => "symmetry.v2.enroll_request",
      "access_token" => access_token,
      "instance_kind" => "member",
      "hostname" => "eng-ws",
      "os" => "windows",
      "arch" => "amd64",
      "machine_fingerprint" => "machine:#{System.unique_integer([:positive])}"
    })
  end

  defp mcp(conn, token) do
    conn
    |> send_bearer(token)
    |> json_post("/mcp/symmetry", %{"jsonrpc" => "2.0", "id" => 1, "method" => "tools/list"})
  end
end
