defmodule SymmetryControl.Workrooms.MessagesTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms

  setup do
    user = user()
    project = project()
    {instance_record, _token} = instance(user)

    %{
      user: user,
      user2: user(),
      project: project,
      instance: instance_record,
      credential: user_credential(user)
    }
  end

  test "human post is idempotent, starts an epoch, and wakes the default target", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 2})
    credential = ctx.credential

    attrs = %{body: "Please investigate", client_msg_id: "client-1"}

    assert {:ok, first} = Workrooms.post_message(room, credential, attrs)
    refute first.replayed
    assert first.dispositions == %{"codex" => "wake"}
    assert first.epoch_id == 1

    assert {:ok, replay} = Workrooms.post_message(room, credential, attrs)
    assert replay.replayed
    assert replay.seq == first.seq
    assert replay.event_id == first.event_id

    assert Repo.one(from(w in "workrooms", where: w.id == type(^room, :binary_id), select: w.room_seq)) == 1
    assert Repo.one(from(w in "workrooms", where: w.id == type(^room, :binary_id), select: w.agent_hops_remaining)) == 2

    assert [_request] =
             Repo.all(
               from(e in "execution_requests",
                 where: e.workroom_id == type(^room, :binary_id) and e.disposition == "wake",
                 select: map(e, [:id, :disposition, :target_agent_profile, :access_mode, :state])
               )
             )
  end

  test "max_agent_hops zero still wakes exactly one initial target in a main room", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 0})

    assert {:ok, receipt} =
             Workrooms.post_message(room, ctx.credential, %{body: "Do it", client_msg_id: "zero-hops"})

    assert receipt.dispositions == %{"codex" => "wake"}
    assert Repo.one(from(w in "workrooms", where: w.id == type(^room, :binary_id), select: w.agent_hops_remaining)) == 0
  end

  test "unmentioned thread posts target nothing even with a default profile", ctx do
    room = workroom(ctx.project)
    {:ok, first} = Workrooms.post_message(room, ctx.credential, %{body: "Root", client_msg_id: "root"})
    {:ok, thread} = Workrooms.open_thread(room, ctx.credential, %{root_event_seq: first.seq, title: "Sidebar"})

    assert {:ok, receipt} =
             Workrooms.post_message(room, ctx.credential, %{
               body: "Follower only",
               client_msg_id: "thread-1",
               thread_id: thread["thread_id"]
             })

    assert receipt.dispositions == %{}
    assert Repo.aggregate(from(e in "execution_requests", where: e.workroom_id == type(^room, :binary_id)), :count) == 1
  end

  test "explicit mention in a thread wakes the mentioned agent", ctx do
    room = workroom(ctx.project)
    {:ok, first} = Workrooms.post_message(room, ctx.credential, %{body: "Root", client_msg_id: "root"})
    {:ok, thread} = Workrooms.open_thread(room, ctx.credential, %{root_event_seq: first.seq})

    assert {:ok, receipt} =
             Workrooms.post_message(room, ctx.credential, %{
               body: "@claude take a look",
               client_msg_id: "thread-2",
               thread_id: thread["thread_id"]
             })

    assert receipt.dispositions == %{"claude" => "wake"}
  end

  test "active native steer turn gets a steer command and exactly one disposition", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 3})
    run = run(ctx.instance, ctx.user, room, %{target_agent_profile: "codex"})
    start_turn(run)

    assert {:ok, receipt} =
             Workrooms.post_message(room, ctx.credential, %{body: "@codex refine it", client_msg_id: "steer-1"})

    assert receipt.dispositions == %{"codex" => "steer"}

    assert [tracker] =
             Repo.all(
               from(e in "execution_requests",
                 where: e.workroom_id == type(^room, :binary_id) and e.cause_event_seq == ^receipt.seq,
                 select: map(e, [:id, :disposition, :target_agent_profile, :access_mode, :state, :cause_event_seq])
               )
             )

    assert tracker.disposition == "steer"

    assert [command] =
             Repo.all(
               from(c in "run_commands",
                 where: c.run_id == type(^run.run_id, :binary_id),
                 select: %{kind: c.kind, covered_room_seq: c.covered_room_seq, state: c.state}
               )
             )

    assert command.kind == "steer"
    assert command.covered_room_seq == receipt.seq
    assert command.state == "pending"

    refute Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^room, :binary_id) and e.cause_event_seq == ^receipt.seq and
                   e.disposition == "wake"
             )
           )
  end

  test "publishing an agent reply enforces contiguity, debits hops, and appends one exhaustion notice", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 1})
    run = run(ctx.instance, ctx.user, room, %{target_agent_profile: "codex"})
    start_turn(run)

    assert {:ok, receipt} =
             Workrooms.publish_reply(room, run.run_id, run_credential(run), %{
               turn_id: "turn-1",
               body: "@claude and @pi pick this up",
               observed_room_seq: 0
             })

    assert receipt.event["seq"] == 1
    assert receipt.agent_hops_remaining == 0

    assert [_wake] =
             Repo.all(
               from(e in "execution_requests",
                 where:
                   e.workroom_id == type(^room, :binary_id) and e.cause_event_seq == 1 and
                     e.target_agent_profile == "claude",
                 select: map(e, [:id, :disposition, :target_agent_profile, :state])
               )
             )

    assert receipt.notice["kind"] == "system_notice"
    assert receipt.notice["payload"]["skipped_targets"] == ["pi"]

    stale =
      Workrooms.publish_reply(room, run.run_id, run_credential(run), %{
        turn_id: "turn-2",
        body: "late",
        observed_room_seq: 0
      })

    assert stale == {:error, {:stale_room_seq, 2}}
  end

  test "stale reply becomes a sequenced held draft with a bounded readonly reconcile while retaining the claim", ctx do
    room = workroom(ctx.project)
    task = task(ctx.project, ctx.user)
    worktree = worktree(ctx.instance)
    run = run(ctx.instance, ctx.user, room, %{target_agent_profile: "codex", task_id: task})
    start_turn(run)
    claim(ctx.instance, worktree, run)

    {:ok, _message} = Workrooms.post_message(room, ctx.credential, %{body: "new request", client_msg_id: "h1"})

    assert {:ok, receipt} =
             Workrooms.hold_stale_reply(room, run.run_id, run_credential(run), %{
               turn_id: "turn-held",
               body: "I computed against the old room"
             })

    assert receipt.state == "reconciling"
    assert receipt.event["kind"] == "held_draft"

    assert Repo.one(
             from(h in "held_drafts",
               where: h.run_id == type(^run.run_id, :binary_id),
               select: h.reconcile_attempt
             )
           ) == 1

    assert Repo.one(
             from(e in "execution_requests",
               where: e.id == type(^receipt.reconcile_request_id, :binary_id),
               select: e.access_mode
             )
           ) == "readonly"

    claim_row = Workrooms.fetch_claim(ctx.instance.id, worktree)
    assert claim_row.owner_run_id == run.run_id

    assert {:ok, replay} =
             Workrooms.hold_stale_reply(room, run.run_id, run_credential(run), %{
               turn_id: "turn-held",
               body: "I computed against the old room"
             })

    assert replay.replayed
    assert replay.seq == receipt.seq
  end

  test "held-draft reconciliation stops at the second attempt and then holds for a human", ctx do
    room = workroom(ctx.project)
    task = task(ctx.project, ctx.user)
    worktree = worktree(ctx.instance)
    run = run(ctx.instance, ctx.user, room, %{target_agent_profile: "codex", task_id: task})
    claim(ctx.instance, worktree, run)

    states =
      Enum.map(1..3, fn attempt ->
        start_turn(run, %{turn_id: "turn-cap-#{attempt}"})

        {:ok, message} =
          Workrooms.post_message(room, ctx.credential, %{body: "new #{attempt}", client_msg_id: "cap-#{attempt}"})

        assert {:ok, receipt} =
                 Workrooms.hold_stale_reply(room, run.run_id, run_credential(run), %{
                   turn_id: "turn-cap-#{attempt}",
                   body: "draft #{attempt}"
                 })

        assert receipt.seq > message.seq
        receipt.state
      end)

    assert states == ["reconciling", "reconciling", "held_for_human"]

    assert Repo.aggregate(
             from(e in "execution_requests",
               where: e.root_request_id == type(^run.request_id, :binary_id) and e.kind == "reconcile_draft"
             ),
             :count
           ) == 2
  end

  test "event pagination supports after, before, and tail windows", ctx do
    room = workroom(ctx.project)
    credential = ctx.credential

    for index <- 1..5 do
      {:ok, _} = Workrooms.post_message(room, credential, %{body: "message #{index}", client_msg_id: "page-#{index}"})
    end

    {:ok, after_page} = Workrooms.events(room, credential, after_seq: 1, to_seq: 4, limit: 2)
    assert Enum.map(after_page["events"], & &1["seq"]) == [2, 3]

    {:ok, before_page} = Workrooms.events(room, credential, before_seq: 4, limit: 2)
    assert Enum.map(before_page["events"], & &1["seq"]) == [2, 3]

    {:ok, tail_page} = Workrooms.events(room, credential, limit: 2)
    assert Enum.map(tail_page["events"], & &1["seq"]) == [4, 5]
    assert tail_page["cut_seq"] == 5
  end

  test "automation posts never reset human hop credits and target no agents", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 3})
    {:ok, _human} = Workrooms.post_message(room, ctx.credential, %{body: "human", client_msg_id: "h"})

    assert {:ok, automation} =
             Workrooms.post_message(room, instance_credential(ctx.instance), %{
               body: "@codex webhook event",
               client_msg_id: "automation-1"
             })

    assert automation.dispositions == %{}
    assert automation.epoch_id == 2
    assert Repo.one(from(w in "workrooms", where: w.id == type(^room, :binary_id), select: w.epoch_kind)) == "automation"
    assert Repo.one(from(w in "workrooms", where: w.id == type(^room, :binary_id), select: w.agent_hops_remaining)) == 0
  end
end
