defmodule SymmetryControl.PrReview.WorkerAttemptsTest do
  # async: false - reviewer config and the Req plug are application env.
  use SymmetryControl.DataCase, async: false

  import SymmetryControl.PrReviewWorld

  alias SymmetryControl.PrReview
  alias SymmetryControl.PrReview.HumanFallback
  alias SymmetryControl.PrReview.Worker

  setup do
    configure()
    serve!()
    :ok
  end

  # The job as the webhook enqueues it: attempt 1's nonce is reserved on the request.
  defp job!(request) do
    nonce = Ecto.UUID.generate()
    {:ok, job} = %{"request_id" => request.id, "job_nonce" => nonce} |> Worker.new() |> Repo.insert()
    PrReview.bind_originating_job!(request.id, job.id, nonce)
    job
  end

  defp dispatched!(request, job, attempt, overrides \\ []) do
    set =
      Keyword.merge(
        [
          state: "review_dispatched",
          review_attempts: attempt,
          attempt_nonce: "#{job.args["job_nonce"]}:attempt:#{attempt}",
          dispatched_at: DateTime.utc_now(),
          review_receipt: %{"oban_job_id" => job.id}
        ],
        overrides
      )

    update!("pr_review_requests", [id: request.id], set)
  end

  defp lifeline_discard(discarded),
    do: Worker.handle_telemetry([:oban, :plugin, :stop], %{}, %{plugin: Oban.Lifeline, discarded_jobs: [discarded]}, nil)

  defp state(request), do: PrReview.get_request(request.id).state

  test "a transient 5xx leaves the request pending and the retry reaches the poster" do
    world = new()
    request = request!(world)
    job = job!(request)

    serve!(reviewer: status(503))
    assert {:error, {:reviewer_status, 503}} = Worker.perform(%{job | attempt: 1})
    assert state(request) == "pending"

    serve!()
    assert :ok = Worker.perform(%{job | attempt: 2})
    assert %{state: "awaiting_poster", review_attempts: 2} = PrReview.get_request(request.id)
  end

  test "a later attempt recovers a row its crashed predecessor left dispatched" do
    request = request!(new())
    job = job!(request)
    dispatched!(request, job, 1)

    assert :ok = Worker.perform(%{job | attempt: 2})
    assert state(request) == "awaiting_poster"
  end

  test "claim ownership only ever advances" do
    reserved = %{
      state: "pending",
      review_attempts: 0,
      review_receipt: %{"attempt_reserved" => true},
      attempt_nonce: "j:attempt:1"
    }

    spent = %{reserved | review_attempts: 1, review_receipt: %{}}
    active = %{spent | state: "review_dispatched", review_attempts: 3, attempt_nonce: "j:attempt:3"}

    for {locked, incoming, job_id, allowed?} <- [
          {reserved, "j:attempt:1", 7, true},
          {spent, "j:attempt:1", 7, false},
          {spent, "j:attempt:2", 7, true},
          {active, "j:attempt:2", 7, false},
          {active, "j:attempt:4", 7, true},
          {active, "j:attempt:4", 8, false},
          {active, "other:attempt:3", 7, false},
          {active, nil, 7, false}
        ] do
      assert HumanFallback.monotonic_claim_allowed?(locked, incoming, job_id, 7) == allowed?,
             inspect({locked.attempt_nonce, incoming, job_id})
    end
  end

  test "a stale attempt of the same job neither reclaims nor overwrites the newer one" do
    request = request!(new())
    job = job!(request)
    dispatched!(request, job, 2)
    newer = PrReview.get_request(request.id)

    assert :ok = Worker.perform(%{job | attempt: 1})
    unconfigure()
    assert :ok = Worker.perform(%{job | attempt: 1})
    lifeline_discard(%{job | attempt: 1})
    Worker.handle_telemetry([:oban, :job, :exception], %{}, %{job: %{job | attempt: 1, max_attempts: 1}}, nil)

    assert PrReview.get_request(request.id) == newer
  end

  test "a final-attempt exception or a Lifeline discard hands the request to a human once" do
    world = new()

    for {number, discard} <- [
          {1, &Worker.handle_telemetry([:oban, :job, :exception], %{}, %{job: %{&1 | attempt: 3}}, nil)},
          {2, &lifeline_discard(%{id: &1.id, queue: "pr_review", state: "discarded"})}
        ] do
      request = request!(world, pr_number: number)
      job = job!(request)
      # Lifeline reports only the id, so the attempt is read from the job row.
      update_job = from(j in Oban.Job, where: j.id == ^job.id)
      Repo.update_all(update_job, set: [attempt: 3])
      dispatched!(request, job, 3)

      discard.(job)
      discard.(job)

      routed = PrReview.get_request(request.id)
      assert routed.state == "waiting_for_human_runner"
      assert inbox(world, routed.task_id) == 1
    end

    assert count("tasks", project_id: world.project) == 2
  end

  test "three failed live bindings leave the request unbound, then route it to one human Task" do
    world = new("azure_devops")
    request = unbound!(world, "notification-1")
    job = job!(request)
    serve!(azure: status(503))

    for attempt <- 1..3 do
      assert {:error, {:upstream_status, 503}} = Worker.perform(%{job | attempt: attempt})
      assert %{state: "unbound", review_attempts: ^attempt} = PrReview.get_request(request.id)
    end

    Worker.handle_telemetry([:oban, :job, :exception], %{}, %{job: %{job | attempt: 3}}, nil)

    routed = PrReview.get_request(request.id)
    assert routed.state == "waiting_for_human_runner"
    assert inbox(world, routed.task_id) == 1
    assert count("tasks", project_id: world.project) == 1
  end

  test "the sweep takes exhausted and discarded-job rows but leaves live jobs alone" do
    world = new()
    [exhausted, discarded, live] = for number <- 1..3, do: request!(world, pr_number: number)
    jobs = Map.new([exhausted, discarded, live], &{&1.id, job!(&1)})

    dispatched!(exhausted, jobs[exhausted.id], 3, dispatched_at: DateTime.shift(DateTime.utc_now(), minute: -10))
    discarded_job = jobs[discarded.id].id
    Repo.update_all(from(j in Oban.Job, where: j.id == ^discarded_job), set: [state: "discarded"])

    assert PrReview.sweep_exhausted_dispatches() == 2

    assert Enum.map([exhausted, discarded, live], &state/1) ==
             ["waiting_for_human_runner", "waiting_for_human_runner", "pending"]
  end
end
