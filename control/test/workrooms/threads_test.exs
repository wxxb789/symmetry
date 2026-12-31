defmodule SymmetryControl.Workrooms.ThreadsTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Threads

  setup do: %{world: World.new()}

  test "followers are notified of thread replies and summaries extend the timeline", %{world: world} do
    follower = Fixtures.sign_in()
    %{seq: root} = World.post!(world, "[discuss] design question")
    {:ok, %{"thread_id" => thread_id}} = Threads.open_thread(world.room_id, world.session, %{root_event_seq: root})
    {:ok, _} = Threads.subscribe_thread(world.room_id, thread_id, follower)

    reply = World.post!(world, "an answer", %{thread_id: thread_id})

    assert reply.notified_user_ids == [follower.user_id]
    assert {:ok, [item]} = Threads.list_inbox(follower)
    assert {item["thread_id"], item["event_seq"], item["kind"]} == {thread_id, reply.seq, "thread_reply"}
    assert {:ok, []} = Threads.list_inbox(world.session)

    assert {:ok, %{event: %{"kind" => "thread_summary", "payload" => %{"body" => "decided"}}, seq: seq}} =
             Threads.summarize_thread(world.room_id, thread_id, follower, %{summary: "decided"})

    assert seq == reply.seq + 1
  end

  test "a pinned artifact appears in the room snapshot", %{world: world} do
    {:ok, _} =
      Threads.pin_artifact(world.task_id, world.session, %{artifact_key: "spec", title: "Spec", uri: "docs/spec.md"})

    {:ok, %{"snapshot" => snapshot}} = Query.join(world.room_id, world.session, 0, 0)
    assert [%{"artifact_key" => "spec", "title" => "Spec", "uri" => "docs/spec.md"}] = snapshot["artifacts"]
  end
end
