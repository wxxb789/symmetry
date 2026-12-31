defmodule SymmetryControl.Concurrency.RunRaceTest do
  @moduledoc "Competing Run transitions released from one barrier: one consistent winner."

  use SymmetryControl.ConcurrencyCase

  alias SymmetryControl.Runs

  setup do
    world = World.new()
    %{world: world, run: World.run!(world)}
  end

  # The process clock is per task, so each racer judges the lease at its own boundary.
  # The instant is read before the race: a renewal must not move the rival's clock.
  defp at(run, boundary, fun) do
    instant = World.travel!(run, boundary)

    fn ->
      World.freeze!(instant)
      fun.()
    end
  end

  defp terminal(run, body_extra \\ %{}) do
    body = Map.merge(World.terminal_body(run, "t-1", "succeeded"), body_extra)

    case Runs.settle_terminal(run.run_id, "t-1", body, run.credential) do
      {:ok, {status, _}} -> status
      {:error, reason} -> reason
    end
  end

  defp renew(run), do: Runs.record_progress(run.run_id, %{claim_id: run.claim_id}, run.credential)
  defp run_row(run), do: row!("runs", id: run.run_id)
  defp request_state(run), do: row!("execution_requests", id: run.request_id).state

  test "identical terminals are accepted and replayed, differing ones conflict", %{world: world, run: run} do
    assert Enum.sort(concurrently([fn -> terminal(run) end, fn -> terminal(run) end])) == [:accepted, :replayed]

    other = World.run!(world, access: :readonly, agent: "claude_code")

    assert Enum.sort(concurrently([fn -> terminal(other) end, fn -> terminal(other, %{"x" => 1}) end])) ==
             [:accepted, :idempotency_conflict]
  end

  test "renew and expiry give exactly one consistent outcome", %{run: run} do
    results =
      concurrently([at(run, :expiry, fn -> renew(run) end), at(run, :past_grace, fn -> Runs.expire_run(run.run_id) end)])

    case results do
      [{:ok, _}, {:ok, :not_expired}] -> assert is_nil(run_row(run).terminal_transition_id)
      [{:error, :terminal_already_settled}, {:ok, :expired}] -> assert run_row(run).state == "failed"
    end
  end

  test "a terminal within grace and expiry give exactly one terminal and projection", %{run: run} do
    results =
      concurrently([
        at(run, :grace_end, fn -> terminal(run) end),
        at(run, :past_grace, fn -> Runs.expire_run(run.run_id) end)
      ])

    case results do
      [:accepted, {:ok, :already_settled}] ->
        assert {run_row(run).state, request_state(run)} == {"succeeded", "done"}

      [:terminal_already_settled, {:ok, :expired}] ->
        assert {run_row(run).state, request_state(run)} == {"failed", "held_for_human"}
    end
  end

  # Whoever wins, forfeiture ends with one terminal, one stop of either kind, one ledger.
  for rival <- [:expiry, :terminal, :revocation, :release] do
    test "forfeiture racing #{rival} settles the writer once", %{world: world, run: run} do
      rival = rival_fun(unquote(rival), world, run)
      [:ok, _] = concurrently([fn -> World.revoke(world) end, rival])

      assert run_row(run).terminal_transition_id
      assert request_state(run) in ["held_for_human", "done"]
      assert count("run_stops", run_id: run.run_id) + count("run_admin_stops", run_id: run.run_id) == 1
      assert is_nil(World.claim(world).owner_run_id)

      assert [ledger] = rows("instance_forfeits", instance_id: world.instance.id)
      assert ledger.forfeited_runs + ledger.preserved_terminals == 1
      assert ledger.administrative_stops == count("run_admin_stops", run_id: run.run_id)
    end
  end

  defp rival_fun(:expiry, _world, run), do: at(run, :past_grace, fn -> Runs.expire_run(run.run_id) end)
  defp rival_fun(:terminal, _world, run), do: fn -> terminal(run) end
  defp rival_fun(:revocation, world, _run), do: fn -> World.revoke(world) end
  defp rival_fun(:release, world, run), do: fn -> World.release(world, run) end

  test "concurrent writer admissions leave exactly one owner", %{world: world, run: run} do
    {:ok, _} = World.release(world, run)
    requests = [World.request!(world), World.request!(world, agent: "claude_code")]

    results = concurrently(Enum.map(requests, fn id -> fn -> World.admit(world, %{request_id: id}) end end))

    assert [{:ok, admitted}] = Enum.filter(results, &match?({:ok, _}, &1))
    assert [{:error, :worktree_claimed}] = Enum.filter(results, &match?({:error, _}, &1))
    assert World.claim(world).owner_run_id == admitted["run_id"]
  end
end
