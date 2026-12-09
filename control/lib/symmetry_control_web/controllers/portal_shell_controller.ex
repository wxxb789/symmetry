defmodule SymmetryControlWeb.PortalShellController do
  use SymmetryControlWeb, :controller

  def index(conn, _params) do
    index_path = Application.app_dir(:symmetry_control, "priv/static/portal/index.html")

    case File.read(index_path) do
      {:ok, html} ->
        conn
        |> put_resp_content_type("text/html")
        |> put_resp_header("cache-control", "no-store")
        |> send_resp(:ok, html)

      {:error, _reason} ->
        conn
        |> put_status(:service_unavailable)
        |> json(%{"error" => "portal_shell_not_built"})
    end
  end
end
