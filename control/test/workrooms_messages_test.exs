defmodule SymmetryControl.Workrooms.MessagesTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Redaction
  alias SymmetryControl.Workrooms.Steering
  alias SymmetryControl.Workrooms.Threads
  alias SymmetryControl.Worktrees.WriterLock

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

    assert {:ok, first} = Messages.post_message(room, credential, attrs)
    refute first.replayed
    assert first.dispositions == %{"codex" => "wake"}
    assert first.epoch_id == 1

    assert {:ok, replay} = Messages.post_message(room, credential, attrs)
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
             Messages.post_message(room, ctx.credential, %{body: "Do it", client_msg_id: "zero-hops"})

    assert receipt.dispositions == %{"codex" => "wake"}
    assert Repo.one(from(w in "workrooms", where: w.id == type(^room, :binary_id), select: w.agent_hops_remaining)) == 0
  end

  test "unmentioned thread posts target nothing even with a default profile", ctx do
    room = workroom(ctx.project)
    {:ok, first} = Messages.post_message(room, ctx.credential, %{body: "Root", client_msg_id: "root"})
    {:ok, thread} = Threads.open_thread(room, ctx.credential, %{root_event_seq: first.seq, title: "Sidebar"})

    assert {:ok, receipt} =
             Messages.post_message(room, ctx.credential, %{
               body: "Follower only",
               client_msg_id: "thread-1",
               thread_id: thread["thread_id"]
             })

    assert receipt.dispositions == %{}
    assert Repo.aggregate(from(e in "execution_requests", where: e.workroom_id == type(^room, :binary_id)), :count) == 1
  end

  test "explicit mention in a thread wakes the mentioned agent", ctx do
    room = workroom(ctx.project)
    {:ok, first} = Messages.post_message(room, ctx.credential, %{body: "Root", client_msg_id: "root"})
    {:ok, thread} = Threads.open_thread(room, ctx.credential, %{root_event_seq: first.seq})

    assert {:ok, receipt} =
             Messages.post_message(room, ctx.credential, %{
               body: "@claude_code take a look",
               client_msg_id: "thread-2",
               thread_id: thread["thread_id"]
             })

    assert receipt.dispositions == %{"claude_code" => "wake"}
  end

  test "active native steer turn gets a steer command and exactly one disposition", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 3})
    run = run(ctx.instance, ctx.user, room, %{target_agent_profile: "codex"})
    start_turn(run)

    assert {:ok, receipt} =
             Messages.post_message(room, ctx.credential, %{body: "@codex refine it", client_msg_id: "steer-1"})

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
    turn = start_turn(run)

    assert {:ok, receipt} =
             Messages.publish_reply(room, run.run_id, run_credential(run), %{
               claim_id: run.claim_id,
               generation: run.generation,
               runtime_epoch: 0,
               turn_id: turn.turn_id,
               body: "@claude_code and @pi pick this up"
             })

    assert receipt.event["seq"] == 1
    assert receipt.agent_hops_remaining == 0

    assert [_wake] =
             Repo.all(
               from(e in "execution_requests",
                 where:
                   e.workroom_id == type(^room, :binary_id) and e.cause_event_seq == 1 and
                     e.target_agent_profile == "claude_code",
                 select: map(e, [:id, :disposition, :target_agent_profile, :state])
               )
             )

    assert receipt.notice["kind"] == "system_notice"
    assert receipt.notice["payload"]["skipped_targets"] == ["pi"]

    # Start a new turn on the stale run (observed_room_seq == 2), then advance room_seq to 3
    # and verify caller-supplied observed_room_seq: 3 cannot bypass the locked DB watermark (P1-03).
    turn2 = start_turn(run, %{turn_id: "turn-2"})
    {:ok, _human} = Messages.post_message(room, ctx.credential, %{body: "newer", client_msg_id: "newer-1"})

    stale =
      Messages.publish_reply(room, run.run_id, run_credential(run), %{
        claim_id: run.claim_id,
        generation: run.generation,
        runtime_epoch: 0,
        turn_id: turn2.turn_id,
        body: "late",
        observed_room_seq: 3
      })

    assert stale == {:error, {:stale_room_seq, 3}}
  end

  test "stale reply becomes a sequenced held draft with a bounded readonly reconcile while retaining the claim", ctx do
    room = workroom(ctx.project)
    task = task(ctx.project, ctx.user)
    worktree = worktree(ctx.instance)
    run = run(ctx.instance, ctx.user, room, %{target_agent_profile: "codex", task_id: task})
    turn = start_turn(run)
    claim(ctx.instance, worktree, run)

    {:ok, _message} = Messages.post_message(room, ctx.credential, %{body: "new request", client_msg_id: "h1"})

    assert {:ok, receipt} =
             Messages.hold_stale_reply(room, run.run_id, run_credential(run), %{
               claim_id: run.claim_id,
               generation: run.generation,
               runtime_epoch: 0,
               turn_id: turn.turn_id,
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

    claim_row = WriterLock.fetch(ctx.instance.id, worktree)
    assert claim_row.owner_run_id == run.run_id

    assert {:ok, replay} =
             Messages.hold_stale_reply(room, run.run_id, run_credential(run), %{
               claim_id: run.claim_id,
               generation: run.generation,
               runtime_epoch: 0,
               turn_id: turn.turn_id,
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
          Messages.post_message(room, ctx.credential, %{body: "new #{attempt}", client_msg_id: "cap-#{attempt}"})

        assert {:ok, receipt} =
                 Messages.hold_stale_reply(room, run.run_id, run_credential(run), %{
                   claim_id: run.claim_id,
                   generation: run.generation,
                   runtime_epoch: 0,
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
      {:ok, _} = Messages.post_message(room, credential, %{body: "message #{index}", client_msg_id: "page-#{index}"})
    end

    {:ok, after_page} = Query.events(room, credential, after_seq: 1, to_seq: 4, limit: 2)
    assert Enum.map(after_page["events"], & &1["seq"]) == [2, 3]

    {:ok, before_page} = Query.events(room, credential, before_seq: 4, limit: 2)
    assert Enum.map(before_page["events"], & &1["seq"]) == [2, 3]

    {:ok, tail_page} = Query.events(room, credential, limit: 2)
    assert Enum.map(tail_page["events"], & &1["seq"]) == [4, 5]
    assert tail_page["cut_seq"] == 5
  end

  test "automation posts never reset human hop credits and target no agents", ctx do
    room = workroom(ctx.project, %{max_agent_hops: 3})
    {:ok, _human} = Messages.post_message(room, ctx.credential, %{body: "human", client_msg_id: "h"})

    # Non-human credentials cannot call post_message (P1-05).
    assert {:error, :unauthorized_credential_class} =
             Messages.post_message(room, instance_credential(ctx.instance), %{
               body: "@codex webhook event",
               client_msg_id: "automation-1"
             })

    # Trusted internal automation entry point starts an automation epoch with 0 hops.
    assert {:ok, automation} =
             Messages.post_system_message(room, %{
               body: "@codex webhook event",
               client_msg_id: "automation-1"
             })

    assert automation.dispositions == %{}
    assert automation.epoch_id == 2
    assert Repo.one(from(w in "workrooms", where: w.id == type(^room, :binary_id), select: w.epoch_kind)) == "automation"
    assert Repo.one(from(w in "workrooms", where: w.id == type(^room, :binary_id), select: w.agent_hops_remaining)) == 0
  end

  test "NO_REPLY settles readonly runs silently and emits compact mutation receipts for writers (P1-11)", ctx do
    room = workroom(ctx.project)
    ro_run = run(ctx.instance, ctx.user, room, %{target_agent_profile: "consultant", access_mode: "readonly"})
    ro_turn = start_turn(ro_run)

    assert {:ok, silent} =
             Messages.publish_reply(room, ro_run.run_id, run_credential(ro_run), %{
               claim_id: ro_run.claim_id,
               generation: ro_run.generation,
               runtime_epoch: 0,
               turn_id: ro_turn.turn_id,
               body: "  NO_REPLY  ",
               mutation_evidence_status: "observed"
             })

    assert silent.silent == true
    assert silent.event == nil
    assert silent.room_seq == 0
    assert Repo.one(from(w in "workrooms", where: w.id == type(^room, :binary_id), select: w.room_seq)) == 0

    # P1-11: Readonly NO_REPLY with unobserved/unknown evidence MUST NOT settle silently!
    ro_turn_unobs = start_turn(ro_run, %{turn_id: "ro-unobserved"})

    assert {:ok, ro_notice} =
             Messages.publish_reply(room, ro_run.run_id, run_credential(ro_run), %{
               claim_id: ro_run.claim_id,
               generation: ro_run.generation,
               runtime_epoch: 0,
               turn_id: ro_turn_unobs.turn_id,
               body: "NO_REPLY",
               mutation_evidence_status: "unknown"
             })

    refute ro_notice.silent
    assert ro_notice.event["kind"] == "system_notice"
    assert ro_notice.event["payload"]["notice"] == "readonly_no_reply_unverified_evidence"
    assert ro_notice.event["payload"]["evidence_verified"] == false

    writer_run = run(ctx.instance, ctx.user, room, %{target_agent_profile: "codex", access_mode: "writer"})
    writer_turn = start_turn(writer_run)

    assert {:ok, receipt} =
             Messages.publish_reply(room, writer_run.run_id, run_credential(writer_run), %{
               claim_id: writer_run.claim_id,
               generation: writer_run.generation,
               runtime_epoch: 0,
               turn_id: writer_turn.turn_id,
               body: "NO_REPLY",
               mutated_files: 2
             })

    refute receipt.silent
    assert receipt.event["kind"] == "system_notice"
    assert receipt.event["payload"]["body"] =~ "codex modified 2 files without prose comment"
  end

  test "held-draft chain propagates root_request_id across generations and stops at attempt 2 (P1-04)", ctx do
    room = workroom(ctx.project)
    root_run = run(ctx.instance, ctx.user, room, %{target_agent_profile: "codex"})
    start_turn(root_run, %{turn_id: "root-turn"})
    {:ok, _} = Messages.post_message(room, ctx.credential, %{body: "stale 1", client_msg_id: "chain-1"})

    assert {:ok, r1} =
             Messages.hold_stale_reply(room, root_run.run_id, run_credential(root_run), %{
               claim_id: root_run.claim_id,
               generation: root_run.generation,
               runtime_epoch: 0,
               turn_id: "root-turn",
               body: "draft 1"
             })

    assert r1.state == "reconciling"
    assert r1.reconcile_request_id

    # Run the first reconcile request (R1) and let IT go stale too -> must propagate root_request_id!
    {:ok, admitted_r1} =
      Admission.admit_next(room, instance_credential(ctx.instance), %{request_id: r1.reconcile_request_id})

    r1_cred = %Credential{
      kind: :run_token,
      id: admitted_r1["run_id"],
      instance_id: ctx.instance.id,
      user_id: ctx.user.id,
      raw_token: admitted_r1["run_token"]
    }

    {:ok, _} =
      Steering.start_turn(admitted_r1["run_id"], r1_cred, %{
        runtime_epoch: 0,
        turn_id: "r1-turn",
        steer_mode: "unsupported",
        seed_room_seq: admitted_r1["seed_room_seq"],
        redaction_version: admitted_r1["redaction_version"],
        dispatch_only: true,
        seed_receipt: %{
          "run_id" => admitted_r1["run_id"],
          "turn_id" => "r1-turn",
          "seed_room_seq" => admitted_r1["seed_room_seq"],
          "seed_sha256" => admitted_r1["seed_sha256"]
        },
        claim_id: admitted_r1["claim_id"],
        generation: admitted_r1["generation"]
      })

    {:ok, _} =
      Steering.start_turn(admitted_r1["run_id"], r1_cred, %{
        runtime_epoch: 0,
        turn_id: "r1-turn",
        steer_mode: "unsupported",
        seed_room_seq: admitted_r1["seed_room_seq"],
        redaction_version: admitted_r1["redaction_version"],
        seed_receipt: %{
          "run_id" => admitted_r1["run_id"],
          "turn_id" => "r1-turn",
          "seed_room_seq" => admitted_r1["seed_room_seq"],
          "seed_sha256" => admitted_r1["seed_sha256"]
        },
        claim_id: admitted_r1["claim_id"],
        generation: admitted_r1["generation"]
      })

    {:ok, _} = Messages.post_message(room, ctx.credential, %{body: "stale 2", client_msg_id: "chain-2"})

    assert {:ok, r2} =
             Messages.hold_stale_reply(room, admitted_r1["run_id"], r1_cred, %{
               runtime_epoch: 0,
               turn_id: "r1-turn",
               body: "draft 2",
               claim_id: admitted_r1["claim_id"],
               generation: admitted_r1["generation"]
             })

    assert r2.state == "reconciling"
    assert r2.attempt == 2

    # Run the second reconcile request (R2) and let IT go stale -> MUST hit held_for_human (no R3).
    {:ok, admitted_r2} =
      Admission.admit_next(room, instance_credential(ctx.instance), %{request_id: r2.reconcile_request_id})

    r2_cred = %Credential{
      kind: :run_token,
      id: admitted_r2["run_id"],
      instance_id: ctx.instance.id,
      user_id: ctx.user.id,
      raw_token: admitted_r2["run_token"]
    }

    {:ok, _} =
      Steering.start_turn(admitted_r2["run_id"], r2_cred, %{
        runtime_epoch: 0,
        turn_id: "r2-turn",
        steer_mode: "unsupported",
        seed_room_seq: admitted_r2["seed_room_seq"],
        redaction_version: admitted_r2["redaction_version"],
        dispatch_only: true,
        seed_receipt: %{
          "run_id" => admitted_r2["run_id"],
          "turn_id" => "r2-turn",
          "seed_room_seq" => admitted_r2["seed_room_seq"],
          "seed_sha256" => admitted_r2["seed_sha256"]
        },
        claim_id: admitted_r2["claim_id"],
        generation: admitted_r2["generation"]
      })

    {:ok, _} =
      Steering.start_turn(admitted_r2["run_id"], r2_cred, %{
        runtime_epoch: 0,
        turn_id: "r2-turn",
        steer_mode: "unsupported",
        seed_room_seq: admitted_r2["seed_room_seq"],
        redaction_version: admitted_r2["redaction_version"],
        seed_receipt: %{
          "run_id" => admitted_r2["run_id"],
          "turn_id" => "r2-turn",
          "seed_room_seq" => admitted_r2["seed_room_seq"],
          "seed_sha256" => admitted_r2["seed_sha256"]
        },
        claim_id: admitted_r2["claim_id"],
        generation: admitted_r2["generation"]
      })

    {:ok, _} = Messages.post_message(room, ctx.credential, %{body: "stale 3", client_msg_id: "chain-3"})

    assert {:ok, r3} =
             Messages.hold_stale_reply(room, admitted_r2["run_id"], r2_cred, %{
               runtime_epoch: 0,
               turn_id: "r2-turn",
               body: "draft 3",
               claim_id: admitted_r2["claim_id"],
               generation: admitted_r2["generation"]
             })

    assert r3.state == "held_for_human"
    assert r3.reconcile_request_id == nil
  end

  test "quarantine clears authoritative payload and suppresses undelivered commands (P1-06)", ctx do
    room = workroom(ctx.project)
    run = run(ctx.instance, ctx.user, room, %{target_agent_profile: "codex"})
    start_turn(run)

    {:ok, msg} =
      Messages.post_message(room, ctx.credential, %{
        body: "@codex secret_token_xyz",
        client_msg_id: "redact-me"
      })

    assert {:ok, _} = Redaction.redact(room, ctx.credential, msg.seq, "secret leak")

    assert Repo.one(
             from(e in "room_events",
               where: e.workroom_id == type(^room, :binary_id) and e.seq == ^msg.seq,
               select: e.payload
             )
           ) == %{}

    assert Command.pending(room, instance_credential(ctx.instance)) == []
  end

  test "P0-2 & P2-3: promote admits only room members with a human credential", ctx do
    room = workroom(ctx.project)

    assert {:error, :unauthorized_credential_class} =
             Messages.promote(room, instance_credential(ctx.instance), %{"title" => "nope"})

    other_team_id = Ecto.UUID.generate()
    now = DateTime.utc_now()

    Repo.insert_all("teams", [
      %{
        id: Ecto.UUID.dump!(other_team_id),
        slug: "promote-team-#{System.unique_integer([:positive])}",
        name: "Promote Team",
        allowed_tenant_ids: ["99999999-9999-9999-9999-999999999999"],
        inserted_at: now,
        updated_at: now
      }
    ])

    outsider = user(%{"email" => "outsider-promote@other.example"})

    Repo.update_all(
      from(u in "users", where: u.id == type(^outsider.id, :binary_id)),
      set: [team_id: Ecto.UUID.dump!(other_team_id)]
    )

    assert {:error, :unauthorized} = Messages.promote(room, user_credential(outsider), %{})

    assert {:ok, receipt} = Messages.promote(room, ctx.credential, %{"title" => "Promoted"})
    assert is_binary(receipt.task_id)
  end
end
