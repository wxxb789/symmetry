defmodule SymmetryControl.HarnessPreviewTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.HarnessArtifacts

  # The daemon computes this digest before submitting a proposal and Control
  # recomputes it before honouring consent. A drift between the two would reject
  # every consent as a stale preview.
  test "proposal preview digests match the shared fixtures" do
    path = Path.join([__DIR__, "..", "..", "contracts", "v2", "fixtures", "preview", "cases.json"])
    cases = path |> File.read!() |> Jason.decode!() |> Map.fetch!("cases")

    assert length(cases) >= 2

    for test_case <- cases do
      fields = test_case["fields"]

      digest =
        HarnessArtifacts.proposal_preview_sha256([
          fields["artifact_id"],
          fields["target_path"],
          fields["content_sha256"],
          fields["base_content_sha256"],
          fields["unified_diff"],
          fields["managed_patch"]
        ])

      assert digest == test_case["preview_sha256"], "#{test_case["name"]}: preview digest drifted"
    end
  end
end
