defmodule SymmetryControlWeb.IngressTest do
  use SymmetryControlWeb.ConnCase

  alias SymmetryControlWeb.Ingress

  @mib 1_048_576
  @ingest_cap 512 * 1024

  # Replays scripted `read_req_body` results, so end-of-stream can arrive apart from
  # the last byte as it does with Bandit's chunked reading.
  defmodule ScriptedBody do
    @moduledoc false
    def read_req_body([{tag, chunk} | rest], _opts), do: {tag, chunk, rest}
    def send_resp(state, _status, _headers, body), do: {:ok, IO.iodata_to_binary(body), state}
  end

  defp ingress(path, reads) do
    conn = Plug.Test.conn(:post, path)
    Ingress.call(%{conn | adapter: {ScriptedBody, reads}}, [])
  end

  defp error_code(conn), do: Jason.decode!(conn.resp_body)["error"]

  test "a mutating body over 1 MiB is refused before parsing, on live and retired paths alike" do
    oversized = String.duplicate(" ", @mib + 1)

    for path <- ["/api/v2/instances/enroll", "/api/v1/machines", "/api/%761/machines"] do
      conn = json_post(api_conn(), path, oversized)
      assert {conn.status, error_code(conn)} == {413, "payload_too_large"}
    end
  end

  test "retired /api/v1 paths get only the ordinary not-found response" do
    for {method, path} <- [{:get, "/api/v1/machines"}, {:post, "/api/v1/machines"}, {:post, "/api/%761/machines"}] do
      conn = put_req_header(api_conn(), "content-type", "application/json")
      conn = dispatch(conn, SymmetryControlWeb.Endpoint, method, path, "{}")
      assert json_response(conn, 404) == %{"errors" => %{"detail" => "Not Found"}}
    end
  end

  test "archive ingest is capped at 512 KiB however the path is spelled" do
    full = String.duplicate("a", @ingest_cap)

    for path <- ["/api/v2/archive/ingest", "/api/v2/archive/ingest/", "/api/v2/%61rchive/ingest"] do
      # Exactly at the cap, with and without the end of stream arriving separately.
      for reads <- [[ok: full], [more: full, ok: ""]] do
        accepted = ingress(path, reads)
        refute accepted.halted
        assert byte_size(accepted.assigns.raw_body) == @ingest_cap
      end

      for reads <- [[more: full, ok: "a"], [more: full, more: "a"]] do
        refused = ingress(path, reads)
        assert {refused.status, error_code(refused)} == {413, "compressed_body_too_large"}
      end
    end
  end

  test "the HTTP listener accepts a 9,000 byte header and rejects one over 10,000" do
    endpoint = SymmetryControlWeb.Endpoint

    options =
      Keyword.merge(endpoint.config(:http), plug: endpoint, ip: {127, 0, 0, 1}, port: 0, startup_log: false)

    server = start_supervised!({Bandit, options})
    {:ok, {_address, port}} = ThousandIsland.listener_info(server)

    assert http_status(port, 9_000) == 200
    assert http_status(port, 10_001) == 431
  end

  defp http_status(port, header_bytes) do
    {:ok, socket} = :gen_tcp.connect({127, 0, 0, 1}, port, [:binary, active: false, packet: :http_bin], 10_000)

    request = [
      "GET /healthz/live HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\nX-Test: ",
      String.duplicate("a", header_bytes),
      "\r\n\r\n"
    ]

    :ok = :gen_tcp.send(socket, request)
    assert {:ok, {:http_response, {1, 1}, status, _reason}} = :gen_tcp.recv(socket, 0, 10_000)
    :gen_tcp.close(socket)
    status
  end
end
