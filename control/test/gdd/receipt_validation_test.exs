defmodule SymmetryControl.Gdd.ReceiptValidationTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Gdd.Grants
  alias SymmetryControl.Gdd.ReceiptValidation

  @oid String.duplicate("a", 40)
  @other String.duplicate("b", 40)
  @writers ~w(implement simplify)
  @non_publish ~w(implement simplify review gates)
  @all @non_publish ++ ["publish"]

  @publish %{
    "provider" => "github",
    "outcome" => "created",
    "pr_number" => 1,
    "head_oid" => @oid,
    "verified_head_oid" => true
  }
  @review %{"verdict" => "approved", "verified_head_oid" => @oid}
  @gates %{"passed" => true, "outcome" => "passed", "verified_head_oid" => @oid}
  @aborted %{"aborted_phase" => "pre_push", "outcome" => "rejected", "detail" => "remote refused"}

  # {label, stages, state, receipt, expected}
  @cases [
    {"not a map", @all, "succeeded", "ok", {:error, :invalid_receipt}},
    {"empty", @non_publish, "succeeded", %{}, {:error, :invalid_receipt}},
    {"empty publish", ["publish"], "already_issued", %{}, {:error, :unverified_readback}},
    {"bare verified_head_oid", @non_publish, "succeeded", %{"verified_head_oid" => true}, {:error, :unverified_readback}},
    {"approved review", ["review"], "succeeded", @review, :ok},
    {"review by passed", ["review"], "succeeded", @gates, {:error, :unverified_readback}},
    {"review clean", ["review"], "succeeded", %{@review | "verdict" => "clean"}, {:error, :unverified_readback}},
    {"review changes_requested", ["review"], "succeeded", %{@review | "verdict" => "changes_requested"},
     {:error, :unverified_readback}},
    {"review rejected", ["review"], "succeeded", %{@review | "verdict" => "rejected"}, {:error, :unverified_readback}},
    {"review of another OID", ["review"], "succeeded", %{@review | "verified_head_oid" => @other},
     {:error, :head_oid_mismatch}},
    {"gates", ["gates"], "succeeded", @gates, :ok},
    {"gates without outcome", ["gates"], "succeeded", Map.delete(@gates, "outcome"), {:error, :unverified_readback}},
    {"gates without passed", ["gates"], "succeeded", Map.delete(@gates, "passed"), {:error, :unverified_readback}},
    {"gates passed false", ["gates"], "succeeded", %{@gates | "passed" => false}, {:error, :unverified_readback}},
    {"writer passed, head_oid", @writers, "succeeded", %{"passed" => true, "head_oid" => @oid}, :ok},
    {"writer created, subject_commit_oid", @writers, "already_issued",
     %{"outcome" => "created", "subject_commit_oid" => @oid}, :ok},
    {"writer clean", @writers, "succeeded", %{"outcome" => "clean", "verified_head_oid" => @oid}, :ok},
    {"writer without proof", @writers, "succeeded", %{"head_oid" => @oid}, {:error, :unverified_readback}},
    {"writer of another OID", @writers, "succeeded", %{"passed" => true, "head_oid" => @other},
     {:error, :head_oid_mismatch}},
    {"publish", ["publish"], "succeeded", @publish, :ok},
    {"publish found by source ref", ["publish"], "already_issued",
     @publish
     |> Map.delete("verified_head_oid")
     |> Map.merge(%{"outcome" => "found", "provider" => "azure_devops", "verified_source_ref" => true}), :ok},
    {"publish unknown provider", ["publish"], "succeeded", %{@publish | "provider" => "gitlab"},
     {:error, :unverified_readback}},
    {"publish unknown outcome", ["publish"], "succeeded", %{@publish | "outcome" => "queued"},
     {:error, :unverified_readback}},
    {"publish pr_number 0", ["publish"], "succeeded", %{@publish | "pr_number" => 0}, {:error, :unverified_readback}},
    {"publish unverified", ["publish"], "succeeded", %{@publish | "verified_head_oid" => "true"},
     {:error, :unverified_readback}},
    {"publish of another OID", ["publish"], "succeeded", %{@publish | "head_oid" => @other},
     {:error, :head_oid_mismatch}},
    {"aborted", @all, "aborted_before_send", @aborted, :ok},
    {"aborted empty", @all, "aborted_before_send", %{}, {:error, :unverified_readback}},
    {"aborted unknown phase", @all, "aborted_before_send", %{@aborted | "aborted_phase" => "post_push"},
     {:error, :unverified_readback}},
    {"aborted unknown outcome", @all, "aborted_before_send", %{@aborted | "outcome" => "created"},
     {:error, :unverified_readback}},
    {"aborted blank detail", @all, "aborted_before_send", %{@aborted | "detail" => "  "}, {:error, :unverified_readback}},
    {"failed needs no proof", @all, "failed", %{}, :ok}
  ]

  test "a receipt is accepted only with the proof its stage and state require" do
    for {label, stages, state, receipt, expected} <- @cases, stage <- stages do
      assert ReceiptValidation.validate(stage, state, @oid, receipt) == expected,
             "#{label} (#{stage}, #{state})"
    end
  end

  test "a publish destination is complete only with safe branches, an author and provider coordinates" do
    github = %{
      "provider" => "github",
      "repository" => "acme/widgets",
      "source_branch" => "symmetry/change",
      "target_branch" => "main",
      "expected_author" => "bot"
    }

    azure =
      github
      |> Map.delete("repository")
      |> Map.merge(%{"provider" => "azure_devops", "organization" => "o", "project" => "p", "repository_id" => "r"})

    assert Grants.valid_publish_destination?(github)
    assert Grants.valid_publish_destination?(azure)

    invalid =
      Enum.map(~w(provider repository source_branch target_branch expected_author), &Map.delete(github, &1)) ++
        Enum.map(~w(organization project repository_id), &Map.delete(azure, &1)) ++
        [%{github | "repository" => "widgets"}, %{github | "target_branch" => "../escape"}, nil]

    for destination <- invalid do
      refute Grants.valid_publish_destination?(destination), inspect(destination)
    end
  end
end
