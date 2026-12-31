defmodule SymmetryControl.Webhooks.EnqueueAtomicityTest do
  # Real connections: the Oban unique lock must be held by another transaction, which
  # needs a live Oban instance in place of the suite's manual-testing one.
  use SymmetryControl.ConcurrencyCase

  import Phoenix.ConnTest, only: [json_response: 2]
  import Plug.Conn, only: [put_req_header: 3]
  import SymmetryControlWeb.ConnCase, only: [api_conn: 0, json_post: 3]

  alias SymmetryControl.Webhooks.Helper

  setup do
    Helper.enable_reviewer!()

    :ok = Supervisor.terminate_child(SymmetryControl.Supervisor, Oban)
    on_exit(fn -> {:ok, _} = Supervisor.restart_child(SymmetryControl.Supervisor, Oban) end)
    start_supervised!({Oban, repo: Repo, queues: false, plugins: false, peer: false, stager: false})

    repository = row!("repositories", id: Fixtures.repository(Fixtures.project()))
    {trigger, secret} = Fixtures.trigger(repository.id)

    body =
      Jason.encode!(%{
        "action" => "opened",
        "repository" => %{"full_name" => repository.full_name},
        "pull_request" => %{"number" => 1, "base" => %{"sha" => Fixtures.oid()}, "head" => %{"sha" => Fixtures.oid()}}
      })

    headers = Helper.github_headers(trigger, secret, "delivery-1", body)

    deliver = fn ->
      headers
      |> Enum.reduce(api_conn(), fn {name, value}, conn -> put_req_header(conn, name, value) end)
      |> json_post("/api/v2/webhooks/github", body)
    end

    %{deliver: deliver}
  end

  # Before the ingest's own insert, another transaction takes the unique lock for the
  # same request.
  defp hold_lock_during(deliver) do
    test = self()
    handler = make_ref()

    :telemetry.attach(
      handler,
      [:oban, :engine, :insert_job, :start],
      fn _, _, %{changeset: changeset}, _ ->
        if self() == test, do: Process.put(:holder, hold!(fn -> Oban.insert!(changeset) end))
      end,
      nil
    )

    result = deliver.()
    :telemetry.detach(handler)
    {result, Process.delete(:holder)}
  end

  test "a lost unique lock rolls the whole delivery back, and redelivery binds the job to the attempt", ctx do
    {result, holder} = hold_lock_during(ctx.deliver)

    assert json_response(result, 500)["error"] == "enqueue_failed"

    for table <- ["webhook_deliveries", "pr_review_requests", "tasks", "oban_jobs"] do
      assert count(table) == 0, table
    end

    release!(holder)
    Repo.delete_all(Oban.Job)

    assert %{"status" => "accepted", "duplicate" => false, "request_id" => request_id} =
             json_response(ctx.deliver.(), 202)

    assert [%{id: job_id, args: %{"request_id" => ^request_id, "job_nonce" => nonce}}] = rows("oban_jobs")

    request = row!("pr_review_requests", id: request_id)
    assert request.attempt_nonce == "#{nonce}:attempt:1"
    assert request.review_receipt == %{"oban_job_id" => job_id, "attempt_reserved" => true}
  end
end
