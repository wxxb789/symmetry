defmodule SymmetryControlWeb.PrReviewDiscoveryTest do
  # async: false - provider config and the Req plug are application env.
  use SymmetryControlWeb.ConnCase, async: false

  import SymmetryControl.PrReviewWorld

  alias SymmetryControl.PrReview

  setup do
    configure()
    serve!()
    %{world: new()}
  end

  defp pending(instance, opts) do
    {:ok, rows} = PrReview.list_pending_for_poster(instance.credential, opts)
    Enum.map(rows, & &1["id"])
  end

  test "review assigns the team's online dedicated poster", %{world: world} do
    request = request!(world)
    assert {:ok, reviewed} = PrReview.run_review(request.id)
    assert reviewed.assigned_poster_instance_id == world.poster.id
    assert pending(world.poster, []) == [request.id]
  end

  test "only an operator-authorized dedicated poster may discover or admit", %{world: world} do
    request = ready!(world)

    for kind <- ["member", "automation"] do
      %{token: token} = Fixtures.enroll(world.user, instance_kind: kind)

      for response <- [
            token |> as() |> get("/api/v2/pr-reviews/pending"),
            token |> as() |> json_post("/api/v2/pr-reviews/#{request.id}/admit", %{})
          ] do
        assert %{"error" => "poster_principal_required"} = json_response(response, 403), kind
      end
    end

    token = world.poster.token
    request_id = request.id

    assert %{"requests" => [%{"id" => ^request_id, "state" => "awaiting_poster"}]} =
             token |> as() |> get("/api/v2/pr-reviews/pending") |> json_response(200)

    assert %{"admission_disposition" => "fresh"} =
             token |> as() |> json_post("/api/v2/pr-reviews/#{request.id}/admit", %{}) |> json_response(200)
  end

  test "an Azure admit over HTTP answers with the integer reviewed iteration" do
    world = new("azure_devops")
    request = ready!(world)
    update!("pr_review_requests", [id: request.id], reviewed_iteration_id: 4)

    assert %{"provider" => "azure_devops", "iteration_id" => 4} =
             world.poster.token
             |> as()
             |> json_post("/api/v2/pr-reviews/#{request.id}/admit", %{})
             |> json_response(200)
  end

  test "at limit 1 the oldest wait goes first, so neither class starves; prefer picks one", %{world: world} do
    stuck = ready!(world, pr_number: 1)
    {:ok, _, :admitted} = PrReview.admit(stuck.id, world.poster.credential)
    fresh = ready!(world, pr_number: 2)

    age = fn request, field, minutes ->
      update!("pr_review_requests", [id: request.id], [{field, DateTime.shift(DateTime.utc_now(), minute: -minutes)}])
    end

    age.(stuck, :updated_at, 10)
    age.(fresh, :inserted_at, 5)
    assert pending(world.poster, limit: 1) == [stuck.id]
    assert pending(world.poster, limit: 1, prefer: "fresh") == [fresh.id]

    age.(fresh, :inserted_at, 20)
    assert pending(world.poster, limit: 1) == [fresh.id]
    assert pending(world.poster, limit: 1, prefer: "readback") == [stuck.id]
    assert Enum.sort(pending(world.poster, limit: 2)) == Enum.sort([stuck.id, fresh.id])
  end

  test "an ambiguous GitHub 404 defers the draft and discovery serves the next one", %{world: world} do
    masked = ready!(world, pr_number: 95)
    next = ready!(world, pr_number: 12)
    serve!(github: github(status: %{"95" => 404}))

    assert PrReview.admit(masked.id, world.poster.credential) == {:error, :github_not_found_or_masked}

    deferred = PrReview.get_request(masked.id)
    assert deferred.state == "awaiting_poster"
    assert DateTime.after?(deferred.defer_until, DateTime.utc_now())
    assert pending(world.poster, limit: 1) == [next.id]
  end
end
