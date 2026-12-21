defmodule SymmetryControlWeb.CutoverHttpTest do
  use SymmetryControl.AuthCase, async: false

  import Ecto.Query
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Cutover
  alias SymmetryControl.Repo
  alias SymmetryControl.Settings

  setup do
    :ok = SymmetryControl.CutoverTestSupport.reset_store!()
    :ok
  end

  defp operator_conn(user) do
    {_session, raw} = session_token(user)

    build_conn()
    |> send_cookie(Settings.session_cookie_name(), raw)
    |> send_csrf(raw)
  end

  test "POST /cutover/drain accepts empty body, {}, and reason while invalid bodies fail closed" do
    operator = user()
    credential = user_credential(operator)

    empty = raw_post(operator_conn(operator), "/api/v2/cutover/drain", "")
    assert empty.status == 200
    empty_status = json_body(empty)
    assert empty_status["state"] == "draining"

    exited =
      json_post(operator_conn(operator), "/api/v2/cutover/drain/exit", %{"drain_id" => empty_status["drain_id"]})

    assert exited.status == 200

    braces = json_post(operator_conn(operator), "/api/v2/cutover/drain", %{})
    assert braces.status == 200
    braces_status = json_body(braces)
    assert braces_status["state"] == "draining"
    assert is_nil(braces_status["reason"])

    exited =
      json_post(operator_conn(operator), "/api/v2/cutover/drain/exit", %{"drain_id" => braces_status["drain_id"]})

    assert exited.status == 200

    with_reason = json_post(operator_conn(operator), "/api/v2/cutover/drain", %{"reason" => "maintenance"})
    assert with_reason.status == 200
    with_reason_status = json_body(with_reason)
    assert with_reason_status["reason"] == "maintenance"

    exited =
      json_post(operator_conn(operator), "/api/v2/cutover/drain/exit", %{"drain_id" => with_reason_status["drain_id"]})

    assert exited.status == 200

    for {conn, body} <- [
          {operator_conn(operator), "{"},
          {operator_conn(operator), Jason.encode!(%{"reason" => 123})},
          {operator_conn(operator), Jason.encode!(%{"reason" => String.duplicate("x", 513)})}
        ] do
      rejected = raw_post(conn, "/api/v2/cutover/drain", body)
      assert rejected.status == 400
      assert json_body(rejected)["error"] == "malformed_wire_json"
    end

    assert {:ok, %{"state" => "inactive"}} = Cutover.drain_status(credential)

    # Draft 2020-12 maxLength counts code points, not grapheme clusters.
    combining_512 = String.duplicate("e\u0301", 256)
    assert {:ok, %{"reason" => ^combining_512, "drain_id" => drain_id}} =
             Cutover.enter_drain(credential, %{"reason" => combining_512})

    assert {:ok, _} = Cutover.exit_drain(credential, %{"drain_id" => drain_id})
    assert {:error, :invalid_request} = Cutover.enter_drain(credential, %{"reason" => combining_512 <> "x"})
  end

  test "POST /cutover/drain/exit requires the active drain_id and rejects stale epochs without clearing them" do
    operator = user()
    credential = user_credential(operator)

    assert {:ok, first} = Cutover.enter_drain(credential)

    exited =
      json_post(operator_conn(operator), "/api/v2/cutover/drain/exit", %{"drain_id" => first["drain_id"]})

    assert exited.status == 200

    assert {:ok, second} = Cutover.enter_drain(credential)
    assert second["drain_id"] != first["drain_id"]

    stale =
      json_post(operator_conn(operator), "/api/v2/cutover/drain/exit", %{"drain_id" => first["drain_id"]})

    assert stale.status == 409
    assert json_body(stale)["error"] == "cutover_drain_mismatch"

    assert {:ok, unchanged} = Cutover.drain_status(credential)
    assert unchanged["state"] == "draining"
    assert unchanged["drain_id"] == second["drain_id"]
    assert unchanged["drain_epoch"] == second["drain_epoch"]
    assert unchanged["state_version"] == second["state_version"]

    missing = json_post(operator_conn(operator), "/api/v2/cutover/drain/exit", %{})
    assert missing.status == 400
    assert json_body(missing)["error"] == "malformed_wire_json"
    assert {:error, :invalid_request} = Cutover.exit_drain(credential, %{})

    invalid_id =
      json_post(operator_conn(operator), "/api/v2/cutover/drain/exit", %{"drain_id" => "not-a-uuid"})

    assert invalid_id.status == 400
    assert json_body(invalid_id)["error"] == "malformed_wire_json"

    assert {:ok, _} = Cutover.exit_drain(credential, %{"drain_id" => second["drain_id"]})
  end

  test "POST /cutover/drain rejects embedded NUL in reason with a structured 400 and leaves drain state unchanged" do
    operator = user()
    credential = user_credential(operator)

    rejected = raw_post(operator_conn(operator), "/api/v2/cutover/drain", ~s({"reason":"\\u0000"}))
    assert rejected.status == 400
    assert json_body(rejected)["error"] == "invalid_request"

    assert {:ok, %{"state" => "inactive", "drain_epoch" => 0}} = Cutover.drain_status(credential)
    assert {:error, :invalid_request} = Cutover.enter_drain(credential, %{"reason" => <<0>>})
    assert {:error, :invalid_request} = Cutover.enter_drain(credential, %{"reason" => "maintenance" <> <<0>>})
    assert {:ok, %{"state" => "inactive", "drain_epoch" => 0}} = Cutover.drain_status(credential)
  end

  test "cutover drain mutations reject a valid session cookie with valid Origin but missing or wrong CSRF token" do
    operator = user()
    credential = user_credential(operator)
    {_session, raw} = session_token(operator)
    origin = Settings.public_origin()

    for csrf <- [nil, "wrong-token"] do
      conn =
        build_conn()
        |> send_cookie(Settings.session_cookie_name(), raw)
        |> put_req_header("origin", origin)

      conn = if csrf, do: put_req_header(conn, "x-symmetry-csrf", csrf), else: conn

      blocked_enter = raw_post(conn, "/api/v2/cutover/drain", "{}")
      assert blocked_enter.status == 403
      assert json_body(blocked_enter)["error"] == "origin_or_csrf_rejected"
    end

    assert {:ok, %{"state" => "inactive", "drain_epoch" => 0}} = Cutover.drain_status(credential)

    assert {:ok, active} = Cutover.enter_drain(credential)
    {_session2, raw2} = session_token(operator)

    blocked_exit =
      build_conn()
      |> send_cookie(Settings.session_cookie_name(), raw2)
      |> put_req_header("origin", origin)
      |> raw_post("/api/v2/cutover/drain/exit", Jason.encode!(%{"drain_id" => active["drain_id"]}))

    assert blocked_exit.status == 403
    assert json_body(blocked_exit)["error"] == "origin_or_csrf_rejected"

    assert {:ok, unchanged} = Cutover.drain_status(credential)
    assert unchanged["state"] == "draining"
    assert unchanged["drain_id"] == active["drain_id"]
    assert unchanged["state_version"] == active["state_version"]
  end

  test "cutover drain mutations reject a valid session cookie with valid CSRF token but missing or wrong Origin" do
    operator = user()
    credential = user_credential(operator)
    {_session, raw} = session_token(operator)
    csrf = Token.csrf_token(raw)

    for origin <- [nil, "https://evil.example"] do
      conn =
        build_conn()
        |> send_cookie(Settings.session_cookie_name(), raw)
        |> put_req_header("x-symmetry-csrf", csrf)

      conn = if origin, do: put_req_header(conn, "origin", origin), else: conn

      blocked_enter = raw_post(conn, "/api/v2/cutover/drain", "{}")
      assert blocked_enter.status == 403
      assert json_body(blocked_enter)["error"] == "origin_or_csrf_rejected"
    end

    assert {:ok, %{"state" => "inactive", "drain_epoch" => 0}} = Cutover.drain_status(credential)

    assert {:ok, active} = Cutover.enter_drain(credential)
    {_session2, raw2} = session_token(operator)
    csrf2 = Token.csrf_token(raw2)

    blocked_exit =
      build_conn()
      |> send_cookie(Settings.session_cookie_name(), raw2)
      |> put_req_header("x-symmetry-csrf", csrf2)
      |> raw_post("/api/v2/cutover/drain/exit", Jason.encode!(%{"drain_id" => active["drain_id"]}))

    assert blocked_exit.status == 403
    assert json_body(blocked_exit)["error"] == "origin_or_csrf_rejected"

    assert {:ok, unchanged} = Cutover.drain_status(credential)
    assert unchanged["state"] == "draining"
    assert unchanged["drain_id"] == active["drain_id"]
    assert unchanged["state_version"] == active["state_version"]
  end

  test "missing singleton drain row fails closed on every cutover operation without recreating it" do
    operator = user()
    credential = user_credential(operator)
    Repo.query!("DELETE FROM cutover_drain_state WHERE id = 1")

    assert {:error, :cutover_drain_state_missing} = Cutover.drain_status(credential)
    assert {:error, :cutover_drain_state_missing} = Cutover.enter_drain(credential, %{})
    assert {:error, :cutover_drain_state_missing} = Cutover.exit_drain(credential, %{"drain_id" => Ecto.UUID.generate()})
    assert {:error, :cutover_drain_state_missing} = Cutover.inventory(credential)

    assert {:error, :cutover_drain_state_missing} =
             Repo.transaction(fn -> Cutover.verify_not_draining!() end)

    status_resp = build_conn() |> send_cookie(Settings.session_cookie_name(), elem(session_token(operator), 1)) |> Phoenix.ConnTest.get("/api/v2/cutover/drain")
    assert status_resp.status == 409
    assert json_body(status_resp)["error"] == "cutover_drain_state_missing"

    inventory_resp =
      build_conn()
      |> send_cookie(Settings.session_cookie_name(), elem(session_token(operator), 1))
      |> Phoenix.ConnTest.get("/api/v2/cutover/inventory")

    assert inventory_resp.status == 409
    assert json_body(inventory_resp)["error"] == "cutover_drain_state_missing"

    assert Repo.aggregate(from(s in "cutover_drain_state", where: s.id == 1), :count) == 0
  end

  test "enrollment proof replay is blocked while drain is active and replays cleanly after exit" do
    operator = user()
    oid = Ecto.UUID.generate()
    proof = enrollment_token(%{"oid" => oid})
    fingerprint = "machine:replay-#{Ecto.UUID.generate()}"

    attrs = %{
      instance_kind: "member",
      hostname: "eng-ws",
      os: "windows",
      arch: "amd64",
      machine_fingerprint: fingerprint
    }

    assert {:ok, %{outcome: :issued, instance: issued}} = Accounts.enroll_instance(proof, attrs)

    assert {:ok, %{"drain_id" => drain_id}} = Cutover.enter_drain(user_credential(operator))

    body = %{
      "schema_version" => "symmetry.v2.enroll_request",
      "access_token" => proof,
      "instance_kind" => "member",
      "hostname" => "eng-ws",
      "os" => "windows",
      "arch" => "amd64",
      "machine_fingerprint" => fingerprint
    }

    blocked = json_post(build_conn(), "/api/v2/instances/enroll", body)
    assert blocked.status == 409
    assert json_body(blocked)["error"] == "cutover_drain_active"
    assert {:error, :cutover_drain_active} = Accounts.enroll_instance(proof, attrs)

    assert Repo.one!(
             from(i in "instances",
               where: i.id == type(^issued.id, :binary_id),
               select: i.token_sha256
             )
           ) == issued.token_sha256

    assert {:ok, _} = Cutover.exit_drain(user_credential(operator), %{"drain_id" => drain_id})

    assert {:ok, %{outcome: :replayed, instance: replayed}} = Accounts.enroll_instance(proof, attrs)
    assert replayed.id == issued.id
  end
end
