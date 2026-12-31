defmodule SymmetryControlWeb.PrReviewSettlementTest do
  # async: false - provider config and the Req plug are application env.
  use SymmetryControlWeb.ConnCase, async: false

  import SymmetryControl.PrReviewWorld

  alias SymmetryControl.PrReview
  alias SymmetryControl.Workrooms.Driver

  setup do
    configure()
    serve!()
    world = new()
    %{world: world, request: ready!(world)}
  end

  defp admit!(world, request) do
    {:ok, submission, :admitted} = PrReview.admit(request.id, world.poster.credential)
    submission
  end

  defp receipt(action_key, request, state, overrides \\ %{}) do
    %{
      "schema_version" => "symmetry.v2.gdd_publication_result",
      "action_key" => action_key,
      "task_id" => request.task_id,
      "stage" => "review",
      "subject_commit_oid" => request.head_oid,
      "state" => state,
      "remote_receipt" =>
        Map.merge(
          %{
            "provider" => "github",
            "outcome" => "posted",
            "actor" => "symmetry-bot",
            "review_id" => 91,
            "commit_oid" => request.head_oid
          },
          overrides
        )
    }
  end

  defp put_receipt(world, path_key, body),
    do: world.poster.token |> as() |> json_put("/api/v2/receipts/pr-reviews/#{path_key}", body)

  test "a receipt settles only with verified remote evidence under its own action key", ctx do
    %{"action_key" => key} = admit!(ctx.world, ctx.request)

    for {name, change} <- [
          {"no review id", &Map.delete(&1, "review_id")},
          {"another actor", &Map.put(&1, "actor", "mallory")},
          {"another commit", &Map.put(&1, "commit_oid", base_oid())}
        ] do
      body = key |> receipt(ctx.request, "succeeded") |> Map.update!("remote_receipt", change)

      assert %{"error" => "unverified_readback"} = ctx.world |> put_receipt(key, body) |> json_response(422), name
    end

    mismatch = put_receipt(ctx.world, key, receipt("prreview:submit:otherkey1", ctx.request, "succeeded"))
    assert %{"error" => "action_key_mismatch"} = json_response(mismatch, 400)
    assert PrReview.get_request(ctx.request.id).state == "dispatch_admitted"

    assert %{"state" => "succeeded"} =
             ctx.world |> put_receipt(key, receipt(key, ctx.request, "succeeded")) |> json_response(200)

    assert PrReview.get_request(ctx.request.id).state == "succeeded"
  end

  test "takeover retires unadmitted reviews and leaves admitted ones readback-only", ctx do
    %{world: world, request: admitted} = ctx
    %{"action_key" => key} = admit!(world, admitted)
    unadmitted = ready!(world, pr_number: 13)

    for request <- [admitted, unadmitted] do
      {:ok, _} =
        Driver.pause_take_over(request.task_id, Fixtures.sign_in(world.user), %{
          expected_driver_revision: 1,
          expected_mode_generation: 1
        })
    end

    assert PrReview.get_request(unadmitted.id).state == "superseded"
    assert PrReview.get_request(admitted.id).state == "potentially_issued"

    assert {:ok, [%{"id" => id}]} = PrReview.list_pending_for_poster(world.poster.credential)
    assert id == admitted.id

    assert {:ok, %{"admission_disposition" => "replay_readback_only"}, :replay_readback_only} =
             PrReview.admit(admitted.id, world.poster.credential)

    # A bare "head verified" claim is not evidence that the review exists.
    bare =
      admitted
      |> then(&receipt(key, &1, "already_issued"))
      |> Map.put("remote_receipt", %{"provider" => "github", "outcome" => "found", "verified_head_oid" => true})

    assert PrReview.record_receipt(key, world.poster.credential, bare) == {:error, :unverified_readback}

    found = receipt(key, admitted, "already_issued", %{"outcome" => "found"})
    assert {:ok, %{state: "already_issued"}} = PrReview.record_receipt(key, world.poster.credential, found)
    assert PrReview.get_request(admitted.id).state == "already_issued"
  end
end
