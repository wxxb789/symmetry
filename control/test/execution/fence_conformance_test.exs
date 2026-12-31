defmodule SymmetryControl.Execution.FenceConformanceTest do
  @moduledoc """
  Replays every checked-in TLC witness of `specs/quint/run_fence.qnt` through the public
  Admission, progress, terminal and revocation entry points, comparing each reply and
  post-state with the model. The action map and required error codes come from
  `specs/quint/gate.json`.
  """

  use SymmetryControl.DataCase

  alias SymmetryControl.Accounts
  alias SymmetryControl.Runs

  @quint Path.expand("../../../specs/quint", __DIR__)
  @gate @quint |> Path.join("gate.json") |> File.read!() |> Jason.decode!()
  @traces Path.wildcard(Path.join(@quint, "traces/*.tlc.json"))
  @terminals %{"t1" => "terminal-t1", "t2" => "terminal-t2"}
  @terminal_states %{"d1" => "succeeded", "d2" => "failed"}

  for path <- @traces do
    @external_resource path
    name = Path.basename(path, ".tlc.json")

    test "#{name} replays as modelled" do
      steps = replay!(unquote(name), load(unquote(path)))
      errors = MapSet.new(steps, & &1["lastReply"]["error"])

      assert MapSet.subset?(MapSet.new(@gate["witnesses"][unquote(name)]), errors)
    end
  end

  test "the witnesses cover both runs, every gated error and progress at exact expiry" do
    steps =
      Enum.flat_map(@traces, fn path ->
        [[_, initial] | states] = load(path)["counterexample"]["state"]

        Enum.zip([initial | Enum.map(states, &List.last/1)], Enum.map(states, &List.last/1))
      end)

    assert Enum.sort(Enum.map(@traces, &Path.basename(&1, ".tlc.json"))) == Enum.sort(Map.keys(@gate["witnesses"]))

    progress = for {before, %{"lastStep" => %{"stepAction" => "progress"}} = state} <- steps, do: {before, state}

    assert progress |> Enum.map(fn {_, state} -> state["lastStep"]["runId"] end) |> Enum.uniq() |> Enum.sort() ==
             ~w(r1 r2)

    assert Enum.any?(progress, fn {before, %{"lastStep" => %{"runId" => run}} = state} ->
             state["lastReply"]["error"] == "" and before["clock"] == before["runs"][run]["leaseExpiresAt"]
           end)
  end

  describe "the replayer fails instead of skipping" do
    setup do
      %{trace: load(Path.join(@quint, "traces/WitnessProgressAtExpiry.tlc.json"))}
    end

    test "an altered action", %{trace: trace} do
      altered = put_in(trace, last_state() ++ ["lastStep", "stepAction"], "advance_clock")

      assert_raise ExUnit.AssertionError, ~r/TLC edge and lastStep disagree/, fn -> replay!("altered", altered) end
    end

    test "an altered reply", %{trace: trace} do
      altered = put_in(trace, last_state() ++ ["lastReply"], %{"outcome" => "rejected", "error" => "lease_expired"})

      assert_raise ExUnit.AssertionError, ~r/expected.*lease_expired/s, fn -> replay!("altered", altered) end
    end

    test "a counterexample without steps", %{trace: trace} do
      altered = update_in(trace, ["counterexample", "state"], &Enum.take(&1, 1))

      assert_raise ExUnit.AssertionError, ~r/no steps/, fn -> replay!("altered", altered) end
    end
  end

  defp last_state, do: ["counterexample", "state", Access.at(-1), Access.at(1)]

  defp load(path), do: path |> File.read!() |> Jason.decode!()

  # Returns the replayed model states.
  defp replay!(name, %{"counterexample" => %{"state" => [[_, initial] | [_ | _] = states], "action" => actions}}) do
    assert length(states) == length(actions), "#{name}: missing or extra edges"
    base = World.freeze!()
    world = World.new(bind: false)

    ctx = %{
      world: world,
      base: base,
      instances: %{"r1" => world.instance, "r2" => Fixtures.enroll(world.user)},
      runs: %{}
    }

    assert_post_state!(ctx, initial)

    states
    |> Enum.zip(actions)
    |> Enum.reduce({ctx, initial}, fn {[n, state], [_, action, _]}, {ctx, before} ->
      step = state["lastStep"]
      label = "#{name} step #{n}"

      assert @gate["actions"][action["name"]] == step["stepAction"], "#{label}: TLC edge and lastStep disagree"

      World.freeze!(DateTime.shift(ctx.base, minute: before["clock"]))
      {ctx, result} = dispatch!(ctx, step["stepAction"], step["runId"], step)
      expected = expected(state["lastReply"])

      assert result == expected, "#{label}: expected #{inspect(expected)}, got #{inspect(result)}"
      assert_post_state!(ctx, state)
      {ctx, state}
    end)

    Enum.map(states, &List.last/1)
  end

  defp replay!(name, _document), do: flunk("#{name}: counterexample has no steps")

  defp expected(%{"outcome" => "accepted", "error" => ""}), do: :accepted
  defp expected(%{"outcome" => "replayed", "error" => ""}), do: :replayed
  defp expected(%{"outcome" => "rejected", "error" => error}), do: error

  defp outcome(:ok), do: :accepted
  defp outcome({:ok, {status, _receipt}}), do: status
  defp outcome({:ok, _receipt}), do: :accepted
  defp outcome({:error, reason}), do: Atom.to_string(reason)

  defp dispatch!(ctx, "admit_next", run, _step) do
    world = %{ctx.world | instance: ctx.instances[run]}
    admitted = World.run!(world, access: :readonly, agent: "agent-#{run}")
    {put_in(ctx.runs[run], admitted), :accepted}
  end

  defp dispatch!(ctx, "advance_clock", "", _step), do: {ctx, :accepted}
  defp dispatch!(ctx, "daemon_restart", run, _step), do: {put_in(ctx.runs[run].token, nil), :accepted}

  defp dispatch!(ctx, "revoke_instance", run, _step),
    do: {ctx, outcome(Accounts.revoke_instance(ctx.instances[run].id, ctx.world.user.id))}

  defp dispatch!(ctx, "progress", run, step) do
    record = ctx.runs[run]
    {claim_id, credential} = authority(ctx, run, step)
    {ctx, outcome(Runs.record_progress(record.run_id, %{"claim_id" => claim_id, observed_room_seq: 1}, credential))}
  end

  defp dispatch!(ctx, "terminal", run, step) do
    record = ctx.runs[run]
    {claim_id, credential} = authority(ctx, run, step)
    transition = @terminals[step["tid"]]
    body = World.terminal_body(%{claim_id: claim_id}, transition, @terminal_states[step["digest"]])

    {ctx, outcome(Runs.settle_terminal(record.run_id, transition, body, credential))}
  end

  # A stale generation or runtime epoch in the model is a stale claim_id on the wire.
  defp authority(ctx, run, %{"fence" => fence, "credentialKind" => kind}) do
    record = ctx.runs[run]
    fresh? = fence["generation"] == 1 and fence["runtimeEpoch"] == 0
    claim_id = if fresh?, do: record.claim_id, else: Ecto.UUID.generate()

    credential =
      case kind do
        "instance_token" -> ctx.instances[run].credential
        "run_token" -> %{record.credential | raw_token: record.token}
      end

    {claim_id, credential}
  end

  defp assert_post_state!(ctx, state) do
    for {run, instance} <- ctx.instances do
      model = state["runs"][run]
      revoked? = "inst#{String.last(run)}" in state["revokedInstances"]
      assert is_nil(row!("instances", id: instance.id).revoked_at) != revoked?

      case ctx.runs[run] do
        nil -> assert %{"generation" => 0, "phase" => %{"Pending" => _}} = model
        record -> assert_run!(ctx, run, record, model, revoked?, run in state["lostRunTokens"])
      end
    end
  end

  defp assert_run!(ctx, _run, record, model, revoked?, token_lost?) do
    assert is_nil(record.token) == token_lost?
    row = row!("runs", id: record.run_id)
    assert row.generation == model["generation"]

    # The model predates lease renewal, so accepted progress leaves its expiry behind.
    if !model["progressed"] do
      assert DateTime.compare(
               row!("leases", run_id: record.run_id).expires_at,
               DateTime.shift(ctx.base, minute: model["leaseExpiresAt"])
             ) == :eq
    end

    case model do
      %{"phase" => %{"Active" => _}, "terminalTransitionId" => ""} ->
        # The model predates forfeiture: revocation now ends the Run.
        if revoked? do
          assert {row.state, row.terminal_transition_id} == {"forfeited", "forfeit-" <> record.run_id}
        else
          assert is_nil(row.terminal_transition_id)
          assert row.advisory_progress_seq == if(model["progressed"], do: 1, else: 0)
        end

      %{"phase" => %{"Settled" => _}, "terminalTransitionId" => terminal} ->
        assert row.terminal_transition_id == @terminals[terminal]
        assert row.state == @terminal_states[model["terminalBodyDigest"]]
    end
  end
end
