defmodule SymmetryControl.RunFenceConformanceMustFailTest do
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.RunFenceConformanceTest, as: Replay

  @trace_path Path.expand("../../specs/quint/traces/superseded-generation.itf.json", __DIR__)
  @writer_trace_path Path.expand("../../specs/quint/traces/writer-contention-readers-proceed.itf.json", __DIR__)
  @stale_trace_path Path.expand("../../specs/quint/traces/stale-generation-receipt-rejected.itf.json", __DIR__)

  defp load_document, do: Replay.decode_trace!(File.read!(@trace_path))

  test "must-fail: altering one recorded error code fails at exactly that step" do
    document = load_document()
    step = Enum.find_index(document["states"], fn state -> get_in(state, ["lastStep", "error"]) == "ownership_lost" end)
    assert is_integer(step) and step > 0
    altered = put_in(document, ["states", Access.at(step), "lastStep", "error"], "lease_expired")

    error =
      assert_raise RuntimeError, fn ->
        Replay.replay_traces!([{"altered-error", altered}])
      end

    assert error.message =~ "step #{step}"
    assert error.message =~ "lease_expired"
    assert error.message =~ "ownership_lost"
  end

  test "must-fail: altering one recorded outcome fails at exactly that step" do
    document = load_document()
    step = Enum.find_index(document["states"], fn state -> get_in(state, ["lastStep", "outcome"]) == "rejected" end)
    assert is_integer(step) and step > 0
    altered = put_in(document, ["states", Access.at(step), "lastStep", "outcome"], "accepted")

    error =
      assert_raise RuntimeError, fn ->
        Replay.replay_traces!([{"altered-outcome", altered}])
      end

    assert error.message =~ "step #{step}"
    assert error.message =~ "accepted"
    assert error.message =~ "rejected"
  end

  test "must-fail: an unrecognized step action fails rather than skipping" do
    document = load_document()
    altered = put_in(document, ["states", Access.at(1), "lastStep", "stepAction"], "teleport")

    error =
      assert_raise RuntimeError, fn ->
        Replay.replay_traces!([{"unknown-action", altered}])
      end

    assert error.message =~ "step 1"
    assert error.message =~ "unrecognized step action"
    assert error.message =~ "teleport"
  end

  test "must-fail: an empty trace set fails closed" do
    error = assert_raise RuntimeError, fn -> Replay.replay_traces!([]) end
    assert error.message =~ "empty"
  end

  test "must-fail: altering one recorded Writer Lock error code fails at exactly that step" do
    document = Jason.decode!(File.read!(@writer_trace_path))
    step = Enum.find_index(document["states"], fn state -> get_in(state, ["lastStep", "error"]) == "worktree_claimed" end)
    assert is_integer(step) and step > 0
    altered = put_in(document, ["states", Access.at(step), "lastStep", "error"], "lease_expired")

    error =
      assert_raise RuntimeError, fn ->
        Replay.replay_traces!([{"altered-writer-error", altered}])
      end

    assert error.message =~ "step #{step}"
    assert error.message =~ "lease_expired"
    assert error.message =~ "worktree_claimed"
  end

  test "must-fail: altering a recorded stop-proof generation fails at that step" do
    document = Replay.decode_trace!(File.read!(@stale_trace_path))
    step = Enum.find_index(document["states"], fn state -> get_in(state, ["lastStep", "stepAction"]) == "record_stop_proof" end)
    assert is_integer(step) and step > 0
    altered = put_in(document, ["states", Access.at(step), "lastStep", "proofGeneration"], 2)

    error =
      assert_raise RuntimeError, fn ->
        Replay.replay_traces!([{"altered-proof-gen", altered}])
      end

    assert error.message =~ "step #{step}"
    assert error.message =~ "rejected"
    assert error.message =~ "accepted"
  end

  test "must-fail: altering an accepted claim release proof generation fails at that step" do
    document = Replay.decode_trace!(File.read!(@stale_trace_path))

    step =
      Enum.find_index(document["states"], fn state ->
        observation = state["lastStep"]
        observation["stepAction"] == "release_claim" and observation["outcome"] == "accepted"
      end)

    assert is_integer(step) and step > 0

    altered =
      update_in(document, ["states", Access.at(step), "lastStep", "proofGeneration", "#bigint"], fn generation ->
        Integer.to_string(String.to_integer(generation) + 1)
      end)

    name = "altered-release-proof-gen"

    assert_raise RuntimeError,
                 "trace #{name} step #{step} action=release_claim: " <>
                   ~s(expected outcome="accepted" error="" got outcome="rejected" error="ownership_lost"),
                 fn -> Replay.replay_traces!([{name, altered}]) end
  end

  test "must-fail: a trace without steps fails closed" do
    document = load_document()
    no_steps = Map.put(document, "states", [hd(document["states"])])
    error = assert_raise RuntimeError, fn -> Replay.replay_traces!([{"no-steps", no_steps}]) end
    assert error.message =~ "no steps"
  end
end
