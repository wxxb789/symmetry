defmodule SymmetryControl.Workrooms.AdmissionBindingTest do
  @moduledoc "Admission on a Task that has no worktree binding: writers fail closed, readers are unaffected."
  use SymmetryControl.DataCase

  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Query

  setup do
    %{world: World.new(bind: false)}
  end

  test "chat and GDD stage writers are refused with binding_required before anything is minted", %{world: world} do
    chat = World.request!(world)

    stage =
      Admission.insert_request!(%{
        workroom_id: world.room_id,
        task_id: world.task_id,
        kind: "gdd_stage",
        stage: "implement",
        disposition: "stage",
        target_agent_profile: "codex",
        cause_event_seq: 1_000,
        epoch_id: 0
      })

    for request <- [chat, stage] do
      assert World.admit(world, request_id: request) == {:error, :binding_required}
      assert row!("execution_requests", id: request).state == "pending"
    end

    assert count("runs") == 0
    assert count("leases") == 0
    assert count("worktree_claims") == 0
  end

  test "read-only work runs, is visible and replies, even queued behind a blocked writer", %{world: world} do
    writer = World.request!(world)
    reader = World.request!(world, access: :readonly, agent: "claude")

    run = World.admit!(world)
    assert run.request_id == reader
    assert run.receipt["worktree_id"] == nil
    assert row!("execution_requests", id: writer).state == "pending"

    turn = World.start_turn!(world, run)

    assert {:ok, _} =
             Fence.verify_stream!(run.run_id, run.credential,
               workroom_id: world.room_id,
               turn_id: turn.turn_id,
               fence: %{claim_id: run.claim_id}
             )

    assert {:ok, _} = World.publish(world, run, turn.turn_id, "read-only answer")

    assert {:ok, %{"events" => events}} = Query.events(world.room_id, world.session, [])
    assert Enum.any?(events, &(inspect(&1) =~ "read-only answer"))
    assert {:ok, _} = Query.room_state_projection(world.room_id)
    assert count("worktree_claims") == 0
  end
end
