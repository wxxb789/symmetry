defmodule SymmetryControl.Workrooms.EpochBudgetTest do
  @moduledoc "Epochs and the agent hop budget that terminates agent-to-agent chains."
  use SymmetryControl.DataCase

  alias SymmetryControl.Workrooms.Messages

  # A readonly agent with an open turn: it can reply without needing the Writer Lock.
  defp replying(world, agent) do
    run = World.run!(world, access: :readonly, agent: agent)
    %{run: run, turn: World.start_turn!(world, run).turn_id}
  end

  defp reply(world, %{run: run, turn: turn}, body) do
    # The reply must have observed the whole room to publish.
    update!("runs", [id: run.run_id], observed_room_seq: room(world).room_seq)
    {:ok, receipt} = World.publish(world, run, turn, body)
    receipt
  end

  defp room(world), do: row!("workrooms", id: world.room_id)
  defp requests(world), do: count("execution_requests", workroom_id: world.room_id)

  test "a human post opens an epoch with full credit, automation one with none" do
    world = World.new()
    update!("workrooms", [id: world.room_id], agent_hops_remaining: 1)

    World.post!(world, "@codex go")
    assert %{epoch_id: 1, epoch_kind: "human", agent_hops_remaining: 3} = room(world)

    {:ok, system} = Messages.post_system_message(world.room_id, %{body: "@codex nightly", client_msg_id: "auto-1"})
    assert system.dispositions == %{}
    assert %{epoch_id: 2, epoch_kind: "automation", agent_hops_remaining: 0} = room(world)
    assert requests(world) == 1

    for credential <- [world.instance.credential, Fixtures.recall(world.instance).credential] do
      assert Messages.post_message(world.room_id, credential, %{body: "x", client_msg_id: "nh-1"}) ==
               {:error, :unauthorized_credential_class}
    end
  end

  test "a reply spends one credit per other agent mentioned and skips the rest with one notice" do
    world = World.new()
    update!("workrooms", [id: world.room_id], max_agent_hops: 2)
    agent = replying(world, "reviewer")
    before = requests(world)

    receipt = reply(world, agent, "@omp @pi @omp @claude_code @reviewer please look")

    assert Enum.map(receipt.wakeups, & &1.target) == ["claude_code", "omp"]
    assert receipt.agent_hops_remaining == 0
    assert room(world).agent_hops_remaining == 0
    assert requests(world) == before + 2
    assert %{"notice" => "agent_hop_budget_exhausted", "skipped_targets" => ["pi"]} = receipt.notice["payload"]
    assert count("room_events", workroom_id: world.room_id, kind: "system_notice") == 1
  end

  test "a reply from a superseded epoch neither spends credit nor wakes anyone" do
    world = World.new()
    agent = replying(world, "reviewer")
    World.post!(world, "[discuss] new direction")
    before = {requests(world), room(world).agent_hops_remaining}

    receipt = reply(world, agent, "@omp @pi please look")

    assert {receipt.wakeups, receipt.notice} == {[], nil}
    assert {requests(world), room(world).agent_hops_remaining} == before
  end
end
