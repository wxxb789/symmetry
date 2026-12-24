defmodule SymmetryControlWeb.IngressTest do
  use SymmetryControl.AuthCase, async: false

  @endpoint SymmetryControlWeb.Endpoint

  test "the retired v1 surface answers before parsing and negotiation", %{conn: conn} do
    cases = [
      {:post, "/api/v1/machines"},
      {:get, "/api/v1"},
      {:head, "/api/v1/machines"},
      {:options, "/api/v1/machines"},
      {:get, "/api/v1/nested/path"},
      {:put, "/api/v1/runs/1"}
    ]

    for {method, path} <- cases do
      response =
        conn
        |> put_req_header("accept", "text/html")
        |> put_req_header("content-type", "application/json")
        |> Phoenix.ConnTest.dispatch(@endpoint, method, path, "{not json")

      assert response.status == 410

      if method == :head do
        assert response.resp_body == ""
      else
        assert Jason.decode!(response.resp_body) == %{"error" => "protocol_retired", "retry" => "never"}
      end
    end
  end

  test "an oversized wire body fails before any parser or contract work", %{conn: conn} do
    body = String.duplicate(" ", 1_048_577)

    response =
      conn
      |> put_req_header("content-type", "application/json")
      |> Phoenix.ConnTest.dispatch(@endpoint, :post, "/api/v2/instances/enroll", body)

    assert response.status == 413
    assert Jason.decode!(response.resp_body)["error"] == "payload_too_large"
  end

  test "Bandit rejects an HTTP/1 header over 10,000 bytes" do
    options = Keyword.merge(@endpoint.config(:http), plug: @endpoint, ip: {127, 0, 0, 1}, port: 0)
    server = start_supervised!({Bandit, options})
    {:ok, {_address, port}} = ThousandIsland.listener_info(server)

    assert http_status(port, 9_000) == 200
    assert http_status(port, 10_001) == 431
  end

  test "the recall-token request is scanned before decoding", %{conn: conn} do
    {_instance, token} = instance(user())

    duplicate =
      conn
      |> send_bearer(token)
      |> raw_post(
        "/api/v2/recall-tokens",
        ~s({"schema_version":"symmetry.v2.recall_token_request","schema_version":"symmetry.v2.recall_token_request"})
      )

    assert duplicate.status == 400
    assert json_body(duplicate)["context"]["class"] == "duplicate_key"

    invalid_ttl =
      conn
      |> send_bearer(token)
      |> json_post("/api/v2/recall-tokens", %{
        "schema_version" => "symmetry.v2.recall_token_request",
        "expires_in_seconds" => 86_400
      })

    assert invalid_ttl.status == 400
    assert json_body(invalid_ttl)["context"]["class"] == "schema_invalid"

    accepted =
      conn
      |> send_bearer(token)
      |> json_post("/api/v2/recall-tokens", %{"schema_version" => "symmetry.v2.recall_token_request"})

    assert accepted.status == 201
    assert json_body(accepted)["token"] =~ ~r/^sym_recall_/
    assert {:ok, _expiry, _offset} = DateTime.from_iso8601(json_body(accepted)["expires_at"])
  end

  test "an MCP run token needs an explicit run identity and a live lease", %{conn: conn} do
    {instance, _token} = instance(user())
    run = run(instance)

    missing = mcp(conn, run.run_token, "/mcp/symmetry")
    assert missing.status == 403
    assert json_body(missing)["error"] == "unauthorized_credential_class"

    live = mcp(conn, run.run_token, "/mcp/symmetry?run_id=#{run.run_id}")
    assert live.status == 200

    stale = run(instance, %{expires_at: DateTime.shift(DateTime.utc_now(), minute: -1)})
    expired = mcp(conn, stale.run_token, "/mcp/symmetry?run_id=#{stale.run_id}")
    assert expired.status == 401
    assert json_body(expired)["error"] == "credential_expired"
  end

  test "healthz and MCP serverInfo report the packaged release version", %{conn: conn} do
    expected = :symmetry_control |> Application.spec(:vsn) |> to_string()
    assert expected == "0.3.0"

    health = get(conn, "/healthz")
    assert health.status == 200
    assert json_body(health)["version"] == expected

    {instance, _token} = instance(user())
    run = run(instance)

    response =
      build_conn()
      |> send_bearer(run.run_token)
      |> json_post("/mcp/symmetry?run_id=#{run.run_id}", %{
        "jsonrpc" => "2.0",
        "id" => 1,
        "method" => "initialize",
        "params" => %{}
      })

    assert response.status == 200
    assert json_body(response)["result"]["serverInfo"]["version"] == expected
  end

  defp http_status(port, header_bytes) do
    {:ok, socket} = :gen_tcp.connect({127, 0, 0, 1}, port, [:binary, active: false, packet: :http_bin], 2_000)

    try do
      :ok =
        :gen_tcp.send(socket, [
          "GET /healthz/live HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\nX-Test: ",
          String.duplicate("a", header_bytes),
          "\r\n\r\n"
        ])

      assert {:ok, {:http_response, {1, 1}, status, _reason}} = :gen_tcp.recv(socket, 0, 2_000)
      status
    after
      :gen_tcp.close(socket)
    end
  end

  defp mcp(conn, token, path) do
    conn
    |> send_bearer(token)
    |> json_post(path, %{"jsonrpc" => "2.0", "id" => 1, "method" => "tools/list"})
  end
end
