defmodule SymmetryControl.RunFenceConformanceTest do
  use ExUnit.Case, async: false

  import Ecto.Query

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Instance
  alias SymmetryControl.Clock
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Admission

  @traces_dir Path.expand("../../specs/quint/traces", __DIR__)
  @instances %{"r1" => "inst1", "r2" => "inst2"}
  @required_errors ~w(ownership_lost lease_expired terminal_grace_expired idempotency_conflict
                      terminal_already_settled credential_revoked)
  @terminals %{"t1" => "terminal-t1", "t2" => "terminal-t2"}
  @terminal_states %{"d1" => "succeeded", "d2" => "failed"}
  @actions %{
    "admit_next_w" => "admit_next",
    "clock_w" => "advance_clock",
    "revoke_w" => "revoke_instance",
    "restart_w" => "daemon_restart",
    "progress_w" => "progress",
    "terminal_w" => "terminal"
  }

  test "replays the checked-in TLC witnesses through Control" do
    traces = @traces_dir |> Path.join("*.tlc.json") |> Path.wildcard()
    assert traces != [], "no checked-in Run Fence TLC traces"

    steps = Enum.flat_map(traces, &replay_isolated!/1)
    assert MapSet.new(for %{action: "progress", run: run} <- steps, do: run) == MapSet.new(~w(r1 r2))
    assert MapSet.subset?(MapSet.new(@required_errors), MapSet.new(steps, & &1.error))

    # The oracle checks the model clock against the lease created by Admission;
    # Runs must accept progress at equality, without an expiry cushion.
    assert Enum.any?(steps, &match?(%{action: "progress", at_expiry: true, error: ""}, &1))
  end

  def load_trace!(name) do
    @traces_dir |> Path.join(name <> ".tlc.json") |> File.read!() |> Jason.decode!()
  end

  def replay!(name, %{"counterexample" => %{"state" => [[_, initial] | [_ | _] = steps] = states, "action" => actions}}) do
    assert length(steps) == length(actions), "#{name}: TLC counterexample has missing or extra edges"
    base = Clock.now()
    user = SymmetryControl.AuthFixtures.user(%{})

    instances =
      Map.new(@instances, fn {run, _instance} ->
        {instance, token} = SymmetryControl.AuthFixtures.instance(user)

        {run,
         %Credential{kind: :instance_token, id: instance.id, instance_id: instance.id, user_id: user.id, raw_token: token}}
      end)

    ctx = %{
      base: base,
      room: SymmetryControl.GraphFixtures.workroom(SymmetryControl.GraphFixtures.project()),
      instances: instances,
      runs: %{}
    }

    try do
      assert initial["clock"] == 0
      assert_post_state!(ctx, initial)

      states
      |> Enum.zip(steps)
      |> Enum.zip(actions)
      |> Enum.reduce({ctx, []}, fn {{[previous, before], [n, state]}, [[previous, _], action, [n, _]]}, {ctx, coverage} ->
        assert @actions[action["name"]] == state["lastStep"]["stepAction"],
               "#{name} step #{n}: TLC edge and lastStep disagree"

        {ctx, step} = replay_step!(ctx, before, state, "#{name} step #{n}")
        {ctx, [step | coverage]}
      end)
      |> elem(1)
    after
      Clock.clear_test_time()
    end
  end

  def replay!(name, _document), do: flunk("#{name}: TLC counterexample has no steps")

  defp replay_isolated!(path) do
    :ok = Sandbox.checkout(Repo)

    try do
      replay!(Path.basename(path), path |> File.read!() |> Jason.decode!())
    after
      Sandbox.checkin(Repo)
    end
  end

  defp replay_step!(ctx, before, state, label) do
    step = state["lastStep"]
    action = step["stepAction"]
    run = step["runId"]
    prior_run = before["runs"][run]
    reply = Map.fetch!(state, "lastReply")

    if action == "advance_clock" do
      assert state["clock"] > before["clock"], "#{label}: clock action did not advance time"
    else
      assert state["clock"] == before["clock"], "#{label}: #{action} unexpectedly changed time"
    end

    now = instant(ctx, before["clock"])
    Clock.put_test_time(now)
    {ctx, result} = dispatch!(ctx, action, run, step, label)

    expected =
      case reply do
        %{"outcome" => "accepted", "error" => ""} -> :accepted
        %{"outcome" => "replayed", "error" => ""} -> :replayed
        %{"outcome" => "rejected", "error" => error} when error != "" -> {:error, error}
      end

    assert result == expected, "#{label} #{action}: expected #{inspect(expected)}, got #{inspect(result)}"
    assert_post_state!(ctx, state)

    at_expiry = action == "progress" and before["clock"] == prior_run["leaseExpiresAt"]

    {ctx, %{action: action, run: run, error: reply["error"], at_expiry: at_expiry}}
  end

  defp dispatch!(ctx, "admit_next", run, %{"fence" => fence}, _label) do
    request =
      Admission.insert_request!(%{
        workroom_id: ctx.room,
        kind: "chat_turn",
        disposition: "wake",
        access_mode: "readonly",
        target_agent_profile: "codex",
        cause_event_seq: System.unique_integer([:positive]),
        epoch_id: 0,
        reconcile_attempt: 0,
        state: "pending"
      })

    assert {:ok, admitted} =
             Admission.admit_next(ctx.room, Map.fetch!(ctx.instances, run), %{
               request_id: request,
               claim_id: Ecto.UUID.generate()
             })

    assert fence["runId"] == run
    assert fence["instanceId"] == Map.fetch!(@instances, run)

    record = %{
      id: admitted["run_id"],
      claim: admitted["claim_id"],
      token: admitted["run_token"],
      fence: fence,
      lease_expires_at: admitted["lease_expires_at"]
    }

    {put_in(ctx.runs[run], record), :accepted}
  end

  defp dispatch!(ctx, "revoke_instance", run, _step, _label) do
    instance = Map.fetch!(ctx.instances, run)
    {ctx, outcome(Accounts.revoke_instance(instance.id, instance.user_id))}
  end

  defp dispatch!(ctx, "daemon_restart", run, _step, _label) do
    {put_in(ctx.runs[run].token, nil), :accepted}
  end

  defp dispatch!(ctx, "progress", run, step, _label) do
    record = Map.fetch!(ctx.runs, run)
    {identity, credential} = authority!(ctx, run, record, step)
    result = Runs.record_progress(record.id, Map.put(identity, :observed_room_seq, 1), credential)

    # The 0038 Quint model predates Renew and keeps the admitted lease expiry; track
    # the real lease extension the accepted progress performs in the test harness.
    ctx =
      case result do
        {:ok, receipt} -> put_in(ctx.runs[run].lease_expires_at, receipt["lease_expires_at"])
        _error -> ctx
      end

    {ctx, outcome(result)}
  end

  defp dispatch!(ctx, "terminal", run, step, _label) do
    record = Map.fetch!(ctx.runs, run)
    {identity, credential} = authority!(ctx, run, record, step)
    transition = Map.fetch!(@terminals, step["tid"])

    body =
      Map.merge(identity, %{
        "schema_version" => "symmetry.v2.terminal_transition",
        "transition_id" => transition,
        "state" => Map.fetch!(@terminal_states, step["digest"])
      })

    {ctx, outcome(Runs.settle_terminal(record.id, transition, body, credential))}
  end

  defp dispatch!(ctx, "advance_clock", "", _step, _label), do: {ctx, :accepted}
  defp dispatch!(_ctx, action, _run, _step, label), do: flunk("#{label}: invalid action #{inspect(action)}")

  defp authority!(ctx, run, record, %{"fence" => fence, "credentialKind" => kind}) do
    assert Map.take(fence, ~w(runId instanceId claimId leaseToken)) ==
             Map.take(record.fence, ~w(runId instanceId claimId leaseToken))

    instance = Map.fetch!(ctx.instances, run)

    credential =
      case kind do
        "instance_token" ->
          instance

        "run_token" ->
          %Credential{
            kind: :run_token,
            id: record.id,
            instance_id: instance.id,
            user_id: instance.user_id,
            raw_token: record.token
          }
      end

    # Older traces encode stale authority in generation/epoch coordinates. The current
    # wire encodes a stale daemon fence as a different claim identity.
    claim_id =
      if Map.take(fence, ~w(generation runtimeEpoch)) == Map.take(record.fence, ~w(generation runtimeEpoch)),
        do: record.claim,
        else: Ecto.UUID.generate()

    {%{"claim_id" => claim_id}, credential}
  end

  defp assert_post_state!(ctx, state) do
    for {run, instance} <- ctx.instances do
      model = Map.fetch!(state["runs"], run)
      expected_revoked = Map.fetch!(@instances, run) in state["revokedInstances"]
      assert not is_nil(Repo.get!(Instance, instance.id).revoked_at) == expected_revoked

      case ctx.runs[run] do
        nil ->
          assert %{"generation" => 0, "phase" => %{"Pending" => _}} = model

        record ->
          assert is_nil(record.token) == run in state["lostRunTokens"]
          assert_run!(ctx, record.id, model, record.lease_expires_at, expected_revoked)
      end
    end
  end

  defp assert_run!(ctx, id, model, lease_expires_at, expected_revoked) do
    row =
      Repo.one!(
        from(r in "runs",
          join: l in "leases",
          on: l.run_id == r.id,
          where: r.id == type(^id, :binary_id),
          select: %{
            generation: r.generation,
            state: r.state,
            transition: r.terminal_transition_id,
            progress: r.advisory_progress_seq,
            epoch: l.runtime_epoch,
            expiry: l.expires_at
          }
        )
      )

    assert row.generation == model["generation"]
    assert row.epoch == model["runtimeEpoch"]

    expected_expiry =
      case DateTime.from_iso8601(lease_expires_at) do
        {:ok, parsed, _offset} -> parsed
        _error -> instant(ctx, model["leaseExpiresAt"])
      end

    assert DateTime.compare(row.expiry, expected_expiry) == :eq

    case model do
      %{"phase" => %{"Active" => _}, "terminalTransitionId" => ""} ->
        # 0038 model predates 0048c; an authorized revoke now forfeits its unended
        # Runs (with an administrative stop when a writer is unstopped) while
        # preserving immutable terminal replay and credential rejection.
        if expected_revoked do
          assert row.transition == "forfeit-" <> id
          assert row.state == "forfeited"
        else
          assert is_nil(row.transition)
          assert row.state in ~w(claimed running stopping)
          assert row.progress == if(model["progressed"], do: 1, else: 0)
        end

      %{"phase" => %{"Settled" => _}, "terminalTransitionId" => terminal} ->
        assert row.transition == Map.fetch!(@terminals, terminal)
        assert row.state == Map.fetch!(@terminal_states, model["terminalBodyDigest"])
    end
  end

  defp outcome(:ok), do: :accepted
  defp outcome({:ok, receipt}) when is_map(receipt), do: :accepted
  defp outcome({:ok, {status, _receipt}}), do: status
  defp outcome({:error, reason}), do: {:error, Atom.to_string(reason)}
  defp instant(ctx, minutes), do: DateTime.shift(ctx.base, minute: minutes)
end
