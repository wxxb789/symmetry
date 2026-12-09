defmodule SymmetryControlWeb.RunTerminalTest do
  use SymmetryControl.AuthCase, async: false

  test "terminal settlement accepts within the grace window and replays idempotently", %{conn: conn} do
    {instance, _instance_token} = instance(user())
    run = run(instance)

    accepted = settle(conn, run, "terminal-one", %{"state" => "succeeded"})
    assert accepted.status == 200
    assert json_body(accepted)["outcome"] == "accepted"

    reordered = settle(conn, run, "terminal-one", %{"state" => "succeeded"}, reorder: true)
    assert reordered.status == 200
    assert json_body(reordered)["outcome"] == "replayed"

    conflict = settle(conn, run, "terminal-one", %{"state" => "failed"})
    assert conflict.status == 409
    assert json_body(conflict)["error"] == "idempotency_conflict"

    late = settle(conn, run, "terminal-two", %{"state" => "succeeded"})
    assert late.status == 409
    assert json_body(late)["error"] == "terminal_already_settled"
  end

  test "expired lease still allows terminal settlement inside eight minutes", %{conn: conn} do
    {instance, _instance_token} = instance(user())
    run = run(instance, %{expires_at: DateTime.shift(DateTime.utc_now(), minute: -5)})

    response = settle(conn, run, "terminal-grace", %{"state" => "succeeded"})
    assert response.status == 200
  end

  test "terminal settlement outside the grace window is rejected but exact replay survives", %{conn: conn} do
    {instance, _instance_token} = instance(user())

    accepted = run(instance)
    response = settle(conn, accepted, "terminal-persisted", %{"state" => "succeeded"})
    assert response.status == 200

    stale = run(instance, %{expires_at: DateTime.shift(DateTime.utc_now(), minute: -9)})
    late = settle(conn, stale, "terminal-stale", %{"state" => "succeeded"})
    assert late.status == 409
    assert json_body(late)["error"] == "terminal_grace_expired"

    replay = settle(conn, accepted, "terminal-persisted", %{"state" => "succeeded"})
    assert replay.status == 200
    assert json_body(replay)["outcome"] == "replayed"
  end

  test "exact replay stays idempotent after the grace window has fully elapsed", %{conn: conn} do
    {instance, _instance_token} = instance(user())
    run = run(instance)

    accepted = settle(conn, run, "terminal-late-replay", %{"state" => "succeeded"})
    assert accepted.status == 200

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^run.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -20)]
    )

    replay = settle(conn, run, "terminal-late-replay", %{"state" => "succeeded"})
    assert replay.status == 200
    assert json_body(replay)["outcome"] == "replayed"
  end

  test "superseded fences lose ownership", %{conn: conn} do
    {instance, _instance_token} = instance(user())
    run = run(instance)

    response =
      conn
      |> send_bearer(run.run_token)
      |> json_put("/api/v2/runs/#{run.run_id}/terminal/terminal-superseded", %{
        "schema_version" => "symmetry.v2.terminal_transition",
        "generation" => 1,
        "claim_id" => Ecto.UUID.generate(),
        "transition_id" => "terminal-superseded",
        "state" => "succeeded"
      })

    assert response.status == 409
    assert json_body(response)["error"] == "ownership_lost"
  end

  test "a restarted daemon replays with its durable instance token", %{conn: conn} do
    {instance, instance_token} = instance(user())
    run = run(instance)

    accepted = settle(conn, run, "terminal-restart", %{"state" => "succeeded"})
    assert accepted.status == 200

    replay =
      conn
      |> send_bearer(instance_token)
      |> json_put(
        "/api/v2/runs/#{run.run_id}/terminal/terminal-restart",
        transition_body(run, "terminal-restart", %{"state" => "succeeded"})
      )

    assert replay.status == 200
    assert json_body(replay)["outcome"] == "replayed"
  end

  test "non-terminal progress fails closed on an expired lease", %{conn: conn} do
    {instance, _instance_token} = instance(user())
    live = run(instance)

    ok = progress(conn, live, 7)
    assert ok.status == 204

    stale = run(instance, %{expires_at: DateTime.shift(DateTime.utc_now(), minute: -1)})

    expired = progress(conn, stale, 9)
    assert expired.status == 409
    assert json_body(expired)["error"] == "lease_expired"
  end

  test "/api/v1 routes are retired with 410 protocol_retired", %{conn: conn} do
    for method <- [:get, :post, :put, :patch, :delete] do
      response = Phoenix.ConnTest.dispatch(conn, SymmetryControlWeb.Endpoint, method, "/api/v1/machines")
      assert response.status == 410
      assert json_body(response)["error"] == "protocol_retired"
    end
  end

  defp settle(conn, run, transition_id, overrides, opts \\ []) do
    body = transition_body(run, transition_id, overrides, opts)
    conn |> send_bearer(run.run_token) |> json_put("/api/v2/runs/#{run.run_id}/terminal/#{transition_id}", body)
  end

  defp transition_body(run, transition_id, overrides, opts \\ []) do
    body =
      Map.merge(
        %{
          "schema_version" => "symmetry.v2.terminal_transition",
          "generation" => 1,
          "claim_id" => run.claim_id,
          "transition_id" => transition_id,
          "state" => "succeeded",
          "outcome" => %{"summary" => "done", "exit_code" => 0}
        },
        overrides
      )

    if opts[:reorder], do: body |> Enum.reverse() |> Map.new(), else: body
  end

  defp progress(conn, run, observed_room_seq) do
    conn
    |> send_bearer(run.run_token)
    |> json_post("/api/v2/runs/#{run.run_id}/events", %{"observed_room_seq" => observed_room_seq})
  end
end
