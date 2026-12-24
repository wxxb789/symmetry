defmodule SymmetryControl.RunFenceConformanceMustFailTest do
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.RunFenceConformanceTest, as: Replay

  @states ["counterexample", "state"]

  test "must-fail: replacing a progress action with clock advance fails instead of skipping it" do
    trace = Replay.load_trace!("WitnessProgressAtExpiry")
    altered = put_in(trace, @states ++ [Access.at(-1), Access.at(1), "lastStep", "stepAction"], "advance_clock")

    error = assert_raise ExUnit.AssertionError, fn -> Replay.replay!("altered-action", altered) end
    [last, _] = trace |> get_in(@states) |> List.last()
    assert error.message == "altered-action step #{last}: TLC edge and lastStep disagree"
  end

  test "must-fail: an impossible model rejection fails against the real progress reply" do
    trace = Replay.load_trace!("WitnessProgressAtExpiry")

    altered =
      put_in(trace, @states ++ [Access.at(-1), Access.at(1), "lastReply"], %{
        "outcome" => "rejected",
        "error" => "lease_expired"
      })

    error = assert_raise ExUnit.AssertionError, fn -> Replay.replay!("altered-outcome", altered) end
    [last, _] = trace |> get_in(@states) |> List.last()
    assert error.message == ~s(altered-outcome step #{last} progress: expected {:error, "lease_expired"}, got :accepted)
  end

  test "must-fail: a counterexample without steps is rejected" do
    trace = Replay.load_trace!("WitnessProgressAtExpiry")

    error =
      assert_raise ExUnit.AssertionError, fn ->
        Replay.replay!("no-steps", update_in(trace, @states, &Enum.take(&1, 1)))
      end

    assert error.message == "no-steps: TLC counterexample has no steps"
  end
end
