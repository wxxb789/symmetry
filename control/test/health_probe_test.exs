defmodule SymmetryControlWeb.HealthProbeTest do
  use SymmetryControl.ConnCase, async: false

  setup do
    on_exit(fn -> Application.delete_env(:symmetry_control, :health_readiness_check) end)
    :ok
  end

  test "GET /healthz keeps the backward-compatible payload", %{conn: conn} do
    response = get(conn, "/healthz")

    assert response.status == 200
    assert json_body(response) == %{"status" => "ok", "version" => version()}
  end

  test "GET /healthz/live answers without running the readiness probe", %{conn: conn} do
    Application.put_env(:symmetry_control, :health_readiness_check, fn ->
      flunk("liveness must not consult database readiness")
    end)

    response = get(conn, "/healthz/live")

    assert response.status == 200
    assert json_body(response) == %{"status" => "ok", "version" => version()}
  end

  test "GET /healthz/ready reports ready once PostgreSQL answers", %{conn: conn} do
    response = get(conn, "/healthz/ready")

    assert response.status == 200
    assert json_body(response) == %{"status" => "ready", "version" => version()}
  end

  test "GET /healthz/ready fails closed when the database check fails", %{conn: conn} do
    Application.put_env(:symmetry_control, :health_readiness_check, fn -> {:error, :econnrefused} end)

    response = get(conn, "/healthz/ready")

    assert response.status == 503
    assert json_body(response) == %{"status" => "unavailable", "version" => version()}
  end

  test "ready? returns an error instead of raising when the database connection is unavailable" do
    parent = self()
    {pid, reference} = spawn_monitor(fn -> send(parent, {:ready, SymmetryControl.Health.ready?()}) end)

    assert_receive {:ready, {:error, _reason}}, 10_000
    assert_receive {:DOWN, ^reference, :process, ^pid, :normal}, 10_000
  end

  test "GET /healthz/ready fails closed with 503 on readiness check exit", %{conn: conn} do
    Application.put_env(:symmetry_control, :health_readiness_check, fn ->
      exit({:timeout, {DBConnection.Holder, :checkout, []}})
    end)

    response = get(conn, "/healthz/ready")

    assert response.status == 503
    assert json_body(response) == %{"status" => "unavailable", "version" => version()}
  end

  defp version, do: :symmetry_control |> Application.spec(:vsn) |> to_string()
end
