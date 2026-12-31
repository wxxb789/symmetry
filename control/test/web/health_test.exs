defmodule SymmetryControlWeb.HealthTest do
  # async: false - replaces the global readiness check.
  use SymmetryControlWeb.ConnCase, async: false

  defp version, do: :symmetry_control |> Application.spec(:vsn) |> to_string()

  defp health(path, status), do: api_conn() |> get(path) |> json_response(status)

  test "liveness answers without consulting the database" do
    put_env(:health_readiness_check, fn -> flunk("liveness must not run the readiness check") end)

    for path <- ["/healthz", "/healthz/live"] do
      assert health(path, 200) == %{"status" => "ok", "version" => version()}
    end
  end

  test "readiness is ready when PostgreSQL answers and 503 when the check errors or exits" do
    assert health("/healthz/ready", 200) == %{"status" => "ready", "version" => version()}

    for check <- [fn -> {:error, :econnrefused} end, fn -> exit(:checkout_timeout) end] do
      put_env(:health_readiness_check, check)
      assert health("/healthz/ready", 503) == %{"status" => "unavailable", "version" => version()}
    end
  end

  test "readiness is 503 on a database built from another baseline" do
    assert health("/healthz/ready", 200)
    Repo.query!("UPDATE schema_identity SET fingerprint = 'another-baseline'")

    assert health("/healthz/ready", 503) == %{"status" => "unavailable", "version" => version()}
  end

  test "MCP initialize reports the release version" do
    run = World.run!(World.new())

    body =
      run.token
      |> as()
      |> json_post("/mcp/symmetry?run_id=#{run.run_id}", %{jsonrpc: "2.0", id: 1, method: "initialize"})
      |> json_response(200)

    assert body["result"]["serverInfo"]["version"] == version()
  end
end

defmodule SymmetryControlWeb.HealthReadyTest do
  use ExUnit.Case, async: true

  test "ready? returns an error instead of raising when no database connection is available" do
    parent = self()
    # A bare spawn has no sandbox owner, so every checkout fails.
    spawn(fn -> send(parent, {:ready, SymmetryControl.Health.ready?()}) end)

    assert_receive {:ready, {:error, _reason}}, 5_000
  end
end
