defmodule SymmetryControlWeb.RunApprovalsTest do
  @moduledoc """
  HTTP wiring for `POST /api/v2/runs/:run_id/approvals`.

  The v2 `ApprovalRequest` contract carries no `runtime_epoch`, so the controller path
  must admit a live run token exactly as `symmetryd` sends it while every fence failure
  (wrong lease token, expired lease) still fails closed through `Execution.Fence`.
  """

  use SymmetryControl.AuthCase, async: false

  import Ecto.Query
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Repo

  test "a contract-valid approval body without runtime_epoch is admitted and replays idempotently", %{
    conn: conn
  } do
    alice = user()
    {instance_record, _instance_token} = instance(alice)
    room = workroom(project())
    run = run(instance_record, alice, room)
    turn = start_turn(run)
    approval_id = Ecto.UUID.generate()

    body = %{
      "workroom_id" => room,
      "turn_id" => turn.turn_id,
      "approval_id" => approval_id,
      "payload" => %{"tool" => "bash", "command" => "echo hello"}
    }

    response = conn |> send_bearer(run.run_token) |> json_post("/api/v2/runs/#{run.run_id}/approvals", body)

    assert response.status == 200
    receipt = json_body(response)
    assert receipt["approval_id"] == approval_id
    assert receipt["state"] == "pending"
    assert receipt["status"] == "pending"
    assert receipt["replayed"] == false
    assert receipt["event"]["kind"] == "approval_state"
    assert receipt["event"]["payload"]["approval_request_id"] == approval_id

    replay = conn |> send_bearer(run.run_token) |> json_post("/api/v2/runs/#{run.run_id}/approvals", body)

    assert replay.status == 200
    assert json_body(replay)["replayed"] == true
    assert json_body(replay)["approval_id"] == approval_id
  end

  test "an expired lease fails closed with the catalogued 409 before any approval row exists", %{conn: conn} do
    alice = user()
    {instance_record, _instance_token} = instance(alice)
    room = workroom(project())
    run = run(instance_record, alice, room)
    turn = start_turn(run)

    expire_lease(run.run_id, DateTime.shift(DateTime.utc_now(), minute: -1))

    response =
      conn
      |> send_bearer(run.run_token)
      |> json_post("/api/v2/runs/#{run.run_id}/approvals", %{
        "workroom_id" => room,
        "turn_id" => turn.turn_id,
        "approval_id" => Ecto.UUID.generate(),
        "payload" => %{"tool" => "bash"}
      })

    assert response.status == 409
    assert json_body(response)["error"] == "lease_expired"
    assert pending_approvals(run.run_id) == []
  end

  test "a rotated (revoked) lease token never reaches the controller", %{conn: conn} do
    alice = user()
    {instance_record, _instance_token} = instance(alice)
    room = workroom(project())
    run = run(instance_record, alice, room)
    turn = start_turn(run)

    rotate_lease_token(run.run_id, Token.random("sym_run_", 32))

    response =
      conn
      |> send_bearer(run.run_token)
      |> json_post("/api/v2/runs/#{run.run_id}/approvals", %{
        "workroom_id" => room,
        "turn_id" => turn.turn_id,
        "approval_id" => Ecto.UUID.generate(),
        "payload" => %{"tool" => "bash"}
      })

    assert response.status == 401
    assert pending_approvals(run.run_id) == []
  end

  defp expire_lease(run_id, expires_at) do
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^run_id, :binary_id)),
      set: [expires_at: expires_at]
    )
  end

  defp rotate_lease_token(run_id, raw_token) do
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^run_id, :binary_id)),
      set: [lease_token_sha256: Token.hash(raw_token)]
    )
  end

  defp pending_approvals(run_id) do
    Repo.all(
      from(a in "approval_requests",
        where: a.run_id == type(^run_id, :binary_id),
        select: a.id
      )
    )
  end
end
