defmodule SymmetryControl.PrReview.AzureBindingTest do
  # async: false - provider config and the Req plug are application env.
  use SymmetryControl.DataCase, async: false

  import SymmetryControl.PrReviewWorld

  alias SymmetryControl.PrReview

  test "an unbound delivery binds live refs and the latest iteration; a duplicate creates no Task" do
    configure()

    items = fn
      "/src/a.ts", oid -> {"application/json", Jason.encode!(%{"content" => "const a = #{binary_part(oid, 0, 1)};\n"})}
      "/src/deleted.ts", _oid -> {"text/plain", "const removed = true;\n"}
    end

    serve!(azure: azure(changes: [change("edit", "/src/a.ts"), change("delete", "/src/deleted.ts")], items: items))
    world = new("azure_devops")
    [first, duplicate] = for id <- ["notification-1", "notification-2"], do: unbound!(world, id)

    for request <- [first, duplicate] do
      assert %{state: "unbound", base_oid: nil, task_id: nil} = request
    end

    assert {:ok, reviewed} = PrReview.run_review(first.id)
    assert %{state: "awaiting_poster", reviewed_iteration_id: 4} = reviewed
    assert {reviewed.base_oid, reviewed.head_oid} == {base_oid(), head_oid()}

    diff = reviewed.packet["diff"]
    assert diff =~ "-const a = 1;"
    assert diff =~ "+const a = 2;"
    assert diff =~ "--- a/src/deleted.ts\n+++ /dev/null"

    assert PrReview.run_review(duplicate.id) == {:ok, :skipped}
    assert %{state: "superseded", task_id: nil} = PrReview.get_request(duplicate.id)
    assert count("tasks", project_id: world.project) == 1
  end
end
