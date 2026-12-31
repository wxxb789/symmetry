defmodule SymmetryControlWeb.RecallTokenTest do
  @moduledoc "Recall tokens: who may mint them, and how they die with their parent instance."
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.Accounts

  @path "/api/v2/recall-tokens"

  defp mint(token, attrs \\ %{}) do
    body = Map.merge(%{"schema_version" => "symmetry.v2.recall_token_request"}, attrs)
    token |> as() |> json_post(@path, body)
  end

  defp mcp(token),
    do: token |> as() |> json_post("/mcp/symmetry", %{"jsonrpc" => "2.0", "id" => 1, "method" => "tools/list"})

  test "a member instance mints a recall token with a bounded lifetime" do
    instance = Fixtures.enroll()

    assert %{"token" => "sym_recall_" <> _ = token, "expires_at" => expires_at} =
             instance.token |> mint(%{"expires_in_seconds" => 60}) |> json_response(201)

    {:ok, expiry, 0} = DateTime.from_iso8601(expires_at)
    assert DateTime.diff(expiry, DateTime.utc_now()) <= 60
    assert {:ok, %{kind: :recall_mcp_token}} = Accounts.authenticate_recall(token)

    for ttl <- [59, 43_201] do
      assert %{"context" => %{"class" => "schema_invalid"}} =
               instance.token |> mint(%{"expires_in_seconds" => ttl}) |> json_response(400)
    end
  end

  test "an automation instance cannot mint recall tokens" do
    instance = Fixtures.enroll(Fixtures.user(), instance_kind: "automation")

    assert %{"error" => "unauthorized_credential_class"} = instance.token |> mint() |> json_response(403)
    assert count("recall_tokens", parent_instance_id: instance.id) == 0
  end

  test "revoking an instance immediately rejects its HTTP and child recall MCP requests" do
    user = Fixtures.user()
    instance = Fixtures.enroll(user)
    recall = Fixtures.recall(instance)
    assert mcp(recall.token).status == 200

    session = Fixtures.sign_in(user)
    assert session.raw_token |> as() |> post("/api/v2/instances/#{instance.id}/revoke") |> response(204)

    for response <- [mint(instance.token), mcp(recall.token)] do
      assert %{"error" => "credential_revoked"} = json_response(response, 401)
    end
  end
end
