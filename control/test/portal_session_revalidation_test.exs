defmodule SymmetryControlWeb.PortalSessionRevalidationTest do
  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.User
  alias SymmetryControl.Repo

  setup do
    alice = user(%{"email" => "alice-session-revalidation@example.com", "name" => "Alice"})
    project_id = project()
    {instance, _token} = instance(alice, %{hostname: "alice-session-revalidation"})
    task_id = task(project_id, alice, %{host_instance_id: instance.id})
    room_id = workroom(project_id, %{task_id: task_id})
    {_session, alice_token} = session_token(alice)

    %{
      alice: alice,
      instance: instance,
      task_id: task_id,
      room_id: room_id,
      alice_token: alice_token
    }
  end

  test "P1-2: stale Entra groups block privileged reads, drift and ws-grant but keep session bootstrap", ctx do
    previous_entra = Application.get_env(:symmetry_control, :entra, [])

    on_exit(fn ->
      Application.put_env(:symmetry_control, :entra, previous_entra)
    end)

    Application.put_env(
      :symmetry_control,
      :entra,
      Keyword.merge(previous_entra, required_group_id: "group-eng-01", group_revalidation_seconds: 300)
    )

    fresh_at = DateTime.utc_now()
    Repo.update_all(from(u in User, where: u.id == ^ctx.alice.id), set: [group_verified_at: fresh_at])

    assert build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/inbox") |> Map.fetch!(:status) == 200

    fresh_session = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/session")
    assert fresh_session.status == 200
    refute json_body(fresh_session)["group_revalidation_required"]

    now = DateTime.utc_now()

    Repo.insert_all("instance_harness_status", [
      %{instance_id: Ecto.UUID.dump!(ctx.instance.id), reported_at: now, inserted_at: now, updated_at: now}
    ])

    assert build_conn()
           |> send_bearer(ctx.alice_token)
           |> get("/portal/api/instances/#{ctx.instance.id}/harness/drift")
           |> Map.fetch!(:status) == 200

    assert build_conn()
           |> send_bearer(ctx.alice_token)
           |> send_csrf(ctx.alice_token)
           |> json_post("/portal/api/ws-grant", %{})
           |> Map.fetch!(:status) == 201

    assert build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/archive/sessions") |> Map.fetch!(:status) ==
             200

    assert build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/fleet") |> Map.fetch!(:status) == 200

    stale_at = DateTime.shift(DateTime.utc_now(), minute: -10)
    Repo.update_all(from(u in User, where: u.id == ^ctx.alice.id), set: [group_verified_at: stale_at])

    stale_session = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/session")
    assert stale_session.status == 200
    assert json_body(stale_session)["group_revalidation_required"]

    assert build_conn()
           |> send_bearer(ctx.alice_token)
           |> get("/portal/api/instances/#{ctx.instance.id}/harness/drift")
           |> Map.fetch!(:status) == 403

    stale_grant =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/portal/api/ws-grant", %{})

    assert stale_grant.status == 403
    assert json_body(stale_grant)["error"] == "group_revalidation_required"

    for path <- [
          "/portal/api/inbox",
          "/portal/api/board",
          "/portal/api/workrooms/#{ctx.room_id}/overview",
          "/portal/api/archive/sessions",
          "/portal/api/archive/memory-notes",
          "/portal/api/fleet"
        ] do
      resp = build_conn() |> send_bearer(ctx.alice_token) |> get(path)
      assert resp.status == 403
      assert json_body(resp)["error"] == "group_revalidation_required"
    end

    mut_resp =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_put("/portal/api/tasks/#{ctx.task_id}/state", %{"state" => "in_progress"})

    assert mut_resp.status == 403
    assert json_body(mut_resp)["error"] == "group_revalidation_required"
  end
end
