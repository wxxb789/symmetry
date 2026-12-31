defmodule SymmetryControlWeb.PortalStaticTest do
  use ExUnit.Case, async: true

  import Phoenix.ConnTest
  import Plug.Conn

  @endpoint SymmetryControlWeb.Endpoint

  test "a staged portal bundle is served as immutable javascript, not the SPA shell" do
    assets = Application.app_dir(:symmetry_control, "priv/static/portal/assets")
    name = "probe-#{System.unique_integer([:positive])}.js"
    body = "export const probe = 1;\n"
    File.mkdir_p!(assets)
    File.write!(Path.join(assets, name), body)
    on_exit(fn -> File.rm(Path.join(assets, name)) end)

    conn = get(build_conn(), "/portal/assets/#{name}")

    assert response(conn, 200) == body
    assert [content_type] = get_resp_header(conn, "content-type")
    assert content_type =~ "javascript"
    assert get_resp_header(conn, "cache-control") == ["public, max-age=31536000, immutable"]
  end
end
