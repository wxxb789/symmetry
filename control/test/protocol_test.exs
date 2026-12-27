defmodule SymmetryControlWeb.ProtocolTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Contracts
  alias SymmetryControl.Settings
  alias SymmetryControlWeb.Protocol
  alias SymmetryControlWeb.WireErrors

  describe "HTTP conformance" do
    test "the compiled router is 1:1 with the protocol manifest" do
      router_routes =
        SymmetryControlWeb.Router
        |> Phoenix.Router.routes()
        |> Enum.map(fn route ->
          route.verb |> to_string() |> String.upcase() |> Kernel.<>(" " <> normalize_route(route.path))
        end)
        |> Enum.sort()

      assert router_routes == Enum.sort(Protocol.route_keys())
      assert router_routes != []
      refute Enum.any?(router_routes, &String.contains?(&1, "/cutover"))
    end

    test "every manifest request and response schema has a compiled JSV root" do
      schemas = Contracts.schemas!()
      assert map_size(schemas) >= 100

      for operation <- Protocol.operations() do
        for schema <- [operation["request_schema"], operation["response"]["schema"]],
            is_binary(schema) do
          assert Map.has_key?(schemas, schema), "#{operation["operation_id"]} references missing schema #{schema}"
        end
      end
    end
  end

  describe "request decoding" do
    test "decodes the manifest request schema for an operation" do
      body = Jason.encode!(valid_intent_body())

      conn =
        :post
        |> Plug.Test.conn("/api/v2/gdd/intents")
        |> Plug.Conn.assign(:raw_body, body)
        |> Plug.Conn.put_private(:protocol_operation, operation("Gdd_createGddIntent"))

      assert {:ok, %{"task_id" => _task_id, "stage" => "implement"}} = Protocol.decode(conn)
    end

    test "maps malformed JSON to the raw-scan rejection class" do
      conn =
        :post
        |> Plug.Test.conn("/api/v2/gdd/intents")
        |> Plug.Conn.assign(:raw_body, ~s({"task_id":))
        |> Plug.Conn.put_private(:protocol_operation, operation("Gdd_createGddIntent"))

      assert {:error, :invalid_json, message} = Protocol.decode(conn)
      assert is_binary(message)
    end

    test "rejects a schema-invalid body instead of falling back to a lenient map" do
      conn =
        :post
        |> Plug.Test.conn("/api/v2/gdd/intents")
        |> Plug.Conn.assign(:raw_body, ~s({"unexpected":true}))
        |> Plug.Conn.put_private(:protocol_operation, operation("Gdd_createGddIntent"))

      assert {:error, :schema_invalid, _detail} = Protocol.decode(conn)
    end

    test "declared UUID path parameters fail closed before controller code" do
      operation = operation("Runs_settleTerminal")

      assert {:error, :invalid_param, %{parameter: "run_id"}} =
               Protocol.validate_path_params(operation, %{"run_id" => "not-a-uuid"})

      assert :ok = Protocol.validate_path_params(operation, %{"run_id" => Ecto.UUID.generate()})
    end

    test "ProtocolOperation plug caches the resolved operation in conn.private" do
      conn =
        :get
        |> Plug.Test.conn("/api/v2/auth/config")
        |> SymmetryControlWeb.Plugs.ProtocolOperation.call([])

      refute conn.halted
      assert %{"operation_id" => "Auth_authConfig"} = conn.private[:protocol_operation]
      assert {:ok, %{"operation_id" => "Auth_authConfig"}} = Protocol.operation(conn)
    end
  end

  describe "response assertions" do
    test "a compiled response schema accepts its real payload in test" do
      conn =
        :get
        |> Plug.Test.conn("/api/v2/auth/config")
        |> Plug.Conn.put_private(:protocol_operation, operation("Auth_authConfig"))

      conn = Protocol.json(conn, :ok, auth_config_payload())
      assert conn.status == 200
      assert {:ok, _} = Jason.decode(conn.resp_body)
    end

    test "a response outside its compiled schema raises" do
      conn =
        :get
        |> Plug.Test.conn("/api/v2/auth/config")
        |> Plug.Conn.put_private(:protocol_operation, operation("Auth_authConfig"))

      assert_raise Protocol.ResponseError, fn ->
        Protocol.json(conn, :ok, %{"schema_version" => "symmetry.v2.auth_config"})
      end
    end
  end

  describe "Channel adapter" do
    test "every manifest channel topic and event resolves to a compiled schema" do
      assert Protocol.channels() |> Map.keys() |> Enum.sort() == ["fleet:*", "session:*", "workroom:*"]
      assert Map.has_key?(Contracts.schemas!(), "workroom-join")

      for topic <- ["workroom:abc", "fleet:abc", "session:abc"] do
        channel = Map.fetch!(Protocol.channels(), topic |> String.split(":") |> hd() |> Kernel.<>(":*"))

        for event <- channel["inbound"] do
          assert is_binary(Protocol.channel_event_schema(topic, event["event"])),
                 "#{topic} #{event["event"]} has no compiled schema"
        end
      end
    end

    test "a join naming the retired protocol version fails closed" do
      expected = Contracts.protocol_version()

      assert {:error, %{error: "protocol_version_mismatch", retry: "never", context: %{expected: ^expected}}} =
               Protocol.check_join("workroom:" <> Ecto.UUID.generate(), %{"protocol_version" => "2.1.0"})
    end

    test "join replies are asserted against the compiled channel schema" do
      topic = "fleet:" <> Ecto.UUID.generate()
      assert :ok = Protocol.assert_channel_reply!(topic, :join, %{team_id: Ecto.UUID.generate(), presence_state: %{}})

      assert_raise Protocol.ResponseError, fn ->
        Protocol.assert_channel_reply!(topic, :join, %{team_id: "not-a-uuid", presence_state: %{}})
      end
    end
  end

  describe "error catalog" do
    test "catalogued atoms resolve to their compiled code and disposition" do
      assert WireErrors.code!(:run_not_found) == "run_not_found"
      assert WireErrors.catalogued?(:unauthorized_credential_class)

      for code <- [
            :cutover_drain_active,
            :cutover_drain_inactive,
            :cutover_drain_mismatch,
            :cutover_drain_state_missing
          ] do
        refute WireErrors.catalogued?(code)
      end

      assert {:error, %{error: "run_not_found", retry: "never"}} = WireErrors.channel_error(:run_not_found)
    end

    test "uncatalogued atoms raise in test instead of leaking inspect/Atom.to_string" do
      assert_raise WireErrors.UncataloguedError, fn -> WireErrors.code!(:definitely_not_catalogued) end

      conn = Plug.Test.conn(:get, "/api/v2/auth/config")

      assert_raise WireErrors.UncataloguedError, fn ->
        WireErrors.error(conn, :definitely_not_catalogued)
      end
    end

    test "every emitted envelope satisfies the compiled wire-error schema" do
      conn = Plug.Test.conn(:get, "/api/v2/auth/config")
      conn = WireErrors.error(conn, :run_not_found, detail: "missing", context: %{run_id: Ecto.UUID.generate()})

      assert conn.halted

      assert {:ok, %{"error" => "run_not_found", "retry" => "never"}} =
               Contracts.decode(:wire_error, conn.resp_body, Settings.contracts_dir())
    end
  end

  defp operation(operation_id) do
    Enum.find(Protocol.operations(), &(&1["operation_id"] == operation_id)) ||
      flunk("manifest is missing #{operation_id}")
  end

  defp normalize_route(path) do
    path
    |> String.replace(~r/:([a-z_]+)/, "{\\1}")
    |> String.replace(~r/\*([a-z_]+)/, "{\\1}")
  end

  defp valid_intent_body do
    %{
      "task_id" => Ecto.UUID.generate(),
      "mode_generation" => 1,
      "stage" => "implement",
      "subject_commit_oid" => String.duplicate("a", 40),
      "contract_rev" => 1,
      "check_policy_sha256" => String.duplicate("b", 64),
      "bundle_revision_id" => Ecto.UUID.generate()
    }
  end

  defp auth_config_payload do
    client_id = Ecto.UUID.generate()
    tenant_id = Ecto.UUID.generate()

    %{
      "schema_version" => "symmetry.v2.auth_config",
      "authority_url" => "https://login.microsoftonline.com/#{tenant_id}/v2.0",
      "client_id" => client_id,
      "tenant_id" => tenant_id,
      "browser_scopes" => ["openid", "profile", "email"],
      "enroll_scope" => "api://#{client_id}/Instance.Enroll"
    }
  end
end
