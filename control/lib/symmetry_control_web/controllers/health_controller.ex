defmodule SymmetryControlWeb.HealthController do
  use SymmetryControlWeb, :controller

  def show(conn, _params) do
    json(conn, %{"status" => "ok", "version" => version()})
  end

  defp version, do: :symmetry_control |> Application.spec(:vsn) |> to_string()
end
