defmodule SymmetryControl.Workrooms.RoomBroadcastTest do
  @moduledoc "A change to a physical worktree reaches every room bound to it."
  use SymmetryControl.DataCase

  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.SnapshotRelay

  test "writer admission, diff report, switch initiate and completion bump and broadcast sibling rooms" do
    world = World.new()

    sibling =
      World.bind!(%{
        World.new(user: world.user, instance: world.instance, bind: false)
        | worktree: world.worktree
      })

    :ok = Notify.subscribe(sibling.room_id)

    run = observed(sibling, fn -> World.run!(world) end, &(&1["worktree_claim"]["owner_run_id"] != nil))

    observed(
      sibling,
      fn ->
        {:ok, _} =
          SnapshotRelay.report_diff_projection(world.task_id, world.instance.credential, %{
            run_id: run.run_id,
            claim_id: run.claim_id,
            local_worktree_id: world.worktree.local_id,
            head: Fixtures.oid(),
            changed_paths: 3
          })
      end,
      &(&1["diff"]["changed_paths"] == 3)
    )

    switch_id =
      observed(
        sibling,
        fn ->
          World.initiate_switch!(world, run)
        end,
        &(&1["worktree_claim"]["active_switch_id"] != nil)
      )

    {:ok, {:accepted, _}} = World.switch_stop(world, run, switch_id)

    flush()

    observed(
      sibling,
      fn ->
        aborted = %{"converted" => false, "installed" => false, "loaded" => false, "seeded_target_session_id" => nil}
        body = World.switch_completion(run, switch_id, %{"outcome" => "aborted", "fidelity" => World.fidelity(aborted)})
        {:ok, _} = World.complete_switch(world, switch_id, body)
      end,
      &(&1["worktree_claim"]["active_switch_id"] == nil)
    )
  end

  # Runs `change` and requires one state frame for the sibling that shows it, at a newer
  # committed version. Broadcasts are synchronous here, so the frame is already queued.
  defp observed(sibling, change, shows?) do
    before = row!("workrooms", id: sibling.room_id).state_version
    result = change.()
    assert_received %{event: "room:state_updated", payload: payload}
    assert payload["workroom_id"] == sibling.room_id
    assert payload["state_version"] > before
    assert shows?.(payload)
    flush()
    result
  end

  defp flush do
    receive do
      %Phoenix.Socket.Broadcast{} -> flush()
    after
      0 -> :ok
    end
  end
end
