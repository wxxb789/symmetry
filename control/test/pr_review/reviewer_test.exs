defmodule SymmetryControl.PrReview.ReviewerTest do
  # async: false - reviewer config and the Req plug are application env.
  use SymmetryControl.DataCase, async: false

  import SymmetryControl.PrReviewWorld

  alias SymmetryControl.PrReview
  alias SymmetryControl.PrReview.Reviewer

  setup do
    configure()
    %{world: new()}
  end

  test "a packet with non-UTF-8 bytes is never sent" do
    serve!()

    assert Reviewer.run(%{"packet_id" => Ecto.UUID.generate(), "diff" => <<0xFF, 0xFE, 0>>}) ==
             {:error, :egress_scrub_withheld}

    refute_received {:http, "reviewer.test", _, _}
  end

  test "the outgoing body carries separate system and user messages and no secrets", %{world: world} do
    leak = ~s(const password = "super_secret_pw_999"; // #{provider_token()}\n)
    serve!(github: github(diff: "diff --git a/src/a.ts b/src/a.ts\n+#{leak}", blobs: %{"src/a.ts" => leak}))

    request = request!(world)
    assert {:ok, %{state: "awaiting_poster"}} = PrReview.run_review(request.id)

    assert_received {:http, "reviewer.test", _, body}
    assert %{"messages" => [%{"role" => "system"}, %{"role" => "user", "content" => user}]} = Jason.decode!(body)
    assert user =~ "<exported-pr-packet>"
    assert user =~ "[REDACTED:SECRET]"
    refute body =~ "super_secret_pw_999"
    refute body =~ provider_token()
  end

  test "duplicate keys and secret-leaking findings are refused and no draft is stored", %{world: world} do
    duplicated = fn packet_id ->
      ~s({"schema_version":"symmetry.v2.pr_review_result","packet_id":"#{packet_id}",) <>
        ~s("summary_markdown":"a","summary_markdown":"b","findings":[]})
    end

    leaking = fn packet_id ->
      review_result()
      |> Map.merge(%{"packet_id" => packet_id, "summary_markdown" => "see ghp_1234567890abcdefghij1234567890"})
      |> Jason.encode!()
    end

    for {respond, error, number} <- [
          {duplicated, :invalid_reviewer_output, 1},
          {leaking, :reviewer_output_egress_blocked, 2}
        ] do
      serve!(reviewer: reviewer(respond))
      request = request!(world, pr_number: number)

      assert PrReview.run_review(request.id) == {:error, error}
      assert %{review_body: nil, state: "failed"} = PrReview.get_request(request.id)
    end
  end
end
