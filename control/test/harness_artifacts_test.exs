defmodule SymmetryControl.HarnessArtifactsTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.HarnessArtifacts

  # Control's publish gate and the daemon engine must classify the same shared
  # fixtures identically; either side alone would let executable content through
  # without the explicit acknowledgement.
  test "executable classification matches the shared fixtures" do
    path = Path.join([__DIR__, "..", "..", "contracts", "v2", "fixtures", "executable", "cases.json"])
    cases = path |> File.read!() |> Jason.decode!() |> Map.fetch!("cases")

    assert length(cases) >= 8

    for test_case <- cases do
      # Production classifies the canonicalized artifact (decoded bytes + sorted
      # collections), never the raw wire form.
      assert {:ok, canonical} = HarnessArtifacts.canonicalize([test_case["artifact"]])

      assert HarnessArtifacts.executable?(canonical) == test_case["expected_executable"],
             "#{test_case["name"]}: classification disagreed with the daemon"
    end
  end
end
