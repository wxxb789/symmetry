defmodule SymmetryControlWeb.RunTurnHttpTest do
  use SymmetryControlWeb.ConnCase

  setup do
    world = World.new()
    %{world: world, run: World.run!(world)}
  end

  # The first call uses the run token; the replay is the host daemon after a restart.
  defp accept_then_replay(method, path, body, world, run) do
    send = fn token ->
      conn = as(token)
      conn = if method == :post, do: json_post(conn, path, body), else: json_put(conn, path, body)
      json_response(conn, 200)
    end

    first = send.(run.token)
    replay = send.(world.instance.token)
    assert replay["replayed"]
    {first, replay}
  end

  test "turn start is accepted for the run token and replays for the host instance", %{world: world, run: run} do
    body = run |> World.turn_attrs() |> Map.new(fn {key, value} -> {to_string(key), value} end)

    {first, replay} = accept_then_replay(:post, "/api/v2/runs/#{run.run_id}/turns", body, world, run)

    refute first["replayed"]
    assert replay["turn_id"] == body["turn_id"]
  end

  test "steer applied and unapplied settle once and replay", %{world: world, run: run} do
    turn = World.start_turn!(world, run)

    for {route, extra, expected} <- [
          {"applied", %{}, "applied"},
          {"unapplied", %{"status" => "not_applied_proven"}, "not_applied_proven"}
        ] do
      %{commands: [command]} = World.post!(world, "@codex steer #{route}")

      body =
        %{"claim_id" => run.claim_id, "turn_id" => turn.turn_id}
        |> Map.merge(extra)
        |> then(fn body ->
          if route == "applied",
            do: Map.put(body, "covered_room_seq", row!("run_commands", id: command.id).covered_room_seq),
            else: body
        end)

      path = "/api/v2/runs/#{run.run_id}/steer/#{command.id}/#{route}"
      {first, replay} = accept_then_replay(:put, path, body, world, run)

      assert first["outcome"] == expected
      assert replay["outcome"] == expected
    end
  end
end
