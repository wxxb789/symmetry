defmodule SymmetryControlWeb.PortalStaticTest do
  use ExUnit.Case, async: true

  import Phoenix.ConnTest
  import Plug.Conn

  @endpoint SymmetryControlWeb.Endpoint
  @assets_dir Application.app_dir(:symmetry_control, "priv/static/portal/assets")

  test "serves a staged Solid bundle as immutable javascript instead of the SPA shell" do
    name = "portal-static-probe-#{System.unique_integer([:positive])}.js"
    body = "export const probe = \"portal-static\";\n"
    path = Path.join(@assets_dir, name)

    File.mkdir_p!(@assets_dir)
    File.write!(path, body)
    on_exit(fn -> File.rm(path) end)

    conn = get(build_conn(), "/portal/assets/#{name}")

    assert conn.status == 200
    assert [content_type] = get_resp_header(conn, "content-type")
    assert content_type =~ "javascript"
    assert get_resp_header(conn, "cache-control") == ["public, max-age=31536000, immutable"]
    assert conn.resp_body == body
  end
end
