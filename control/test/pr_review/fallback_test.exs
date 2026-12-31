defmodule SymmetryControl.PrReview.FallbackTest do
  # async: false - reviewer config and the Req plug are application env.
  use SymmetryControl.DataCase, async: false

  import SymmetryControl.PrReviewWorld

  alias SymmetryControl.PrReview

  setup do
    configure()
    serve!()
    :ok
  end

  defp human!(world, request_id) do
    request = PrReview.get_request(request_id)
    assert request.state == "waiting_for_human_runner"

    assert %{state: "waiting_for_human_runner", execution_mode: "trigger"} = row!("tasks", id: request.task_id)
    assert inbox(world, request.task_id) == 1
    request
  end

  test "without a qualified runner at intake the request goes to a human" do
    world = new()
    unconfigure()
    assert {:created, request} = ingest(world)
    human!(world, request.id)
  end

  test "losing the reviewer before the first run or before a retry goes to a human" do
    world = new()

    for {number, before_loss} <- [
          {1, fn _request -> :ok end},
          {2,
           fn request ->
             serve!(reviewer: status(503))
             assert {:error, _} = PrReview.run_review(request.id)
           end}
        ] do
      configure()
      request = request!(world, pr_number: number)
      assert request.state == "pending"
      before_loss.(request)

      unconfigure()
      assert {:ok, _} = PrReview.run_review(request.id)
      human!(world, request.id)
    end
  end

  test "distinct Azure notifications for one PR share one inbox Task" do
    world = new("azure_devops")

    # Unqualified at intake: the second delivery coalesces onto the first request.
    unconfigure()
    first = unbound!(world, "notification-1", 1)
    assert unbound!(world, "notification-2", 1).id == first.id
    human!(world, first.id)

    # Qualified at intake, disabled before the unbound jobs run.
    configure()
    queued = [unbound!(world, "notification-3", 2), unbound!(world, "notification-4", 2)]
    unconfigure()
    for request <- queued, do: assert({:ok, _} = PrReview.run_review(request.id))

    assert [winner, loser] = Enum.map(queued, &PrReview.get_request(&1.id))
    assert %{state: "waiting_for_human_runner"} = winner
    assert %{state: "superseded"} = loser
    assert loser.task_id == winner.task_id
    assert inbox(world, winner.task_id) == 1
    assert count("tasks", project_id: world.project) == 2
  end
end
