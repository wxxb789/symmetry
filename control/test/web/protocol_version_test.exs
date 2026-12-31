defmodule SymmetryControlWeb.ProtocolVersionTest do
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.Contracts
  alias SymmetryControlWeb.Plugs.ProtocolVersion
  alias SymmetryControlWeb.Protocol

  @header "x-symmetry-protocol-version"
  @optional_paths ~r{^(/healthz|/portal(/\{path\}|/auth/callback)?$|/api/v2/webhooks/)}

  defp plug(operation, versions) do
    path = String.replace(operation["path"], ~r/[{}]/, "")
    conn = Plug.Test.conn(operation["method"], path)
    conn = %{conn | req_headers: Enum.map(versions, &{@header, &1})}
    ProtocolVersion.call(Plug.Conn.put_private(conn, :protocol_operation, operation), [])
  end

  defp stale, do: Contracts.protocol_version() <> ".stale"

  defp rejection(conn) do
    assert conn.halted
    assert conn.status == 422
    body = Jason.decode!(conn.resp_body)
    assert %{"error" => "protocol_version_mismatch", "retry" => "never"} = body
    assert body["context"]["expected"] == Contracts.protocol_version()
    body["context"]["received"]
  end

  test "only health, webhook and portal shell operations may omit the version header" do
    {required, optional} = Enum.split_with(Protocol.operations(), & &1["protocol_version_required"])

    assert Enum.all?(optional, &(&1["path"] =~ @optional_paths))
    refute Enum.any?(required, &(&1["path"] =~ @optional_paths))

    for operation <- optional, do: refute(plug(operation, []).halted)
    for operation <- required, do: assert(rejection(plug(operation, [])) == "missing")
  end

  test "the current version passes; a stale or repeated header is rejected on any operation" do
    current = Contracts.protocol_version()

    for operation <- Enum.uniq_by(Protocol.operations(), & &1["protocol_version_required"]) do
      refute plug(operation, [current]).halted
      assert rejection(plug(operation, [stale()])) == stale()
      assert rejection(plug(operation, [current, current])) == "#{current},#{current}"
    end
  end

  test "the endpoint rejects a stale version before authentication" do
    conn = put_req_header(api_conn(), @header, stale())
    body = conn |> json_post("/api/v2/recall-tokens", %{}) |> json_response(422)
    assert body["error"] == "protocol_version_mismatch"
  end
end
