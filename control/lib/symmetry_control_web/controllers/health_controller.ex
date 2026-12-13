defmodule SymmetryControlWeb.HealthController do
  use SymmetryControlWeb, :controller

  alias SymmetryControlWeb.Protocol

  def show(conn, _params) do
    Protocol.json(conn, :ok, %{"status" => "ok", "version" => version()})
  end

  def live(conn, _params) do
    Protocol.json(conn, :ok, %{"status" => "ok", "version" => version()})
  end

  def ready(conn, _params) do
    status =
      try do
        readiness_check().()
      rescue
        _error -> :error
      catch
        :exit, _reason -> :error
      end

    case status do
      :ok ->
        Protocol.json(conn, :ok, %{"status" => "ready", "version" => version()})

      _failure ->
        Protocol.json(conn, :service_unavailable, %{"status" => "unavailable", "version" => version()})
    end
  end

  defp readiness_check do
    Application.get_env(:symmetry_control, :health_readiness_check, &SymmetryControl.Health.ready?/0)
  end

  defp version, do: :symmetry_control |> Application.spec(:vsn) |> to_string()
end
