defmodule SymmetryControl.Workrooms.Round2FixesTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.ChunkTracker
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Redaction
  alias SymmetryControl.Workrooms.SnapshotRelay
  alias SymmetryControl.Workrooms.Steering
  alias SymmetryControl.Workrooms.Threads
  alias SymmetryControl.Worktrees.WriterLock

  setup do
    alice = user(%{"email" => "r2-alice@example.com"})
    bob = user(%{"email" => "r2-bob@example.com"})
    project = project()
    {inst_a, inst_a_token} = instance(alice)
    {inst_b, _inst_b_token} = instance(bob)
    wt_a = worktree(inst_a)
    wt_b = worktree(inst_b)
    task_a = task(project, alice, %{host_instance_id: inst_a.id, worktree_id: wt_a})
    room_a = workroom(project, %{task_id: task_a, max_agent_hops: 3})

    %{
      alice: alice,
      bob: bob,
      project: project,
      inst_a: inst_a,
      inst_a_token: inst_a_token,
      inst_b: inst_b,
      wt_a: wt_a,
      wt_b: wt_b,
      task_a: task_a,
      room_a: room_a
    }
  end

  test "P1-03: admission records seed_room_seq and start_turn never blindly stamps newer room_seq; steer binds intended turn",
       ctx do
    {:ok, msg1} =
      Messages.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "@codex work on task",
        client_msg_id: "p103-1"
      })

    # P1-01 & P1-03: Admit at room_seq == 1 -> atomically binds writer claim to the new run
    # without manual acquire_claim, delivers seed_events, and keeps observed_room_seq == 0
    # until the daemon confirms seed receipt at start_turn!
    {:ok, admitted} = Admission.admit_next(ctx.room_a, instance_credential(ctx.inst_a))
    assert admitted["seed_room_seq"] == msg1.seq
    assert admitted["observed_room_seq"] == 0
    assert Enum.map(admitted["seed_payload"]["seed_events"], & &1["seq"]) == [msg1.seq]
    assert WriterLock.fetch(ctx.inst_a.id, ctx.wt_a).owner_run_id == admitted["run_id"]

    run_cred = %Credential{
      kind: :run_token,
      id: admitted["run_id"],
      instance_id: ctx.inst_a.id,
      user_id: ctx.alice.id,
      raw_token: admitted["run_token"]
    }

    # New message arrives BEFORE start_turn (room_seq advances to 2).
    {:ok, msg2} =
      Messages.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "[discuss] extra context after admission",
        client_msg_id: "p103-2"
      })

    assert msg2.seq == 2

    # Requesting a seed_room_seq beyond the admitted seed cut (2 > 1) MUST fail closed!
    assert {:error, :seed_cut_mismatch} =
             Steering.start_turn(admitted["run_id"], run_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-cheat",
               steer_mode: "native_mid_turn",
               seed_room_seq: 2,
               redaction_version: admitted["redaction_version"],
               dispatch_only: true,
               seed_receipt: %{
                 "run_id" => admitted["run_id"],
                 "turn_id" => "turn-cheat",
                 "seed_room_seq" => 2,
                 "seed_sha256" => admitted["seed_sha256"]
               },
               claim_id: admitted["claim_id"],
               generation: admitted["generation"]
             })

    # P1-03: Supplying a wrong seed_sha256 digest MUST fail closed with :invalid_seed_receipt!
    assert {:error, :invalid_seed_receipt} =
             Steering.start_turn(admitted["run_id"], run_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-wrong-digest",
               steer_mode: "native_mid_turn",
               seed_room_seq: admitted["seed_room_seq"],
               redaction_version: admitted["redaction_version"],
               dispatch_only: true,
               seed_receipt: %{
                 "run_id" => admitted["run_id"],
                 "turn_id" => "turn-wrong-digest",
                 "seed_room_seq" => admitted["seed_room_seq"],
                 "seed_sha256" => String.duplicate("a", 64)
               },
               claim_id: admitted["claim_id"],
               generation: admitted["generation"]
             })

    # P1-03: Omitting seed_receipt while claiming seed_room_seq > 0 MUST fail closed!
    assert {:error, :seed_receipt_required} =
             Steering.start_turn(admitted["run_id"], run_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-no-receipt",
               steer_mode: "native_mid_turn",
               seed_room_seq: admitted["seed_room_seq"],
               redaction_version: admitted["redaction_version"],
               dispatch_only: true,
               claim_id: admitted["claim_id"],
               generation: admitted["generation"]
             })

    # start_turn with an explicit verified seed_receipt advances to the admitted seed cut (1)
    # and NEVER blindly stamps room.room_seq (2)!
    {:ok, _} =
      Steering.start_turn(admitted["run_id"], run_cred, %{
        runtime_epoch: 0,
        turn_id: "turn-a",
        steer_mode: "native_mid_turn",
        seed_room_seq: admitted["seed_room_seq"],
        redaction_version: admitted["redaction_version"],
        dispatch_only: true,
        seed_receipt: %{
          "run_id" => admitted["run_id"],
          "turn_id" => "turn-a",
          "seed_room_seq" => admitted["seed_room_seq"],
          "seed_sha256" => admitted["seed_sha256"]
        },
        claim_id: admitted["claim_id"],
        generation: admitted["generation"]
      })

    {:ok, started} =
      Steering.start_turn(admitted["run_id"], run_cred, %{
        runtime_epoch: 0,
        turn_id: "turn-a",
        steer_mode: "native_mid_turn",
        seed_room_seq: admitted["seed_room_seq"],
        redaction_version: admitted["redaction_version"],
        seed_receipt: %{
          "run_id" => admitted["run_id"],
          "turn_id" => "turn-a",
          "seed_room_seq" => admitted["seed_room_seq"],
          "seed_sha256" => admitted["seed_sha256"]
        },
        claim_id: admitted["claim_id"],
        generation: admitted["generation"]
      })

    assert started.observed_room_seq == 1

    # Publishing now MUST fail stale_room_seq:2 instead of pretending to have observed msg2!
    assert {:error, {:stale_room_seq, 2}} =
             Messages.publish_reply(ctx.room_a, admitted["run_id"], run_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-a",
               body: "blind reply",
               claim_id: admitted["claim_id"],
               generation: admitted["generation"]
             })

    # Steer dispatched while turn-a is active stores target_turn_id == "turn-a";
    # a later turn cannot ack it.
    {:ok, _msg3} =
      Messages.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "@codex adjust",
        client_msg_id: "p103-3"
      })

    cmd =
      Repo.one!(
        from(c in "run_commands",
          where: c.run_id == type(^admitted["run_id"], :binary_id),
          select: %{
            id: c.id,
            command_seq: c.command_seq,
            target_turn_id: c.target_turn_id,
            covered_room_seq: c.covered_room_seq
          }
        )
      )

    assert cmd.target_turn_id == "turn-a"

    assert {:error, :turn_mismatch} =
             Steering.ack_applied(admitted["run_id"], Ecto.UUID.load!(cmd.id), run_cred, %{
               runtime_epoch: 0,
               turn_id: "turn-other",
               covered_room_seq: cmd.covered_room_seq,
               claim_id: admitted["claim_id"],
               generation: admitted["generation"]
             })

    # P1-03: Commands.acknowledge MUST NOT substitute command.target_turn_id when turn_id/applied_in_turn_id
    # is omitted, and MUST reject mismatched or non-active/non-last turns!
    assert {:error, :invalid_turn_id} =
             Command.acknowledge(ctx.room_a, run_cred, %{
               claim_id: admitted["claim_id"],
               generation: admitted["generation"],
               runtime_epoch: admitted["runtime_epoch"],
               run_id: admitted["run_id"],
               command_id: Ecto.UUID.load!(cmd.id),
               command_seq: cmd.command_seq,
               outcome: "applied"
             })

    assert {:error, :turn_mismatch} =
             Command.acknowledge(ctx.room_a, run_cred, %{
               claim_id: admitted["claim_id"],
               generation: admitted["generation"],
               runtime_epoch: admitted["runtime_epoch"],
               run_id: admitted["run_id"],
               command_id: Ecto.UUID.load!(cmd.id),
               command_seq: cmd.command_seq,
               outcome: "applied",
               applied_in_turn_id: "turn-other"
             })
  end

  test "P1-04 & P1-06: HoldStaleReply requires active turn & live lease, reconciliation loads redacted events, and quarantine scrubs settled commands & seed_payload",
       ctx do
    r = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})
    claim(ctx.inst_a, ctx.wt_a, r)
    turn = start_turn(r)

    {:ok, msg} =
      Messages.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "@codex SUPER_SECRET_TOKEN_999",
        client_msg_id: "p104-1"
      })

    # Arbitrary turn_id MUST be rejected (cannot clear real active turn).
    assert {:error, :turn_not_active} =
             Messages.hold_stale_reply(ctx.room_a, r.run_id, run_credential(r), %{
               claim_id: r.claim_id,
               generation: r.generation,
               runtime_epoch: 0,
               turn_id: "fake-turn-id",
               body: "stale"
             })

    # Expired lease MUST be rejected by authorize_fence!
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^r.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -5)]
    )

    assert {:error, :lease_expired} =
             Messages.hold_stale_reply(ctx.room_a, r.run_id, run_credential(r), %{
               claim_id: r.claim_id,
               generation: r.generation,
               runtime_epoch: 0,
               turn_id: turn.turn_id,
               body: "stale"
             })

    # Restore live lease, settle steer command to applied first, then hold stale reply.
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^r.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: 10)]
    )

    cmd_id =
      Repo.one!(from(c in "run_commands", where: c.run_id == type(^r.run_id, :binary_id), select: c.id))

    Repo.update_all(from(c in "run_commands", where: c.id == ^cmd_id), set: [state: "applied"])

    {:ok, msg_visible} =
      Messages.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "[discuss] visible context surviving redaction",
        client_msg_id: "p104-visible"
      })

    {:ok, held} =
      Messages.hold_stale_reply(ctx.room_a, r.run_id, run_credential(r), %{
        claim_id: r.claim_id,
        generation: r.generation,
        runtime_epoch: 0,
        turn_id: turn.turn_id,
        body: "draft before secret"
      })

    assert held.reconcile_request_id

    # Redact msg (seq 1) -> MUST scrub settled run_commands AND execution_requests.seed_payload!
    # P1-04: Routing metadata (held_event_seq, from_seq, to_seq) MUST survive redaction intact!
    {:ok, _} = Redaction.redact(ctx.room_a, user_credential(ctx.alice), msg.seq, "leaked secret", "redact-cmd-1")

    assert Repo.one!(from(c in "run_commands", where: c.id == ^cmd_id, select: c.payload)) == %{
             "redacted" => true,
             "target_seq" => msg.seq
           }

    scrubbed_seed =
      Repo.one!(
        from(e in "execution_requests",
          where: e.id == type(^held.reconcile_request_id, :binary_id),
          select: e.seed_payload
        )
      )

    assert scrubbed_seed["redacted"] == true
    assert msg.seq in scrubbed_seed["redacted_seqs"]
    assert scrubbed_seed["held_event_seq"] == held.seq
    assert scrubbed_seed["from_seq"] == msg.seq
    assert scrubbed_seed["to_seq"] == msg_visible.seq

    # Admitting a fresh reconcile request loads redacted tombstones instead of raw quarantined text.
    {:ok, admitted} =
      Admission.admit_next(ctx.room_a, instance_credential(ctx.inst_a), %{request_id: held.reconcile_request_id})

    seed = admitted["seed_payload"]
    assert seed["redaction_version"] == 1
    assert seed["held_event_seq"] == held.seq
    assert seed["from_seq"] == msg.seq
    assert seed["to_seq"] == admitted["seed_room_seq"]
    assert seed["held_event"]["seq"] == held.seq
    assert seed["held_event"]["kind"] == "held_draft"

    tombstone = Enum.find(seed["missed_events"], &(&1["seq"] == msg.seq))
    assert tombstone["kind"] == "quarantined_tombstone"
    assert tombstone["redacted_event_id"] == msg.event_id
    refute Map.has_key?(tombstone, "payload")

    visible = Enum.find(seed["missed_events"], &(&1["seq"] == msg_visible.seq))
    assert visible["kind"] == "message"
    assert visible["payload"]["body"] == "[discuss] visible context surviving redaction"
  end

  test "P1-08 & P1-11: proactive approval expiry emits Workroom event; writer NO_REPLY requires verified clean before/after evidence",
       ctx do
    r = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a, access_mode: "writer"})
    claim(ctx.inst_a, ctx.wt_a, r)
    turn = start_turn(r)

    {:ok, approval} =
      Approvals.request(ctx.room_a, r.run_id, instance_credential(ctx.inst_a), %{
        claim_id: r.claim_id,
        generation: r.generation,
        runtime_epoch: 0,
        turn_id: turn.turn_id,
        payload: %{"tool" => "bash"}
      })

    # Expire lease and run proactive expiry -> emits durable approval_state expired event.
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^r.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -1)]
    )

    {:ok, expired_events} = Approvals.expire_stale_for_room(ctx.room_a)
    assert length(expired_events) == 1
    assert hd(expired_events)["kind"] == "approval_state"
    assert hd(expired_events)["payload"]["status"] == "expired"
    assert hd(expired_events)["payload"]["approval_request_id"] == approval.approval_id

    # Restore lease and test P1-11 writer NO_REPLY with omitted evidence vs verified clean evidence.
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^r.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: 10)]
    )

    # Refresh run turn watermark to current room_seq.
    Repo.update_all(
      from(x in "runs", where: x.id == type(^r.run_id, :binary_id)),
      set: [observed_room_seq: hd(expired_events)["seq"]]
    )

    # Omitting before/after evidence (or providing only porcelain status without content digest)
    # MUST NOT silently settle a writer NO_REPLY!
    {:ok, unverified} =
      Messages.publish_reply(ctx.room_a, r.run_id, run_credential(r), %{
        claim_id: r.claim_id,
        generation: r.generation,
        runtime_epoch: 0,
        turn_id: turn.turn_id,
        body: "NO_REPLY",
        before_head: String.duplicate("a", 40),
        after_head: String.duplicate("a", 40),
        before_status_sha256: String.duplicate("b", 64),
        after_status_sha256: String.duplicate("b", 64),
        mutating_tools: []
      })

    refute unverified.silent
    assert unverified.event["kind"] == "system_notice"
    assert unverified.event["payload"]["evidence_verified"] == false

    # Start next turn on a freshly admitted run (or updated watermark after system_notice) to test unknown evidence.
    Repo.update_all(
      from(x in "runs", where: x.id == type(^r.run_id, :binary_id)),
      set: [observed_room_seq: unverified.room_seq]
    )

    turn2 = start_turn(r, %{turn_id: "clean-writer-turn"})

    {:ok, unknown_ev} =
      Messages.publish_reply(ctx.room_a, r.run_id, run_credential(r), %{
        claim_id: r.claim_id,
        generation: r.generation,
        runtime_epoch: 0,
        turn_id: turn2.turn_id,
        body: "NO_REPLY",
        before_head: String.duplicate("a", 40),
        after_head: String.duplicate("a", 40),
        before_status_sha256: String.duplicate("b", 64),
        after_status_sha256: String.duplicate("b", 64),
        before_content_sha256: String.duplicate("c", 64),
        after_content_sha256: String.duplicate("c", 64),
        mutating_tools: [],
        mutation_evidence_status: "unknown"
      })

    refute unknown_ev.silent
    assert unknown_ev.event["payload"]["evidence_verified"] == false

    Repo.update_all(
      from(x in "runs", where: x.id == type(^r.run_id, :binary_id)),
      set: [observed_room_seq: unknown_ev.room_seq]
    )

    # Start next turn and provide daemon-verified clean before/after HEAD + status + content digest
    # AND explicitly observed empty mutating_tools -> settles silently!
    turn3 = start_turn(r, %{turn_id: "verified-clean-writer-turn"})

    {:ok, clean} =
      Messages.publish_reply(ctx.room_a, r.run_id, run_credential(r), %{
        claim_id: r.claim_id,
        generation: r.generation,
        runtime_epoch: 0,
        turn_id: turn3.turn_id,
        body: "NO_REPLY",
        before_head: String.duplicate("a", 40),
        after_head: String.duplicate("a", 40),
        before_status_sha256: String.duplicate("b", 64),
        after_status_sha256: String.duplicate("b", 64),
        before_content_sha256: String.duplicate("c", 64),
        after_content_sha256: String.duplicate("c", 64),
        mutating_tools: []
      })

    assert clean.silent == true
    assert clean.event == nil
  end

  test "New P1 snapshot_relay: requires verified_manifest_sha256 on first acceptance and replay, rejects live writer & foreign dest",
       ctx do
    oid = String.duplicate("a", 40)
    sha = String.duplicate("b", 64)

    {:ok, staged} =
      SnapshotRelay.stage_candidate(ctx.task_a, instance_credential(ctx.inst_a), %{
        candidate_oid: oid,
        file_manifest_sha256: sha,
        target_instance_id: ctx.inst_b.id
      })

    # Before consent, reading grant shows consented: false.
    {:ok, grant_before} = SnapshotRelay.get_transfer(staged["transfer_id"], instance_credential(ctx.inst_b))
    assert grant_before["state"] == "staged"
    assert grant_before["consented"] == false

    {:ok, _} =
      SnapshotRelay.consent(staged["transfer_id"], user_credential(ctx.alice), %{
        candidate_oid: oid,
        file_manifest_sha256: sha,
        target_instance_id: ctx.inst_b.id
      })

    # After consent, target daemon can read committed consent grant BEFORE materializing.
    {:ok, grant_after} = SnapshotRelay.get_transfer(staged["transfer_id"], instance_credential(ctx.inst_b))
    assert grant_after["state"] == "consented"
    assert grant_after["consented"] == true
    assert grant_after["file_manifest_sha256"] == sha

    # Destination worktree owned by Instance A (NOT Instance B) MUST fail closed on reserve!
    assert {:error, :worktree_not_found} =
             SnapshotRelay.reserve_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               target_worktree_id: ctx.wt_a
             })

    assert {:ok, %{"state" => "reserved"}} =
             SnapshotRelay.reserve_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               target_worktree_id: ctx.wt_b
             })

    # Missing verified_manifest_sha256 MUST fail closed!
    assert {:error, :invalid_manifest_digest} =
             SnapshotRelay.complete_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               verified_candidate_oid: oid,
               target_worktree_id: ctx.wt_b
             })

    # Mismatched verified_manifest_sha256 MUST fail closed!
    assert {:error, :relay_candidate_mismatch} =
             SnapshotRelay.complete_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               verified_candidate_oid: oid,
               verified_manifest_sha256: String.duplicate("9", 64),
               target_worktree_id: ctx.wt_b
             })

    # Destination worktree owned by Instance A (NOT Instance B) MUST fail closed!
    assert {:error, :worktree_not_found} =
             SnapshotRelay.complete_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               verified_candidate_oid: oid,
               verified_manifest_sha256: sha,
               target_worktree_id: ctx.wt_a
             })

    # While reserved, writer claim acquisition on source MUST be blocked!
    live_run = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})

    assert {:error, :worktree_claimed} =
             WriterLock.acquire!(ctx.wt_a, instance_credential(ctx.inst_a), %{
               run_id: live_run.run_id,
               claim_id: live_run.claim_id,
               generation: 1,
               runtime_epoch: 0
             })

    # Even if a pre-existing claim row were present in DB, completion MUST NOT clear the live writer!
    Repo.insert_all("worktree_claims", [
      %{
        instance_id: Ecto.UUID.dump!(ctx.inst_a.id),
        worktree_id: Ecto.UUID.dump!(ctx.wt_a),
        owner_run_id: Ecto.UUID.dump!(live_run.run_id),
        owner_fence: %{"claim_id" => live_run.claim_id, "generation" => 1, "runtime_epoch" => 0},
        lock_version: 1
      }
    ])

    assert {:error, :worktree_claimed} =
             SnapshotRelay.complete_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               verified_candidate_oid: oid,
               verified_manifest_sha256: sha,
               target_worktree_id: ctx.wt_b
             })

    assert WriterLock.fetch(ctx.inst_a.id, ctx.wt_a).owner_run_id == live_run.run_id
  end

  test "P2-03, P2-07 & P2-09: ChunkTracker survives channel disconnect & enforces producer incarnation; idempotency digests include readonly_targets; inbox & artifact pinning work E2E",
       ctx do
    # ChunkTracker lives outside any channel process and binds producer_id.
    key = {ctx.room_a, Ecto.UUID.generate(), "turn-chunk-1"}
    assert {:ok, %{incarnation: 1, reset: false}} = ChunkTracker.advance(key, "prod-A", 1)
    assert {:error, :producer_mismatch} = ChunkTracker.advance(key, "prod-B", 2)
    assert {:ok, %{incarnation: 1, reset: false}} = ChunkTracker.advance(key, "prod-A", 2)
    assert :ok = ChunkTracker.clear(key)

    # P2-07: post_message digest includes readonly_targets.
    {:ok, first} =
      Messages.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "@codex review",
        client_msg_id: "ro-digest-1",
        readonly_targets: ["codex"]
      })

    assert {:error, :idempotency_conflict} =
             Messages.post_message(ctx.room_a, user_credential(ctx.alice), %{
               body: "@codex review",
               client_msg_id: "ro-digest-1",
               readonly_targets: []
             })

    # P2-09: follower inbox delivery + artifact pinning write owner.
    {:ok, thread} = Threads.open_thread(ctx.room_a, user_credential(ctx.alice), %{root_event_seq: first.seq})
    {:ok, _} = Threads.subscribe_thread(ctx.room_a, thread["thread_id"], user_credential(ctx.bob))

    {:ok, _} =
      Messages.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "inbox delivery check",
        client_msg_id: "inbox-1",
        thread_id: thread["thread_id"]
      })

    {:ok, inbox} = Threads.list_inbox(user_credential(ctx.bob))
    assert length(inbox) == 1
    assert hd(inbox)["workroom_id"] == ctx.room_a

    {:ok, pinned} =
      Threads.pin_artifact(ctx.task_a, user_credential(ctx.alice), %{
        artifact_key: "r2-evidence",
        title: "Round 2 Verification Report",
        kind: "report",
        uri: "docs/r2.md"
      })

    assert pinned["artifact_key"] == "r2-evidence"

    {:ok, snap} = Query.join(ctx.room_a, user_credential(ctx.alice), 0, 0)
    assert Enum.any?(snap["snapshot"]["artifacts"], &(&1["artifact_key"] == "r2-evidence"))
  end

  test "P2-4: release_producer clears only its own streams and settle_run deletes one run's turns" do
    table = :ets.whereis(:symmetry_workroom_chunk_marks)
    run_id = Ecto.UUID.generate()
    turn_a = {"release-run", run_id, "turn-a"}
    turn_b = {"release-run", run_id, "turn-b"}
    sibling = {"settle-other", Ecto.UUID.generate(), "turn-a"}

    assert {:ok, _} = ChunkTracker.advance(turn_a, "prod-a", 1, self())
    assert {:ok, _} = ChunkTracker.advance(turn_a, "prod-a", 2, self())
    assert {:ok, _} = ChunkTracker.advance(turn_b, "prod-b", 1, self())

    assert :ok = ChunkTracker.release_producer("prod-a")

    assert [{^turn_a, nil, nil, 2, 1}] = :ets.lookup(table, turn_a)
    assert [{^turn_b, "prod-b", owner, 1, 1}] = :ets.lookup(table, turn_b)
    assert owner == self()

    assert {:ok, _} = ChunkTracker.advance(sibling, "prod-c", 1, self())
    assert :ok = ChunkTracker.settle_run("release-run", run_id, [])

    assert [] = :ets.lookup(table, turn_a)
    assert [] = :ets.lookup(table, turn_b)
    assert [{^sibling, "prod-c", owner, 1, 1}] = :ets.lookup(table, sibling)
    assert owner == self()

    assert :ok = ChunkTracker.clear(sibling)
  end

  test "New P2: concurrent overlapping admission, driver takeover, and approval resolution never deadlock", ctx do
    {:ok, _} =
      Messages.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "@codex concurrent test",
        client_msg_id: "conc-1"
      })

    r = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})
    claim(ctx.inst_a, ctx.wt_a, r)
    turn = start_turn(r)

    {:ok, approval} =
      Approvals.request(ctx.room_a, r.run_id, instance_credential(ctx.inst_a), %{
        claim_id: r.claim_id,
        generation: r.generation,
        runtime_epoch: 0,
        turn_id: turn.turn_id,
        payload: %{"tool" => "edit"}
      })

    # Launch overlapping concurrent transactions on the same (task, room, run, approval) domain.
    tasks = [
      Task.async(fn ->
        Admission.admit_next(ctx.room_a, instance_credential(ctx.inst_a))
      end),
      Task.async(fn ->
        Driver.take_driver(ctx.task_a, user_credential(ctx.bob), %{
          expected_driver_user_id: ctx.alice.id,
          expected_driver_revision: 1,
          client_command_id: "conc-driver"
        })
      end),
      Task.async(fn ->
        Approvals.resolve(ctx.room_a, approval.approval_id, user_credential(ctx.alice), "approved", "conc-app")
      end)
    ]

    results = Task.await_many(tasks, 10_000)
    # Every transaction completes cleanly (either :ok or domain conflict) with zero PG deadlocks!
    assert length(results) == 3
    Enum.each(results, fn res -> assert match?({:ok, _}, res) or match?({:error, _}, res) end)
  end
end
