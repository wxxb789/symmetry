defmodule SymmetryControl.Webhooks.AzureDevopsTest do
  # async: false - configures trusted proxies through global application env.
  use SymmetryControlWeb.ConnCase, async: false

  alias SymmetryControl.Webhooks.Helper

  setup do
    put_env(:webhooks, trusted_proxies: ["127.0.0.1/32"], allow_insecure_loopback: false)

    project_id = Fixtures.project()

    repository =
      row!("repositories", id: Fixtures.repository(project_id, %{provider: "azure_devops"}))

    {trigger, secret} =
      Fixtures.trigger(repository.id, %{provider: "azure_devops", organization: "acme", project_name: "project"})

    payload = %{
      "subscriptionId" => trigger.subscription_id,
      "notificationId" => 42,
      "eventType" => "git.pullrequest.created",
      "resource" => %{
        "pullRequestId" => 7,
        "title" => "ADO change",
        "sourceRefName" => "refs/heads/feature",
        "targetRefName" => "refs/heads/main",
        "createdBy" => %{"uniqueName" => "dev@example.com"},
        "lastMergeSourceCommit" => %{"commitId" => Fixtures.oid()},
        "lastMergeTargetCommit" => %{"commitId" => Fixtures.oid()},
        "lastMergeCommit" => %{"commitId" => Fixtures.oid()},
        "repository" => %{
          "id" => repository.external_id,
          "remoteUrl" => "https://dev.azure.com/acme/project/_git/repo"
        }
      }
    }

    %{payload: payload, authorization: Helper.azure_authorization(secret)}
  end

  defp deliver(ctx, payload, opts \\ []) do
    conn = %{api_conn() | remote_ip: Keyword.get(opts, :peer, {127, 0, 0, 1})}
    conn = if proto = Keyword.get(opts, :proto, "https"), do: put_req_header(conn, "x-forwarded-proto", proto), else: conn

    conn
    |> put_req_header("authorization", Keyword.get(opts, :authorization, ctx.authorization))
    |> json_post("/api/v2/webhooks/azure-devops", payload)
  end

  test "requires HTTPS, or a forwarded proto from a trusted proxy, then the Basic secret", ctx do
    for opts <- [[proto: nil], [peer: {203, 0, 113, 9}]] do
      assert json_response(deliver(ctx, ctx.payload, opts), 426)["error"] == "https_required"
    end

    wrong = deliver(ctx, ctx.payload, authorization: Helper.azure_authorization("wrong"))
    assert json_response(wrong, 401)["error"] == "invalid_signature"
    assert count("webhook_deliveries") == 0

    # A direct TLS connection needs no proxy header.
    direct =
      api_conn()
      |> put_req_header("authorization", ctx.authorization)
      |> json_post("https://www.example.com/api/v2/webhooks/azure-devops", ctx.payload)

    assert json_response(direct, 202)
  end

  test "a missing, foreign or look-alike repository URL is refused", ctx do
    for url <- [
          nil,
          "https://dev.azure.com/evil-org/project/_git/repo",
          "https://acme.evil.visualstudio.com/project/_git/repo",
          "http://dev.azure.com/acme/project/_git/repo"
        ] do
      payload =
        update_in(ctx.payload, ["resource", "repository"], fn repository ->
          if url, do: Map.put(repository, "remoteUrl", url), else: Map.delete(repository, "remoteUrl")
        end)

      assert json_response(deliver(ctx, payload), 403)["error"] == "repository_mismatch", inspect(url)
    end

    assert count("webhook_deliveries") == 0
  end

  test "an integer notificationId is accepted once, unbound and without merge-commit OIDs", ctx do
    accepted = json_response(deliver(ctx, ctx.payload), 202)
    assert %{"provider" => "azure_devops", "delivery_id" => "42"} = accepted

    request = row!("pr_review_requests", id: accepted["request_id"])
    assert {request.base_oid, request.head_oid} == {nil, nil}
    assert request.source_ref_name == "refs/heads/feature"

    assert json_response(deliver(ctx, ctx.payload), 200)["duplicate"]
    assert count("webhook_deliveries") == 1
  end
end
