defmodule SymmetryControl.Portal.InboxTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Portal.Inbox
  alias SymmetryControl.Portal.Workspace
  alias SymmetryControl.Workrooms.Approvals

  defp inbox(credential) do
    {:ok, inbox} = Inbox.list_inbox(credential)
    inbox
  end

  defp kinds(inbox, room_id), do: for(item <- inbox["items"], item["workroom_id"] == room_id, do: item["kind"])

  defp stage_relay(world, expires_in) do
    insert!("worktree_relay_transfers", %{
      task_id: world.task_id,
      workroom_id: world.room_id,
      source_instance_id: world.instance.id,
      source_worktree_id: world.worktree.id,
      target_instance_id: world.instance.id,
      candidate_oid: Fixtures.oid(),
      file_manifest_sha256: Fixtures.sha256("manifest"),
      expires_at: DateTime.shift(DateTime.utc_now(), second: expires_in)
    })
  end

  test "lists every attention item of the team with counts and omits expired relays" do
    world = World.new()
    run = World.run!(world)
    turn = World.start_turn!(world, run)

    {:ok, %{approval_id: approval_id}} =
      Approvals.request(world.room_id, run.run_id, run.credential, %{
        claim_id: run.claim_id,
        turn_id: turn.turn_id,
        payload: %{"tool_name" => "bash"}
      })

    steer = World.request!(world, agent: "claude_code")
    update!("execution_requests", [id: steer], disposition: "steer_unknown")
    World.request!(world, agent: "omp")

    insert!("held_drafts", %{
      workroom_id: world.room_id,
      run_id: run.run_id,
      turn_id: "held",
      source_room_seq: 1,
      event_seq: 2,
      state: "held_for_human"
    })

    stage_relay(world, 3_600)
    stage_relay(world, -3_600)

    Repo.insert!(%MemoryNote{
      id: Ecto.UUID.generate(),
      project_id: world.project_id,
      slug: "conflict",
      category: "architecture_decision",
      state: "proposed_conflict"
    })

    inbox = inbox(world.session)

    assert Enum.sort(kinds(inbox, world.room_id)) ==
             ~w(held_for_human incoming_relay pending_approval steer_unknown waiting_for_human_runner)

    assert [%{"approval_id" => ^approval_id, "can_act" => true} = approval] =
             Enum.filter(inbox["items"], &(&1["kind"] == "pending_approval"))

    assert approval["turn_id"] == turn.turn_id
    assert Enum.any?(inbox["items"], &(&1["kind"] == "proposed_conflict"))

    assert inbox["counts"] == %{
             "approvals" => 1,
             "attention" => 3,
             "relays" => 1,
             "conflicts" => 1,
             "threads" => 0,
             "total" => 6
           }
  end

  test "a relay invite reaches only its target and never transfers the driver" do
    world = World.new()
    teammate = Fixtures.sign_in()
    bystander = Fixtures.sign_in()
    stage_relay(world, 3_600)

    assert {:ok, receipt} =
             Workspace.relay_invite(world.session, world.room_id, %{
               "target_user_id" => teammate.user_id,
               "client_command_id" => "invite-1"
             })

    assert receipt["driver_transferred"] == false
    assert row!("tasks", id: world.task_id).driver_user_id == world.user.id

    assert kinds(inbox(teammate), world.room_id) == ["human_relay_invite"]
    refute "human_relay_invite" in kinds(inbox(bystander), world.room_id)
    refute "incoming_relay" in kinds(inbox(bystander), world.room_id)
  end
end
