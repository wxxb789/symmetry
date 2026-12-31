defmodule SymmetryControl.Worktrees.OccupancyReleaseTest do
  @moduledoc "Release on a daemon's OS Stop Proof (`release({:wait_stopped, ..})`)."
  use SymmetryControl.DataCase

  alias SymmetryControl.Worktrees.Occupancy

  setup do
    world = World.new()
    %{world: world, run: World.run!(world)}
  end

  defp release(world, proof, overrides \\ %{}) do
    cause =
      Map.merge(%{credential: world.instance.credential, worktree_id: world.worktree.id, stop_proof: proof}, overrides)

    Occupancy.release({:wait_stopped, cause})
  end

  defp claim_key(world), do: [instance_id: world.instance.id, worktree_id: world.worktree.id]

  test "a valid proof records one stop fact and clears ownership without touching the Run", %{world: world, run: run} do
    before_claim = World.claim(world)
    before_run = row!("runs", id: run.run_id)

    assert {:ok, receipt} = release(world, World.stop_proof(run))

    assert receipt == %{released: true, replayed: false, run_id: run.run_id, lock_version: before_claim.lock_version + 1}

    assert World.claim(world) == %{
             before_claim
             | owner_run_id: nil,
               owner_fence: nil,
               lock_version: before_claim.lock_version + 1
           }

    assert [%{run_id: run_id}] = rows("run_stops")
    assert run_id == run.run_id
    assert row!("runs", id: run.run_id) == before_run
  end

  test "refusals change nothing", %{world: world, run: run} do
    proof = World.stop_proof(run)
    claim = row!("worktree_claims", claim_key(world))
    reader = World.run!(world, access: :readonly)
    elsewhere = Fixtures.worktree(world.instance)

    proofs = [
      {%{proof | "wait_stopped" => false}, %{}, :unproven_stop},
      {%{proof | "run_id" => Ecto.UUID.generate()}, %{}, :stop_proof_mismatch},
      {%{proof | "claim_id" => Ecto.UUID.generate()}, %{}, :stop_proof_mismatch},
      {proof, %{worktree_id: elsewhere.id}, :stop_proof_mismatch},
      {proof, %{credential: world.session}, :unauthorized}
    ]

    for {candidate, overrides, reason} <- proofs do
      assert release(world, candidate, overrides) == {:error, reason}
    end

    claim_states = [
      {%{owner_run_id: nil, owner_fence: nil}, :worktree_claim_not_found},
      {%{owner_run_id: reader.run_id}, :worktree_claim_not_owned},
      {%{active_switch_id: Ecto.UUID.generate()}, :switch_in_progress},
      {%{owner_fence: %{"claim_id" => Ecto.UUID.generate()}}, :ownership_lost}
    ]

    for {state, reason} <- claim_states do
      update!("worktree_claims", claim_key(world), state)
      mutated = World.claim(world)

      assert release(world, proof) == {:error, reason}, inspect(state)
      assert World.claim(world) == mutated

      update!("worktree_claims", claim_key(world), Map.drop(claim, [:instance_id, :worktree_id]))
    end

    Repo.delete_all("worktree_claims")
    assert release(world, proof) == {:error, :worktree_claim_not_found}
    assert count("run_stops") == 0
  end

  test "replay returns the original ACK and never touches a successor", %{world: world, run: run} do
    proof = World.stop_proof(run)
    {:ok, first} = release(world, proof)
    {:ok, _} = World.settle(run)
    facts = rows("run_stops")
    ended = row!("runs", id: run.run_id)

    successor = World.run!(world)
    claim = World.claim(world)
    assert claim.owner_run_id == successor.run_id

    assert release(world, proof) == {:ok, %{first | replayed: true}}
    assert release(world, World.stop_proof(run, "systemd_scope")) == {:error, :idempotency_conflict}
    assert World.claim(world) == claim
    assert rows("run_stops") == facts

    # Later stops and ends of other Runs leave the earlier evidence byte-identical.
    {:ok, _} = World.settle(successor)
    {:ok, _} = World.release(world, successor)
    assert row!("runs", id: run.run_id) == ended
    assert row!("run_stops", run_id: run.run_id) == hd(facts)
    assert release(world, proof) == {:ok, %{first | replayed: true}}
  end

  test "a proof accepted by an Agent Switch replays after the switch completes", %{world: world, run: run} do
    switch_id = Ecto.UUID.generate()
    proof = World.stop_proof(run)

    {:ok, :ok} =
      Repo.transaction(fn ->
        claim = Occupancy.lock!(world.instance.id, world.worktree.id)
        Occupancy.fence_for_switch!(claim, switch_id, run.run_id)
        fenced = Occupancy.lock!(world.instance.id, world.worktree.id)

        Occupancy.release!(
          {:switch_stop,
           %{claim: fenced, switch_id: switch_id, run_id: run.run_id, from_fence: fenced.owner_fence, proof: proof}}
        )

        stopped = Occupancy.lock!(world.instance.id, world.worktree.id)
        Occupancy.release!({:switch_complete, %{claim: stopped, switch_id: switch_id}})
      end)

    accepted = row!("run_stops", run_id: run.run_id).release_lock_version
    completed = World.claim(world)

    assert {:ok, %{replayed: true, lock_version: ^accepted}} = release(world, proof)
    assert World.claim(world) == completed
  end
end
