defmodule SymmetryControl.Workrooms.PostingTest do
  @moduledoc "Human posts: idempotency, initial targets and the single steer-or-wake disposition."
  use SymmetryControl.DataCase

  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Threads

  defp requests(world, seq), do: rows("execution_requests", workroom_id: world.room_id, cause_event_seq: seq)

  test "replaying a client_msg_id returns the same message without new work; a changed request conflicts" do
    world = World.new()
    attrs = %{body: "please look", client_msg_id: "m1"}
    assert {:ok, %{replayed: false} = first} = Messages.post_message(world.room_id, world.session, attrs)
    events = count("room_events", workroom_id: world.room_id)

    assert {:ok, replay} = Messages.post_message(world.room_id, world.session, attrs)
    assert %{replayed: true, event: nil} = replay
    assert {replay.seq, replay.event_id} == {first.seq, first.event_id}

    for change <- [%{body: "changed"}, %{readonly_targets: ["codex"]}] do
      assert {:error, :idempotency_conflict} =
               Messages.post_message(world.room_id, world.session, Map.merge(attrs, change))
    end

    assert count("room_events", workroom_id: world.room_id) == events
    assert [_] = requests(world, first.seq)
  end

  test "each post targets mentions, else the default profile, with the profile's access mode" do
    world = World.new()
    update!("workrooms", [id: world.room_id], max_agent_hops: 0, agent_hops_remaining: 0)
    %{seq: root} = World.post!(world, "[discuss] thread root")
    {:ok, _} = Threads.open_thread(world.room_id, world.session, %{root_event_seq: root})
    thread = row!("threads", workroom_id: world.room_id).id

    cases = [
      {"plain text goes to the default profile", "hello", %{}, %{"codex" => "writer"}},
      {"mentions replace the default", "@claude_code hi", %{}, %{"claude_code" => "writer"}},
      {"[discuss] targets nobody", "[discuss] thoughts?", %{}, %{}},
      {"unmentioned thread post targets nobody", "reply", %{thread_id: thread}, %{}},
      {"thread post targets its mentions", "@codex reply", %{thread_id: thread}, %{"codex" => "writer"}},
      {"known reviewer profiles are readonly", "@reviewer check", %{}, %{"reviewer" => "readonly"}},
      {"caller marks a target readonly", "@codex read", %{readonly_targets: ["codex"]}, %{"codex" => "readonly"}}
    ]

    for {name, body, attrs, expected} <- cases do
      receipt = World.post!(world, body, attrs)

      assert Map.new(requests(world, receipt.seq), &{&1.target_agent_profile, &1.access_mode}) == expected, name
      assert receipt.dispositions == Map.new(expected, fn {target, _} -> {target, "wake"} end), name
    end

    # Initial targets are never charged against the agent hop budget.
    assert row!("workrooms", id: world.room_id).agent_hops_remaining == 0
  end

  test "each target gets exactly one disposition: steer into a native writer turn, otherwise wake" do
    # {active Run of codex, posts as {body, readonly targets, expected dispositions}}
    scenarios = [
      {nil, [{"@codex go", [], %{"codex" => "wake"}}]},
      {{:writer, "native_mid_turn"},
       [
         {"@codex go", [], %{"codex" => "steer"}},
         {"@claude_code go", [], %{"claude_code" => "wake"}},
         {"@codex @claude_code go", [], %{"codex" => "steer", "claude_code" => "wake"}},
         {"@codex read only", ["codex"], %{"codex" => "wake"}}
       ]},
      {{:writer, "next_turn"}, [{"@codex go", [], %{"codex" => "wake"}}]},
      {{:readonly, "native_mid_turn"}, [{"@codex go", [], %{"codex" => "wake"}}]}
    ]

    for {active, posts} <- scenarios do
      world = World.new()

      run =
        with {access, mode} <- active do
          run = World.run!(world, access: access)
          World.start_turn!(world, run, turn_id: "t1", steer_mode: mode)
          run
        end

      for {body, readonly, expected} <- posts do
        label = inspect({active, body})
        receipt = World.post!(world, body, %{readonly_targets: readonly})
        trackers = requests(world, receipt.seq)

        assert receipt.dispositions == expected, label
        assert Enum.sort(Enum.map(trackers, &{&1.target_agent_profile, &1.disposition})) == Enum.sort(expected), label
        assert Enum.all?(trackers, &(&1.state == "pending")), label

        steers = if run, do: rows("run_commands", run_id: run.run_id, covered_room_seq: receipt.seq), else: []

        if expected["codex"] == "steer" do
          assert [%{kind: "steer", state: "pending", target_turn_id: "t1"}] = steers, label
        else
          assert steers == [], label
        end
      end
    end
  end
end
