defmodule SymmetryControlWeb.ProtocolDecodeTest do
  use ExUnit.Case, async: true

  alias SymmetryControlWeb.Plugs.ProtocolOperation
  alias SymmetryControlWeb.Protocol

  defp operation(operation_id), do: Enum.find(Protocol.operations(), &(&1["operation_id"] == operation_id))

  defp routed(method, path, operation_id, raw_body \\ "") do
    method
    |> Plug.Test.conn(path)
    |> Plug.Conn.assign(:raw_body, raw_body)
    |> Plug.Conn.put_private(:protocol_operation, operation(operation_id))
  end

  test "a request body decodes against the operation schema, with no lenient fallback" do
    body = %{
      "schema_version" => "symmetry.v2.gdd_intent_create",
      "task_id" => Ecto.UUID.generate(),
      "mode_generation" => 1,
      "stage" => "implement",
      "subject_commit_oid" => String.duplicate("a", 40),
      "contract_rev" => 1,
      "check_policy_sha256" => String.duplicate("b", 64),
      "bundle_revision_id" => Ecto.UUID.generate()
    }

    decode = fn raw -> Protocol.decode(routed(:post, "/api/v2/gdd/intents", "Gdd_createGddIntent", raw)) end

    assert decode.(Jason.encode!(body)) == {:ok, body}
    assert {:error, :invalid_json, _detail} = decode.(~s({"task_id":))
    assert {:error, :schema_invalid, _detail} = decode.(~s({"unexpected":true}))
  end

  test "a declared UUID path parameter that is not a UUID is rejected before controller code" do
    conn =
      :put
      |> Plug.Test.conn("/api/v2/runs/not-a-uuid/terminal/t1")
      |> Map.put(:path_params, %{"run_id" => "not-a-uuid", "transition_id" => "t1"})
      |> Plug.Conn.fetch_query_params()
      |> ProtocolOperation.call([])

    assert conn.halted
    assert conn.status == 422
    assert %{"error" => "invalid_param", "context" => %{"parameter" => "run_id"}} = Jason.decode!(conn.resp_body)
  end

  test "the operation plug resolves once and later lookups read the stored entry" do
    conn =
      :get
      |> Plug.Test.conn("/api/v2/auth/config")
      |> Plug.Conn.fetch_query_params()
      |> ProtocolOperation.call([])

    assert %{"operation_id" => "Auth_authConfig"} = stored = conn.private.protocol_operation
    # A path that no longer matches any route proves the lookup does not match again.
    assert Protocol.operation(%{conn | path_info: ["nowhere"]}) == {:ok, stored}
  end

  test "test builds assert every HTTP response against its compiled schema" do
    id = Ecto.UUID.generate()
    conn = routed(:get, "/api/v2/auth/config", "Auth_authConfig")

    payload = %{
      "schema_version" => "symmetry.v2.auth_config",
      "authority_url" => "https://login.microsoftonline.com/#{id}/v2.0",
      "client_id" => id,
      "tenant_id" => id,
      "browser_scopes" => ["openid", "profile", "email"],
      "enroll_scope" => "api://#{id}/Instance.Enroll"
    }

    assert %{status: 200} = Protocol.json(conn, :ok, payload)
    assert_raise Protocol.ResponseError, fn -> Protocol.json(conn, :ok, Map.delete(payload, "client_id")) end
  end

  test "test builds assert channel replies against their compiled schema" do
    topic = "fleet:" <> Ecto.UUID.generate()
    reply = %{team_id: Ecto.UUID.generate(), presence_state: %{}}

    assert Protocol.assert_channel_reply!(topic, :join, reply) == :ok

    assert_raise Protocol.ResponseError, fn ->
      Protocol.assert_channel_reply!(topic, :join, %{reply | team_id: "not-a-uuid"})
    end
  end
end
