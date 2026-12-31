defmodule SymmetryControl.Worktrees.OccupancyTest do
  @moduledoc "Who may take and hold the Writer Lock, and the releases settled inside a caller's transaction."
  use SymmetryControl.DataCase

  alias SymmetryControl.Worktrees
  alias SymmetryControl.Worktrees.Occupancy

  setup do
    %{world: World.new()}
  end

  # A second Task, in its own room, bound to the same physical worktree.
  defp sibling(world) do
    other = World.new(user: world.user, instance: world.instance, project_id: world.project_id, bind: false)
    World.bind!(%{other | worktree: world.worktree})
  end

  defp claim_key(world), do: [instance_id: world.instance.id, worktree_id: world.worktree.id]

  defp reservation!(world, attrs \\ %{}) do
    insert!(
      "worktree_relay_transfers",
      Map.merge(
        %{
          task_id: world.task_id,
          workroom_id: world.room_id,
          source_instance_id: world.instance.id,
          source_worktree_id: world.worktree.id,
          target_instance_id: world.instance.id,
          candidate_oid: Fixtures.oid(),
          file_manifest_sha256: Fixtures.sha256("manifest"),
          state: "reserved",
          expires_at: DateTime.utc_now()
        },
        attrs
      )
    )
  end

  defp release_in_transaction(cause), do: Repo.transaction(fn -> Occupancy.release!(cause) end)

  describe "one writer per worktree" do
    test "admission binds the claim_id; a competing writer is refused while readers and dirty trees are not",
         %{world: world} do
      {:ok, _} =
        Worktrees.heartbeat(
          %{
            "instance_id" => world.instance.id,
            "worktrees" => [%{"local_worktree_id" => world.worktree.local_id, "read_only" => %{"dirty" => true}}]
          },
          world.instance.credential
        )

      run = World.run!(world)
      claim = World.claim(world)
      assert claim.owner_run_id == run.run_id
      assert claim.owner_fence == %{"claim_id" => run.claim_id}

      other = sibling(world)
      request = World.request!(other)
      assert World.admit(other, request_id: request) == {:error, :worktree_claimed}
      assert row!("execution_requests", id: request).state == "pending"

      World.run!(other, access: :readonly)
      assert World.claim(world) == claim
    end

    test "a switch fence, stop fence, owner or relay reservation each refuse a writer", %{world: world} do
      holder = World.run!(world)
      other = sibling(world)
      request = World.request!(other)
      free = %{owner_run_id: nil, owner_fence: nil, active_switch_id: nil, fenced_until_stop_of_run_id: nil}
      switch = Ecto.UUID.generate()

      cases = [
        {%{free | owner_run_id: holder.run_id}, :worktree_claimed},
        {%{free | fenced_until_stop_of_run_id: holder.run_id}, :worktree_claimed},
        {%{free | active_switch_id: switch}, :switch_in_progress},
        {%{free | active_switch_id: switch, owner_run_id: holder.run_id}, :switch_in_progress}
      ]

      for {state, reason} <- cases do
        update!("worktree_claims", claim_key(world), state)
        assert World.admit(other, request_id: request) == {:error, reason}, inspect(state)
      end

      update!("worktree_claims", claim_key(world), free)
      transfer = reservation!(world)

      for state <- ["reserved", "rolling_back"] do
        update!("worktree_relay_transfers", [id: transfer], state: state)
        assert World.admit(other, request_id: request) == {:error, :worktree_claimed}
      end

      # The destination side is fenced as well; an excluded or settled transfer is not.
      elsewhere = Fixtures.worktree(world.instance)

      update!("worktree_relay_transfers", [id: transfer],
        source_worktree_id: elsewhere.id,
        verified_target_worktree_id: world.worktree.id
      )

      assert Occupancy.reserved?(world.instance.id, world.worktree.id)
      refute Occupancy.reserved?(world.instance.id, world.worktree.id, transfer)
      update!("worktree_relay_transfers", [id: transfer], state: "aborted")

      assert {:ok, _} = World.admit(other, request_id: request)
    end

    test "a claim write against a stale lock_version loses", %{world: world} do
      stale = fn write ->
        Repo.transaction(fn ->
          claim = Occupancy.lock_free!(world.instance.id, world.worktree.id)
          update!("worktree_claims", claim_key(world), lock_version: claim.lock_version + 1)
          write.(claim)
        end)
      end

      id = Ecto.UUID.generate()

      assert stale.(&Occupancy.fence_for_switch!(&1, id, id)) == {:error, :ownership_lost}
      assert stale.(&Occupancy.bind!(&1, id, id)) == {:error, :worktree_claimed}
    end

    test "holds?/3 needs the Run, as owner or stop fence, under its claim_id", %{world: world} do
      run = World.run!(world)
      owned = World.claim(world)
      fenced = %{owned | owner_run_id: nil, fenced_until_stop_of_run_id: run.run_id}
      other = Ecto.UUID.generate()

      for claim <- [owned, fenced] do
        assert Occupancy.holds?(claim, run.run_id, run.claim_id)
        refute Occupancy.holds?(claim, run.run_id, other)
        refute Occupancy.holds?(claim, other, run.claim_id)
      end

      refute Occupancy.holds?(%{owned | owner_run_id: other}, run.run_id, run.claim_id)
    end

    test "lease expiry blocks publication but keeps the Writer Lock", %{world: world} do
      run = World.run!(world)
      turn = World.start_turn!(world, run)
      claim = World.claim(world)

      World.travel!(run, :past_grace)

      assert World.publish(world, run, turn.turn_id, "too late") == {:error, :lease_expired}
      assert World.claim(world) == claim
      other = sibling(world)
      assert World.admit(other, request_id: World.request!(other)) == {:error, :worktree_claimed}
    end
  end

  describe "switch causes" do
    setup %{world: world} do
      run = World.run!(world)
      switch_id = Ecto.UUID.generate()

      {:ok, :ok} =
        Repo.transaction(fn ->
          claim = Occupancy.lock!(world.instance.id, world.worktree.id)
          Occupancy.fence_for_switch!(claim, switch_id, run.run_id)
        end)

      %{run: run, switch_id: switch_id}
    end

    test "switch stop records the proof and keeps the fence until completion clears every field",
         %{world: world, run: run, switch_id: switch_id} do
      fenced = World.claim(world)

      stop = %{
        claim: fenced,
        switch_id: switch_id,
        run_id: run.run_id,
        from_fence: fenced.owner_fence,
        proof: World.stop_proof(run)
      }

      assert release_in_transaction({:switch_complete, %{claim: fenced, switch_id: switch_id}}) ==
               {:error, :replacement_owner_present}

      assert {:ok, :ok} = release_in_transaction({:switch_stop, stop})

      stopped = World.claim(world)
      assert stopped.active_switch_id == switch_id
      assert stopped.owner_run_id == nil
      assert Occupancy.stop_facts(run.run_id).wait_stopped?

      assert release_in_transaction({:switch_complete, %{claim: nil, switch_id: switch_id}}) ==
               {:error, :worktree_claim_not_found}

      assert release_in_transaction({:switch_complete, %{claim: stopped, switch_id: Ecto.UUID.generate()}}) ==
               {:error, :switch_fence_lost}

      assert {:ok, :ok} = release_in_transaction({:switch_complete, %{claim: stopped, switch_id: switch_id}})

      assert %{owner_run_id: nil, owner_fence: nil, active_switch_id: nil, fenced_until_stop_of_run_id: nil} =
               World.claim(world)
    end
  end

  describe "administrative stop" do
    defp admin_stop(world, run, switch_ids \\ []) do
      {:ok, result} =
        release_in_transaction(
          {:admin_stop,
           %{
             instance_id: world.instance.id,
             revoke_epoch: 1,
             run: row!("runs", id: run.run_id),
             switch_ids: switch_ids,
             recorded_at: DateTime.utc_now()
           }}
        )

      result
    end

    defp recorded_worktree(run), do: row!("run_admin_stops", run_id: run.run_id).worktree_id

    test "clears only the fields naming the Run or its switches, once", %{world: world} do
      writer = World.run!(world)
      switch_id = Ecto.UUID.generate()

      update!("worktree_claims", claim_key(world),
        fenced_until_stop_of_run_id: writer.run_id,
        active_switch_id: switch_id
      )

      reader = World.run!(world, access: :readonly)
      claim = World.claim(world)
      assert admin_stop(world, reader) == %{rooms: [], recorded: 0}
      assert World.claim(world) == claim

      assert %{recorded: 1, rooms: [room]} = admin_stop(world, writer, [switch_id])
      assert room == world.room_id
      assert recorded_worktree(writer) == world.worktree.id

      cleared = World.claim(world)
      assert %{owner_run_id: nil, owner_fence: nil, active_switch_id: nil, fenced_until_stop_of_run_id: nil} = cleared

      assert admin_stop(world, writer, [switch_id]) == %{rooms: [], recorded: 0}
      assert World.claim(world) == cleared
      assert count("run_admin_stops") == 1
    end

    test "an unclaimed writer is recorded on its Task binding, else on no worktree", %{world: world} do
      bound = World.run!(world)
      update!("worktree_claims", claim_key(world), owner_run_id: nil, owner_fence: nil)
      assert admin_stop(world, bound).recorded == 1
      assert recorded_worktree(bound) == world.worktree.id

      unbound = World.run!(world)
      update!("worktree_claims", claim_key(world), owner_run_id: nil, owner_fence: nil)
      update!("tasks", [id: world.task_id], host_instance_id: nil, worktree_id: nil)
      assert admin_stop(world, unbound).recorded == 1
      assert recorded_worktree(unbound) == nil
    end

    test "never overlays a Stop Proof", %{world: world} do
      run = World.run!(world)
      {:ok, _} = World.release(world, run)

      assert admin_stop(world, run).recorded == 0
      assert count("run_admin_stops") == 0
    end
  end
end
