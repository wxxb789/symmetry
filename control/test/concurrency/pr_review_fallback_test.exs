defmodule SymmetryControl.Concurrency.PrReviewFallbackTest do
  use SymmetryControl.ConcurrencyCase

  alias SymmetryControl.PrReview

  defp configure(enabled?) do
    put_env(:pr_review,
      enabled: enabled?,
      endpoint: "http://127.0.0.1:9/review",
      api_key: "review-key",
      providers: %{azure_devops: %{base_url: "http://127.0.0.1:9", token: "pat"}}
    )
  end

  test "webhook and worker fallbacks for one unbound Azure PR create one human-review task" do
    project_id = Fixtures.project()
    repository_id = Fixtures.repository(project_id, %{provider: "azure_devops"})

    {trigger, _secret} =
      Fixtures.trigger(repository_id, %{provider: "azure_devops", organization: "acme", project_name: "core"})

    poster = Fixtures.enroll(Fixtures.user(), %{instance_kind: "automation"})

    update!("instances", [id: poster.id],
      dedicated_poster: true,
      poster_provider: "azure_devops",
      poster_actor: "bot@acme.com",
      last_heartbeat_at: DateTime.utc_now()
    )

    ingest = fn delivery ->
      Repo.transaction(fn ->
        PrReview.ingest_delivery!(
          %{provider: "azure_devops", pr_number: 55, unbound: true, delivery_id: delivery, trigger_policy_rev: 1},
          trigger
        )
      end)
    end

    configure(true)
    assert {:ok, {:created, %{state: "unbound", task_id: nil} = queued}} = ingest.("delivery-1")
    configure(false)

    assert [{:ok, _}, {:ok, _}] =
             concurrently([fn -> ingest.("delivery-2") end, fn -> PrReview.run_review(queued.id) end])

    assert count("tasks", project_id: project_id) == 1
  end
end
