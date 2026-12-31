defmodule SymmetryControl.Gdd.ReceiptEquivalenceTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Gdd.Intents

  @oid String.duplicate("a", 40)
  @created %{
    "provider" => "github",
    "outcome" => "created",
    "pr_number" => 7,
    "head_oid" => @oid,
    "verified_head_oid" => true,
    "actor" => "Symmetry-Bot"
  }
  @found %{@created | "outcome" => "found", "actor" => "symmetry-bot"}

  defp intent(state, receipt), do: %{stage: "publish", state: state, subject_commit_oid: @oid, remote_receipt: receipt}

  test "a fresh ACK and a readback of one publish effect are equivalent in either order" do
    assert Intents.equivalent_final_receipt?(intent("succeeded", @created), "already_issued", @found)
    assert Intents.equivalent_final_receipt?(intent("already_issued", @found), "succeeded", @created)
  end

  test "another effect, or another outcome, is not equivalent" do
    refute Intents.equivalent_final_receipt?(intent("succeeded", @created), "already_issued", %{@found | "pr_number" => 8})

    refute Intents.equivalent_final_receipt?(intent("succeeded", @created), "already_issued", %{@found | "actor" => "eve"})

    refute Intents.equivalent_final_receipt?(intent("succeeded", @created), "failed", @created)
    refute Intents.equivalent_final_receipt?(intent("failed", %{"a" => 1}), "failed", %{"a" => 2})
  end
end
