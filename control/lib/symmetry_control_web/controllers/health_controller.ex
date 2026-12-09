defmodule SymmetryControlWeb.HealthController do
  use SymmetryControlWeb, :controller

  def show(conn, _params) do
    json(conn, %{"status" => "ok", "version" => "2.0.0"})
  end
end
