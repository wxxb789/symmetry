defmodule SymmetryControl.Webhooks.GithubTest do
  # async: false - enables the reviewer through global application env.
  use SymmetryControlWeb.ConnCase, async: false

  alias SymmetryControl.Webhooks.Helper

  @base String.duplicate("1", 40)
  @head String.duplicate("2", 40)

  setup do
    Helper.enable_reviewer!()

    project_id = Fixtures.project()
    repository = row!("repositories", id: Fixtures.repository(project_id))
    {trigger, secret} = Fixtures.trigger(repository.id)

    payload = %{
      "action" => "opened",
      "repository" => %{"full_name" => repository.full_name},
      "pull_request" => %{
        "number" => 12,
        "title" => "Add widget",
        "user" => %{"login" => "mallory"},
        "base" => %{"sha" => @base},
        "head" => %{"sha" => @head}
      }
    }

    %{trigger: trigger, secret: secret, payload: payload}
  end

  defp deliver(ctx, delivery, payload, signed \\ nil) do
    body = Jason.encode!(payload)
    signed = Jason.encode!(signed || payload)

    ctx.trigger
    |> Helper.github_headers(ctx.secret, delivery, signed)
    |> Enum.reduce(api_conn(), fn {name, value}, conn -> put_req_header(conn, name, value) end)
    |> json_post("/api/v2/webhooks/github", body)
  end

  defp written do
    {count("webhook_deliveries"), count("pr_review_requests"), count("oban_jobs", queue: "pr_review")}
  end

  test "a signed delivery records one delivery, one pending request and Task, and one job", ctx do
    body = json_response(deliver(ctx, "d-1", ctx.payload), 202)

    assert body["status"] == "accepted"
    assert written() == {1, 1, 1}
    request = row!("pr_review_requests", id: body["request_id"])
    assert request.state == "pending"
    assert row!("tasks", id: request.task_id).state == "pending"
  end

  test "a tampered body or another repository is refused without writes", ctx do
    tampered = Map.put(ctx.payload, "action", "closed")
    conn = deliver(ctx, "d-1", tampered, ctx.payload)
    assert json_response(conn, 401)["error"] == "invalid_signature"

    foreign = put_in(ctx.payload, ["repository", "full_name"], "evil/fork")
    assert json_response(deliver(ctx, "d-2", foreign), 403)["error"] == "repository_mismatch"

    assert written() == {0, 0, 0}
  end

  test "a repeated delivery or the same PR revision again adds no request or job", ctx do
    first = json_response(deliver(ctx, "d-1", ctx.payload), 202)
    assert json_response(deliver(ctx, "d-1", ctx.payload), 200)["duplicate"]

    again = json_response(deliver(ctx, "d-2", ctx.payload), 202)
    assert again["request_id"] == first["request_id"]
    assert written() == {2, 1, 1}
  end
end
