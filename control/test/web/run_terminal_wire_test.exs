defmodule SymmetryControlWeb.RunTerminalWireTest do
  use SymmetryControlWeb.ConnCase

  setup do
    run = World.run!(World.new())
    body = run |> World.terminal_body("wire-transition", "succeeded") |> Map.put("outcome", %{"exit_code" => 0})
    %{run: run, body: body}
  end

  defp put_terminal(conn, run, body, transition_id \\ "wire-transition"),
    do: json_put(conn, "/api/v2/runs/#{run.run_id}/terminal/#{transition_id}", body)

  defp idempotency_keys(conn, keys),
    do: %{conn | req_headers: conn.req_headers ++ Enum.map(keys, &{"idempotency-key", &1})}

  test "path, body and a single Idempotency-Key must name the same transition", %{run: run, body: body} do
    for {path_id, keys} <- [
          {"other-transition", []},
          {"wire-transition", ["other-transition"]},
          {"wire-transition", ["wire-transition", "wire-transition"]}
        ] do
      conn = run.token |> as() |> idempotency_keys(keys) |> put_terminal(run, body, path_id)
      assert json_response(conn, 400)["error"] == "transition_identity_mismatch"
    end

    conn = run.token |> as() |> idempotency_keys(["wire-transition"]) |> put_terminal(run, body)
    assert json_response(conn, 200)["outcome"] == "accepted"
  end

  test "the body is closed and integral floats are read as integers", %{run: run, body: body} do
    for invalid <- [
          Map.delete(body, "claim_id"),
          Map.put(body, "runtime_epoch", 1),
          put_in(body, ["outcome", "exit_code"], 0.5)
        ] do
      conn = put_terminal(as(run.token), run, invalid)
      assert json_response(conn, 400)["error"] == "malformed_wire_json"
    end

    float = put_terminal(as(run.token), run, put_in(body, ["outcome", "exit_code"], 0.0))
    assert json_response(float, 200)["outcome"] == "accepted"

    # The integer spelling is the same request, so it replays rather than conflicts.
    assert json_response(put_terminal(as(run.token), run, body), 200)["outcome"] == "replayed"
  end
end
