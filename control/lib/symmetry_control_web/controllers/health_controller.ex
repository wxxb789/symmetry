defmodule SymmetryControlWeb.HealthController do
  use SymmetryControlWeb, :controller

  def show(conn, _params) do
    json(conn, %{"status" => "ok", "version" => version()})
  end

  def live(conn, _params) do
    json(conn, %{"status" => "ok", "version" => version()})
  end

  def ready(conn, _params) do
    case readiness_check().() do
      :ok ->
        json(conn, %{"status" => "ready", "version" => version()})

      _failure ->
        conn
        |> put_status(:service_unavailable)
        |> json(%{"status" => "unavailable", "version" => version()})
    end
  end

  defp readiness_check do
    Application.get_env(:symmetry_control, :health_readiness_check, &SymmetryControl.Health.ready?/0)
  end

  defp version, do: :symmetry_control |> Application.spec(:vsn) |> to_string()
end
