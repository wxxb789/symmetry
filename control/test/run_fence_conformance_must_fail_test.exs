defmodule SymmetryControl.RunFenceConformanceMustFailTest do
  use ExUnit.Case, async: false

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Repo
  alias SymmetryControl.RunFenceConformanceTest, as: Replay

  @trace_path Path.expand("../../specs/quint/traces/superseded-generation.itf.json", __DIR__)

  defp load_document, do: Replay.decode_trace!(File.read!(@trace_path))

  defp with_sandbox_owner(fun) do
    owner = Sandbox.start_owner!(Repo, shared: false)

    try do
      fun.()
    after
      Sandbox.stop_owner(owner)
    end
  end

  test "must-fail: altering one recorded error code fails at exactly that step" do
    document = load_document()
    step = Enum.find_index(document["states"], fn state -> get_in(state, ["lastStep", "error"]) == "ownership_lost" end)
    assert is_integer(step) and step > 0
    altered = put_in(document, ["states", Access.at(step), "lastStep", "error"], "lease_expired")

    with_sandbox_owner(fn ->
      error =
        assert_raise RuntimeError, fn ->
          Replay.replay_traces!([{"altered-error", altered}])
        end

      assert error.message =~ "step #{step}"
      assert error.message =~ "lease_expired"
      assert error.message =~ "ownership_lost"
    end)
  end

  test "must-fail: altering one recorded outcome fails at exactly that step" do
    document = load_document()
    step = Enum.find_index(document["states"], fn state -> get_in(state, ["lastStep", "outcome"]) == "rejected" end)
    assert is_integer(step) and step > 0
    altered = put_in(document, ["states", Access.at(step), "lastStep", "outcome"], "accepted")

    with_sandbox_owner(fn ->
      error =
        assert_raise RuntimeError, fn ->
          Replay.replay_traces!([{"altered-outcome", altered}])
        end

      assert error.message =~ "step #{step}"
      assert error.message =~ "accepted"
      assert error.message =~ "rejected"
    end)
  end

  test "must-fail: an unrecognized step action fails rather than skipping" do
    document = load_document()
    altered = put_in(document, ["states", Access.at(1), "lastStep", "stepAction"], "teleport")

    with_sandbox_owner(fn ->
      error =
        assert_raise RuntimeError, fn ->
          Replay.replay_traces!([{"unknown-action", altered}])
        end

      assert error.message =~ "step 1"
      assert error.message =~ "unrecognized step action"
      assert error.message =~ "teleport"
    end)
  end

  test "must-fail: an empty trace set fails closed" do
    error = assert_raise RuntimeError, fn -> Replay.replay_traces!([]) end
    assert error.message =~ "empty"
  end

  test "must-fail: a trace without steps fails closed" do
    document = load_document()
    no_steps = Map.put(document, "states", [hd(document["states"])])
    error = assert_raise RuntimeError, fn -> Replay.replay_traces!([{"no-steps", no_steps}]) end
    assert error.message =~ "no steps"
  end
end
