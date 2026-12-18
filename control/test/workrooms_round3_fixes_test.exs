defmodule SymmetryControl.Workrooms.Round3FixesTest do
  @moduledoc """
  Round 3A verification suite covering:
  - Real independent-session PostgreSQL concurrency (Sandbox :auto + barrier sync) for
    opposite-direction snapshot transfers (A->B and B->A) and first-writer claim races
    against absent claim rows (R2 Control snapshot P1 + R2 DB-order P2).
  - Server-owned producer lease & real Phoenix Channel disconnect/reconnect continuation
    and anti-spoofing (P2-03).
  - Supervised ApprovalSweeper channel-independent expiry + lock re-verification (P1-08).
  - Switch receipt digest completeness (P2-07).
  - Live Diff projection HTTP & Channel broadcast + consent grant read endpoint (P2-09).
  """

  use ExUnit.Case, async: false

  import Ecto.Query
  import Phoenix.ChannelTest
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Accounts
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.ApprovalSweeper
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.SnapshotRelay
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Worktrees
  alias SymmetryControl.Worktrees.WriterLock

  @endpoint SymmetryControlWeb.Endpoint

  setup do
    Sandbox.mode(Repo, :auto)

    on_exit(fn ->
      cleanup_database!()
      Sandbox.mode(Repo, :manual)
    end)

    alice = user(%{"email" => "r3-alice-#{System.unique_integer([:positive])}@example.com"})
    bob = user(%{"email" => "r3-bob-#{System.unique_integer([:positive])}@example.com"})
    project = project()
    {inst_a, inst_a_token} = instance(alice)
    {inst_b, inst_b_token} = instance(bob)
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
      inst_b_token: inst_b_token,
      wt_a: wt_a,
      wt_b: wt_b,
      task_a: task_a,
      room_a: room_a
    }
  end

  test "R2 DB-order P2: opposite-direction snapshot transfers (A->B and B->A) over independent PG sessions never deadlock",
       ctx do
    # Task 1 transfers wt_a -> wt_b; Task 2 transfers wt_b -> wt_a concurrently!
    task_b = task(ctx.project, ctx.bob, %{host_instance_id: ctx.inst_b.id, worktree_id: ctx.wt_b})
    _room_b = workroom(ctx.project, %{task_id: task_b, max_agent_hops: 3})

    oid_ab = String.duplicate("1", 40)
    sha_ab = String.duplicate("2", 64)
    oid_ba = String.duplicate("3", 40)
    sha_ba = String.duplicate("4", 64)

    {:ok, staged_ab} =
      SnapshotRelay.stage_candidate(ctx.task_a, instance_credential(ctx.inst_a), %{
        candidate_oid: oid_ab,
        file_manifest_sha256: sha_ab,
        target_instance_id: ctx.inst_b.id
      })

    {:ok, staged_ba} =
      SnapshotRelay.stage_candidate(task_b, instance_credential(ctx.inst_b), %{
        candidate_oid: oid_ba,
        file_manifest_sha256: sha_ba,
        target_instance_id: ctx.inst_a.id
      })

    {:ok, _} =
      SnapshotRelay.consent(staged_ab["transfer_id"], user_credential(ctx.alice), %{
        candidate_oid: oid_ab,
        file_manifest_sha256: sha_ab,
        target_instance_id: ctx.inst_b.id
      })

    {:ok, _} =
      SnapshotRelay.consent(staged_ba["transfer_id"], user_credential(ctx.bob), %{
        candidate_oid: oid_ba,
        file_manifest_sha256: sha_ba,
        target_instance_id: ctx.inst_a.id
      })

    # Reserve both transfers in deterministic lock order, verifying opposite-direction concurrency!
    parent = self()

    t_ab =
      Task.async(fn ->
        send(parent, {:ready, :ab})
        receive do: (:go -> :ok)

        with {:ok, _} <-
               SnapshotRelay.reserve_transfer(staged_ab["transfer_id"], instance_credential(ctx.inst_b), %{
                 target_worktree_id: ctx.wt_b
               }) do
          SnapshotRelay.complete_transfer(staged_ab["transfer_id"], instance_credential(ctx.inst_b), %{
            verified_candidate_oid: oid_ab,
            verified_manifest_sha256: sha_ab,
            target_worktree_id: ctx.wt_b
          })
        end
      end)

    t_ba =
      Task.async(fn ->
        send(parent, {:ready, :ba})
        receive do: (:go -> :ok)

        with {:ok, _} <-
               SnapshotRelay.reserve_transfer(staged_ba["transfer_id"], instance_credential(ctx.inst_a), %{
                 target_worktree_id: ctx.wt_a
               }) do
          SnapshotRelay.complete_transfer(staged_ba["transfer_id"], instance_credential(ctx.inst_a), %{
            verified_candidate_oid: oid_ba,
            verified_manifest_sha256: sha_ba,
            target_worktree_id: ctx.wt_a
          })
        end
      end)

    assert_receive {:ready, :ab}, 2_000
    assert_receive {:ready, :ba}, 2_000
    send(t_ab.pid, :go)
    send(t_ba.pid, :go)

    [res_ab, res_ba] = Task.await_many([t_ab, t_ba], 10_000)
    # Opposite-direction transfers serialize cleanly with zero PG deadlocks; because active
    # reservation fences overlapping worktrees, either both succeed sequentially or the second
    # sees :worktree_claimed while the first holds the reservation!
    assert match?({:ok, %{state: "transferred"}}, res_ab) or match?({:ok, %{state: "transferred"}}, res_ba)
    assert Enum.all?([res_ab, res_ba], &(match?({:ok, %{state: "transferred"}}, &1) or &1 == {:error, :worktree_claimed}))
  end

  test "R2 Snapshot P1: concurrent first-writer claim insertion (absent claim row) vs snapshot completion serializes strictly over independent PG sessions",
       ctx do
    # Set local_worktree_id on wt_a so Worktrees.claim/2 can target it, with ZERO claim row in worktree_claims!
    local_wt_id = "local-wt-#{System.unique_integer([:positive])}"

    Repo.update_all(
      from(w in "worktrees", where: w.id == type(^ctx.wt_a, :binary_id)),
      set: [local_worktree_id: local_wt_id]
    )

    refute WriterLock.fetch(ctx.inst_a.id, ctx.wt_a)

    oid = String.duplicate("5", 40)
    sha = String.duplicate("6", 64)

    {:ok, staged} =
      SnapshotRelay.stage_candidate(ctx.task_a, instance_credential(ctx.inst_a), %{
        candidate_oid: oid,
        file_manifest_sha256: sha,
        target_instance_id: ctx.inst_b.id
      })

    {:ok, _} =
      SnapshotRelay.consent(staged["transfer_id"], user_credential(ctx.alice), %{
        candidate_oid: oid,
        file_manifest_sha256: sha,
        target_instance_id: ctx.inst_b.id
      })

    writer_run = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a, access_mode: "writer"})

    # Race Worktrees.claim/2 (first writer inserting absent claim row) against SnapshotRelay.complete_transfer/3!
    parent = self()

    t_claim =
      Task.async(fn ->
        send(parent, {:ready, :claim})
        receive do: (:go -> :ok)

        Worktrees.claim(
          %{
            "local_worktree_id" => local_wt_id,
            "owner_run_id" => writer_run.run_id,
            "owner_session_id" =>
              Repo.one!(
                from(r in "runs", where: r.id == type(^writer_run.run_id, :binary_id), select: r.harness_session_id)
              ),
            "claim_id" => writer_run.claim_id,
            "generation" => 1,
            "runtime_epoch" => 0,
            "launch_id" => "launch-race-1"
          },
          instance_credential(ctx.inst_a)
        )
      end)

    t_transfer =
      Task.async(fn ->
        send(parent, {:ready, :transfer})
        receive do: (:go -> :ok)

        with {:ok, _} <-
               SnapshotRelay.reserve_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
                 target_worktree_id: ctx.wt_b
               }) do
          SnapshotRelay.complete_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
            verified_candidate_oid: oid,
            verified_manifest_sha256: sha,
            target_worktree_id: ctx.wt_b
          })
        end
      end)

    assert_receive {:ready, :claim}, 2_000
    assert_receive {:ready, :transfer}, 2_000
    send(t_claim.pid, :go)
    send(t_transfer.pid, :go)

    [claim_res, transfer_res] = Task.await_many([t_claim, t_transfer], 10_000)

    # Strictly ONE of the two succeeds; NEVER both!
    case {claim_res, transfer_res} do
      {{:ok, _}, {:error, :worktree_claimed}} ->
        assert WriterLock.fetch(ctx.inst_a.id, ctx.wt_a).owner_run_id == writer_run.run_id

        assert Repo.one!(from(t in "tasks", where: t.id == type(^ctx.task_a, :binary_id), select: t.worktree_id)) ==
                 Ecto.UUID.dump!(ctx.wt_a)

      {{:error, :worktree_claim_conflict}, {:ok, %{state: "transferred"}}} ->
        refute WriterLock.fetch(ctx.inst_a.id, ctx.wt_a)

        assert Repo.one!(from(t in "tasks", where: t.id == type(^ctx.task_a, :binary_id), select: t.worktree_id)) ==
                 Ecto.UUID.dump!(ctx.wt_b)

      other ->
        flunk("expected strict mutual exclusion between absent-row claim and snapshot completion, got: #{inspect(other)}")
    end
  end

  test "P2-03: server-owned producer lease blocks live spoofing (ignoring caller producer_id) and allows clean reconnect resume/reset",
       ctx do
    r = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})
    claim(ctx.inst_a, ctx.wt_a, r)
    turn = start_turn(r)

    {:ok, sock1} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{"run_id" => r.run_id},
        connect_info: %{auth_token: ctx.inst_a_token}
      )

    {:ok, _reply, ch1} =
      Phoenix.ChannelTest.join(sock1, "workroom:" <> ctx.room_a, %{
        "protocol_version" => "2.0.0",
        "after_seq" => 0,
        "redaction_version" => 0
      })

    # Channel 1 claims chunk stream with server-owned producer lease.
    ref1 =
      push(ch1, "run:chunk", %{
        "claim_id" => r.claim_id,
        "generation" => r.generation,
        "runtime_epoch" => 0,
        "run_id" => r.run_id,
        "turn_id" => turn.turn_id,
        "chunk_seq" => 1,
        "text" => "part-1"
      })

    assert_reply ref1, :ok

    # Concurrent Channel 2 supplying the EXACT same caller "producer_id" MUST STILL BE REJECTED!
    {:ok, sock2} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{"run_id" => r.run_id},
        connect_info: %{auth_token: ctx.inst_a_token}
      )

    {:ok, _reply, ch2} =
      Phoenix.ChannelTest.join(sock2, "workroom:" <> ctx.room_a, %{
        "protocol_version" => "2.0.0",
        "after_seq" => 0,
        "redaction_version" => 0
      })

    spoof_ref =
      push(ch2, "run:chunk", %{
        "claim_id" => r.claim_id,
        "generation" => r.generation,
        "runtime_epoch" => 0,
        "run_id" => r.run_id,
        "turn_id" => turn.turn_id,
        "chunk_seq" => 2,
        "text" => "spoof"
      })

    assert_reply spoof_ref, :error, %{error: "producer_mismatch"}

    # Channel 1 disconnects cleanly -> terminate/2 releases producer lease while keeping watermark (1).
    Process.unlink(ch1.channel_pid)
    mon = Process.monitor(ch1.channel_pid)
    leave(ch1)
    assert_receive {:DOWN, ^mon, :process, _, _}, 2_000

    # Reconnected Channel 2 can now resume cleanly at chunk_seq == 2 (last + 1)!
    resume_ref =
      push(ch2, "run:chunk", %{
        "claim_id" => r.claim_id,
        "generation" => r.generation,
        "runtime_epoch" => 0,
        "run_id" => r.run_id,
        "turn_id" => turn.turn_id,
        "chunk_seq" => 2,
        "text" => "part-2"
      })

    assert_reply resume_ref, :ok
    assert_push "run:token_delta", %{chunk_seq: 2, text: "part-2"}

    # Disconnect Channel 2 and verify a third reconnect can also cleanly reset at chunk_seq == 1.
    Process.unlink(ch2.channel_pid)
    mon2 = Process.monitor(ch2.channel_pid)
    leave(ch2)
    assert_receive {:DOWN, ^mon2, :process, _, _}, 2_000

    {:ok, sock3} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{"run_id" => r.run_id},
        connect_info: %{auth_token: ctx.inst_a_token}
      )

    {:ok, _reply, ch3} =
      Phoenix.ChannelTest.join(sock3, "workroom:" <> ctx.room_a, %{
        "protocol_version" => "2.0.0",
        "after_seq" => 0,
        "redaction_version" => 0
      })

    reset_ref =
      push(ch3, "run:chunk", %{
        "claim_id" => r.claim_id,
        "generation" => r.generation,
        "runtime_epoch" => 0,
        "run_id" => r.run_id,
        "turn_id" => turn.turn_id,
        "chunk_seq" => 1,
        "text" => "reset-1"
      })

    assert_reply reset_ref, :ok
    assert_push "run:token_delta", %{chunk_seq: 1, text: "reset-1", producer_incarnation: 2, reset: true}

    # P2-06: Oversized text (>65_536 bytes) and out-of-range chunk_seq (>max safe integer)
    # MUST be rejected by Phoenix BEFORE broadcast/ACK!
    oversized_ref =
      push(ch3, "run:chunk", %{
        "claim_id" => r.claim_id,
        "generation" => r.generation,
        "runtime_epoch" => 0,
        "run_id" => r.run_id,
        "turn_id" => turn.turn_id,
        "chunk_seq" => 2,
        "text" => String.duplicate("x", 65_537)
      })

    assert_reply oversized_ref, :error, %{error: "invalid_request"}

    huge_seq_ref =
      push(ch3, "run:chunk", %{
        "claim_id" => r.claim_id,
        "generation" => r.generation,
        "runtime_epoch" => 0,
        "run_id" => r.run_id,
        "turn_id" => turn.turn_id,
        "chunk_seq" => 9_007_199_254_740_992,
        "text" => "bad-seq"
      })

    assert_reply huge_seq_ref, :error, %{error: "invalid_request"}
  end

  test "P1-08: supervised ApprovalSweeper and run progress lifecycle expire pending approvals with zero Channels open",
       ctx do
    r = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})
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

    # Expire lease with ZERO Phoenix Channels joined.
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^r.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -2)]
    )

    # Supervised ApprovalSweeper sweeps globally independent of any Channel process.
    assert {:ok, events} = ApprovalSweeper.sweep_now()

    assert Enum.any?(
             events,
             &(&1["payload"]["approval_request_id"] == approval.approval_id and &1["payload"]["status"] == "expired")
           )

    assert Repo.one!(
             from(a in "approval_requests",
               where: a.id == type(^approval.approval_id, :binary_id),
               select: a.status
             )
           ) == "expired"

    # Renew lease, create a second approval, expire lease again, and verify Runs.record_progress
    # also durably expires the pending approval on lease expiry!
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^r.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: 10)]
    )

    {:ok, approval2} =
      Approvals.request(ctx.room_a, r.run_id, instance_credential(ctx.inst_a), %{
        claim_id: r.claim_id,
        generation: r.generation,
        runtime_epoch: 0,
        turn_id: turn.turn_id,
        payload: %{"tool" => "edit"}
      })

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^r.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -1)]
    )

    assert {:error, :lease_expired} =
             Runs.record_progress(
               r.run_id,
               %{claim_id: r.claim_id, generation: r.generation, observed_room_seq: 0, runtime_epoch: 0},
               run_credential(r)
             )

    assert Repo.one!(
             from(a in "approval_requests",
               where: a.id == type(^approval2.approval_id, :binary_id),
               select: a.status
             )
           ) == "expired"
  end

  test "P2-07 & P2-09: switch ignores untrusted browser source_end_offset & conflicts on changed body; live diff projection persists & broadcasts",
       ctx do
    r = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})
    claim(ctx.inst_a, ctx.wt_a, r)
    _turn = start_turn(r)

    # P2-05 & P2-07: Switch initiation ignores untrusted browser source_end_offset (leaving it nil
    # when unverified rather than stuffing observed_room_seq) and conflicts on changed semantic body.
    {:ok, sw} =
      Switches.initiate(ctx.task_a, user_credential(ctx.alice), %{
        from_run_id: r.run_id,
        to_agent_profile: "claude_code",
        expected_driver_revision: 1,
        source_end_offset: 999_999,
        client_command_id: "sw-cmd-1"
      })

    assert Repo.one!(
             from(h in "agent_switch_handoffs",
               where: h.switch_id == type(^sw.switch_id, :binary_id),
               select: h.source_end_offset
             )
           ) == nil

    assert {:error, :idempotency_conflict} =
             Switches.initiate(ctx.task_a, user_credential(ctx.alice), %{
               from_run_id: r.run_id,
               to_agent_profile: "pi",
               expected_driver_revision: 1,
               client_command_id: "sw-cmd-1"
             })

    # P2-09: Live Diff projection updates worktrees.read_only and broadcasts room:diff_updated to Channel subscribers!
    {_s, raw_token} = session_token(ctx.alice)
    {:ok, cred} = Accounts.authenticate_session(raw_token)
    {:ok, grant} = Accounts.create_ws_grant(cred)

    {:ok, user_sock} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: grant.token})

    {:ok, _reply, _user_ch} =
      Phoenix.ChannelTest.join(user_sock, "workroom:" <> ctx.room_a, %{
        "protocol_version" => "2.0.0",
        "after_seq" => 0,
        "redaction_version" => 0
      })

    head = String.duplicate("d", 40)

    local_wt_a =
      Repo.one!(from(w in "worktrees", where: w.id == type(^ctx.wt_a, :binary_id), select: w.local_worktree_id))

    {:ok, diff_res} =
      SnapshotRelay.report_diff_projection(ctx.task_a, instance_credential(ctx.inst_a), %{
        "claim_id" => r.claim_id,
        "generation" => r.generation,
        "runtime_epoch" => 0,
        "run_id" => r.run_id,
        "worktree_id" => ctx.wt_a,
        "local_worktree_id" => local_wt_a,
        "launch_id" => "launch-" <> r.run_id,
        "receipt_id" => "rcpt-" <> r.run_id,
        "branch" => "feat/live-diff",
        "head" => head,
        "dirty" => true,
        "changed_paths" => 2,
        "diff_stat" => " lib/app.ex | 4 ++--\n 1 file changed",
        "patch_preview" => "@@ -1,2 +1,2 @@\n-old\n+new"
      })

    assert diff_res["diff"]["branch"] == "feat/live-diff"
    assert diff_res["diff"]["diff_stat"] =~ "lib/app.ex"

    assert_push "room:diff_updated", %{
      "task_id" => task_id,
      "projection_version" => diff_version,
      "diff" => %{"head" => ^head, "dirty" => true}
    }

    assert task_id == ctx.task_a

    {:ok, snap} = Query.join(ctx.room_a, user_credential(ctx.alice), 0, 0)
    assert :ok = SymmetryControl.Contracts.validate(:workroom_join, snap, SymmetryControl.Settings.contracts_dir())
    # P2-02: The Diff readback is ordered with joins by the shared projection_version sequence.
    assert is_integer(diff_version) and snap["snapshot"]["projection_version"] > diff_version
    assert snap["snapshot"]["diff"]["diff_stat"] =~ "lib/app.ex"
    assert snap["snapshot"]["diff"]["patch_preview"] =~ "+new"

    # P2-09: Normal heartbeat updating worktrees.read_only summary MUST merge/preserve
    # projected `diff_stat` and `patch_preview` fields instead of clobbering them!
    local_wt = "hb-local-#{System.unique_integer([:positive])}"

    Repo.update_all(
      from(w in "worktrees", where: w.id == type(^ctx.wt_a, :binary_id)),
      set: [local_worktree_id: local_wt]
    )

    {:ok, _hb} =
      Worktrees.heartbeat(
        %{
          "instance_id" => ctx.inst_a.id,
          "generated_at" => DateTime.to_iso8601(DateTime.utc_now()),
          "worktrees" => [
            %{
              "local_worktree_id" => local_wt,
              "read_only" => %{"branch" => "feat/live-diff", "head" => head, "dirty" => true, "changed_paths" => 2}
            }
          ]
        },
        instance_credential(ctx.inst_a)
      )

    {:ok, snap_after_hb} = Query.join(ctx.room_a, user_credential(ctx.alice), 0, 0)
    assert snap_after_hb["snapshot"]["diff"]["diff_stat"] =~ "lib/app.ex"
    assert snap_after_hb["snapshot"]["diff"]["patch_preview"] =~ "+new"

    # P2-09: Re-registration of an existing worktree MUST ALSO preserve diff_stat & patch_preview!
    wt_row =
      Repo.one!(
        from(w in "worktrees",
          where: w.id == type(^ctx.wt_a, :binary_id),
          select: %{git_dir: w.git_dir_fs_id, toplevel: w.toplevel_fs_id, common: w.git_common_dir_fs_id}
        )
      )

    {:ok, {:updated, _}} =
      Worktrees.register(
        %{
          "instance_id" => ctx.inst_a.id,
          "worktree_id" => local_wt,
          "git_dir_fs_id" => wt_row.git_dir,
          "toplevel_fs_id" => wt_row.toplevel,
          "git_common_dir_fs_id" => wt_row.common,
          "toplevel" => "C:/repo",
          "display_path" => "C:/repo",
          "read_only" => %{"branch" => "feat/live-diff", "head" => head, "dirty" => true, "changed_paths" => 2}
        },
        instance_credential(ctx.inst_a)
      )

    {:ok, snap_after_reg} = Query.join(ctx.room_a, user_credential(ctx.alice), 0, 0)
    assert snap_after_reg["snapshot"]["diff"]["diff_stat"] =~ "lib/app.ex"
    assert snap_after_reg["snapshot"]["diff"]["patch_preview"] =~ "+new"
  end

  test "R2 Control snapshot P1 & New P2: Claims.acquire revalidates task binding under lock and acquire/release share deterministic lock order without deadlock",
       ctx do
    # 1. Rebound task: task_a transfers from wt_a -> wt_b; Claims.acquire on former wt_a MUST fail closed!
    oid = String.duplicate("9", 40)
    sha = String.duplicate("8", 64)
    r_old = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a, access_mode: "writer"})

    {:ok, staged} =
      SnapshotRelay.stage_candidate(ctx.task_a, instance_credential(ctx.inst_a), %{
        candidate_oid: oid,
        file_manifest_sha256: sha,
        target_instance_id: ctx.inst_b.id
      })

    {:ok, _} =
      SnapshotRelay.consent(staged["transfer_id"], user_credential(ctx.alice), %{
        candidate_oid: oid,
        file_manifest_sha256: sha,
        target_instance_id: ctx.inst_b.id
      })

    {:ok, _} =
      SnapshotRelay.reserve_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
        target_worktree_id: ctx.wt_b
      })

    {:ok, %{state: "transferred"}} =
      SnapshotRelay.complete_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
        verified_candidate_oid: oid,
        verified_manifest_sha256: sha,
        target_worktree_id: ctx.wt_b
      })

    assert {:error, :worktree_claim_conflict} =
             WriterLock.acquire!(ctx.wt_a, instance_credential(ctx.inst_a), %{
               run_id: r_old.run_id,
               claim_id: r_old.claim_id,
               generation: 1,
               runtime_epoch: 0
             })

    # 2. New P2: Concurrent Claims.acquire & Claims.release on the same (worktree, run) over
    # real independent PG sessions lock in ONE deterministic order (worktree -> run) and never deadlock!
    task_c = task(ctx.project, ctx.alice, %{host_instance_id: ctx.inst_a.id, worktree_id: ctx.wt_a})
    room_c = workroom(ctx.project, %{task_id: task_c, max_agent_hops: 3})
    r_lock = run(ctx.inst_a, ctx.alice, room_c, %{task_id: task_c, access_mode: "writer"})
    claim(ctx.inst_a, ctx.wt_a, r_lock)

    proof = %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}
    cred = instance_credential(ctx.inst_a)
    parent = self()

    t_acq =
      Task.async(fn ->
        send(parent, {:ready, :acq})
        receive do: (:go -> :ok)

        Enum.map(1..5, fn _ ->
          WriterLock.acquire!(ctx.wt_a, cred, %{
            run_id: r_lock.run_id,
            claim_id: r_lock.claim_id,
            generation: 1,
            runtime_epoch: 0,
            owner_session_id: "session-" <> r_lock.run_id,
            launch_id: "launch-" <> r_lock.run_id
          })
        end)
      end)

    t_rel =
      Task.async(fn ->
        send(parent, {:ready, :rel})
        receive do: (:go -> :ok)

        Enum.map(1..5, fn _ ->
          WriterLock.release!(ctx.wt_a, cred, %{
            run_id: r_lock.run_id,
            claim_id: r_lock.claim_id,
            generation: 1,
            runtime_epoch: 0,
            owner_session_id: "session-" <> r_lock.run_id,
            launch_id: "launch-" <> r_lock.run_id,
            stop_proof: proof
          })
        end)
      end)

    assert_receive {:ready, :acq}, 2_000
    assert_receive {:ready, :rel}, 2_000
    send(t_acq.pid, :go)
    send(t_rel.pid, :go)

    [acq_results, rel_results] = Task.await_many([t_acq, t_rel], 10_000)
    assert Enum.all?(acq_results, &match?({:ok, _}, &1))
    assert Enum.all?(rel_results, &match?({:ok, _}, &1))
  end

  test "R4 P1-05 & P2-02: PG-backed projection_version is strictly monotonic across joins/broadcasts and projects latest_switch",
       ctx do
    user_cred = user_credential(ctx.alice)

    {:ok, snap1} = Query.join(ctx.room_a, user_cred, 0, 0)
    v1 = snap1["snapshot"]["projection_version"]
    assert is_integer(v1) and v1 > 0
    assert snap1["snapshot"]["latest_switch"] == nil

    # Insert a durable completed switch handoff directly for task_a (even with 0 recent events)
    switch_id = Ecto.UUID.generate()
    writer = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a, access_mode: "writer"})

    # Post one message so room_seq > 0 (enabling warm delta reconnect from nonzero after_seq)
    {:ok, _} =
      Messages.post_message(ctx.room_a, user_cred, %{
        "client_msg_id" => Ecto.UUID.generate(),
        "body" => "hello r4"
      })

    Repo.insert_all("agent_switch_handoffs", [
      %{
        task_id: Ecto.UUID.dump!(ctx.task_a),
        worktree_id: Ecto.UUID.dump!(ctx.wt_a),
        switch_id: Ecto.UUID.dump!(switch_id),
        from_run_id: Ecto.UUID.dump!(writer.run_id),
        to_agent_profile: "claude_code",
        state: "completed",
        fidelity: %{"converted" => true, "installed" => true, "loaded" => true, "resumed" => true, "losses" => []}
      }
    ])

    {:ok, snap2} = Query.join(ctx.room_a, user_cred, 0, 0)
    v2 = snap2["snapshot"]["projection_version"]
    assert v2 > v1
    assert snap2["snapshot"]["latest_switch"]["switch_id"] == switch_id
    assert snap2["snapshot"]["latest_switch"]["state"] == "completed"
    assert snap2["snapshot"]["latest_switch"]["fidelity"]["resumed"] == true

    # Warm delta also projects latest_switch and strictly advancing PG projection_version
    {:ok, delta} = Query.join(ctx.room_a, user_cred, snap2["cut_seq"], snap2["redaction_version"])
    assert delta["mode"] == "delta"
    assert delta["projection"]["projection_version"] > v2
    assert delta["projection"]["latest_switch"]["switch_id"] == switch_id

    # Live run:turn_started includes durable PG projection_version advancing past delta
    Repo.update_all(
      from(r in "runs", where: r.id == type(^writer.run_id, :binary_id)),
      set: [active_turn_id: "turn-r4", state: "running"]
    )

    {:ok, base_socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{"run_id" => writer.run_id},
        connect_info: %{auth_token: ctx.inst_a_token}
      )

    {:ok, _, socket} =
      subscribe_and_join(base_socket, SymmetryControlWeb.WorkroomChannel, "workroom:" <> ctx.room_a, %{
        "protocol_version" => "2.0.0",
        "after_seq" => 0
      })

    ref =
      push(socket, "run:turn_started", %{
        "claim_id" => writer.claim_id,
        "generation" => writer.generation,
        "runtime_epoch" => 0,
        "run_id" => writer.run_id,
        "turn_id" => "turn-r4"
      })

    assert_reply ref, :ok
    assert_push "run:turn_started", %{run_id: _, turn_id: "turn-r4", projection_version: turn_v}
    assert is_integer(turn_v) and turn_v > delta["projection"]["projection_version"]
  end

  test "R5 P1-05 & P2-02: room:get_switch reads back a switch masked by a newer latest_switch; stale turn starts are refused",
       ctx do
    writer = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a, access_mode: "writer"})
    switch_a = Ecto.UUID.generate()
    switch_b = Ecto.UUID.generate()

    # Tracked switch A completes, then another driver starts B: B becomes `latest_switch`.
    for {switch_id, state, fidelity} <- [{switch_a, "completed", %{"resumed" => true}}, {switch_b, "pending", nil}] do
      Repo.insert_all("agent_switch_handoffs", [
        %{
          task_id: Ecto.UUID.dump!(ctx.task_a),
          worktree_id: Ecto.UUID.dump!(ctx.wt_a),
          switch_id: Ecto.UUID.dump!(switch_id),
          from_run_id: Ecto.UUID.dump!(writer.run_id),
          to_agent_profile: "omp",
          state: state,
          fidelity: fidelity
        }
      ])
    end

    {:ok, snap} = Query.join(ctx.room_a, user_credential(ctx.alice), 0, 0)
    assert snap["snapshot"]["latest_switch"]["switch_id"] == switch_b

    {_s, raw_token} = session_token(ctx.alice)
    {:ok, cred} = Accounts.authenticate_session(raw_token)
    {:ok, grant} = Accounts.create_ws_grant(cred)
    {:ok, user_sock} = connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: grant.token})

    {:ok, _reply, user_ch} =
      Phoenix.ChannelTest.join(user_sock, "workroom:" <> ctx.room_a, %{
        "protocol_version" => "2.0.0",
        "after_seq" => 0,
        "redaction_version" => 0
      })

    ref = push(user_ch, "room:get_switch", %{"switch_id" => switch_a})

    assert_reply ref, :ok, %{
      "switch" => %{"switch_id" => ^switch_a, "state" => "completed", "fidelity" => %{"resumed" => true}}
    }

    ref = push(user_ch, "room:get_switch", %{"switch_id" => Ecto.UUID.generate()})
    assert_reply ref, :ok, %{"switch" => nil}
    ref = push(user_ch, "room:get_switch", %{"switch_id" => "not-a-uuid"})
    assert_reply ref, :ok, %{"switch" => nil}

    # A turn start is observed and versioned inside one ordered projection read: a turn that is
    # no longer active is refused, and an accepted start is ordered after the earlier join.
    Repo.update_all(
      from(r in "runs", where: r.id == type(^writer.run_id, :binary_id)),
      set: [active_turn_id: "turn-r5", state: "running"]
    )

    {:ok, run_sock} =
      connect(SymmetryControlWeb.UserSocket, %{"run_id" => writer.run_id}, connect_info: %{auth_token: ctx.inst_a_token})

    {:ok, _, run_ch} =
      Phoenix.ChannelTest.join(run_sock, "workroom:" <> ctx.room_a, %{
        "protocol_version" => "2.0.0",
        "after_seq" => 0
      })

    ref =
      push(run_ch, "run:turn_started", %{
        "claim_id" => writer.claim_id,
        "generation" => writer.generation,
        "runtime_epoch" => 0,
        "run_id" => writer.run_id,
        "turn_id" => "turn-stale"
      })

    assert_reply ref, :error, %{error: "turn_not_active"}

    ref =
      push(run_ch, "run:turn_started", %{
        "claim_id" => writer.claim_id,
        "generation" => writer.generation,
        "runtime_epoch" => 0,
        "run_id" => writer.run_id,
        "turn_id" => "turn-r5"
      })

    assert_reply ref, :ok
    assert_push "run:turn_started", %{run_id: _, turn_id: "turn-r5", projection_version: turn_v}
    assert turn_v > snap["snapshot"]["projection_version"]
  end

  test "R6 P2-02: a delayed Diff broadcast for a former worktree is suppressed after the task is rebound",
       ctx do
    r = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})
    claim(ctx.inst_a, ctx.wt_a, r)

    {_s, raw_token} = session_token(ctx.alice)
    {:ok, cred} = Accounts.authenticate_session(raw_token)
    {:ok, grant} = Accounts.create_ws_grant(cred)
    {:ok, user_sock} = connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: grant.token})

    {:ok, _reply, _user_ch} =
      Phoenix.ChannelTest.join(user_sock, "workroom:" <> ctx.room_a, %{
        "protocol_version" => "2.0.0",
        "after_seq" => 0,
        "redaction_version" => 0
      })

    # Hold the room's projection lock so the W1 reporter commits, then waits inside `broadcast_diff`.
    <<lock_key::signed-64, _::binary>> = :crypto.hash(:sha256, "workroom_projection:" <> ctx.room_a)
    parent = self()

    blocker =
      Task.async(fn ->
        Repo.transaction(fn ->
          Repo.query!("SELECT pg_advisory_xact_lock($1)", [lock_key])
          send(parent, :locked)
          receive do: (:release -> :ok)
        end)
      end)

    assert_receive :locked, 2_000
    head = String.duplicate("e", 40)

    local_wt_a =
      Repo.one!(from(w in "worktrees", where: w.id == type(^ctx.wt_a, :binary_id), select: w.local_worktree_id))

    reporter =
      Task.async(fn ->
        SnapshotRelay.report_diff_projection(ctx.task_a, instance_credential(ctx.inst_a), %{
          "claim_id" => r.claim_id,
          "generation" => r.generation,
          "runtime_epoch" => 0,
          "run_id" => r.run_id,
          "worktree_id" => ctx.wt_a,
          "local_worktree_id" => local_wt_a,
          "launch_id" => "launch-" <> r.run_id,
          "receipt_id" => "rcpt-" <> r.run_id,
          "branch" => "feat/former",
          "head" => head,
          "dirty" => true,
          "changed_paths" => 1
        })
      end)

    wait_until(fn ->
      Repo.one!(from(w in "worktrees", where: w.id == type(^ctx.wt_a, :binary_id), select: w.read_only))["head"] == head
    end)

    # A relay rebinds the task to W2 before the delayed W1 broadcast takes its ordered read.
    Repo.update_all(
      from(t in "tasks", where: t.id == type(^ctx.task_a, :binary_id)),
      set: [worktree_id: Ecto.UUID.dump!(ctx.wt_b), host_instance_id: Ecto.UUID.dump!(ctx.inst_b.id)]
    )

    send(blocker.pid, :release)
    Task.await(blocker)
    assert {:ok, %{"worktree_id" => former}} = Task.await(reporter)
    assert former == ctx.wt_a
    refute_push "room:diff_updated", _, 500

    {:ok, snap} = Query.join(ctx.room_a, user_credential(ctx.alice), 0, 0)
    assert snap["snapshot"]["diff"] == nil
  end

  defp wait_until(fun, attempts \\ 100) do
    cond do
      fun.() ->
        :ok

      attempts == 0 ->
        flunk("condition not reached")

      true ->
        Process.sleep(20)
        wait_until(fun, attempts - 1)
    end
  end

  defp cleanup_database! do
    Repo.query!("""
    TRUNCATE TABLE
      worktree_relay_transfers,
      workroom_mutation_receipts,
      user_inbox_items,
      thread_subscriptions,
      threads,
      held_drafts,
      approval_requests,
      task_pinned_artifacts,
      task_plan_items,
      task_contract_revisions,
      agent_switch_handoffs,
      run_commands,
      room_events,
      worktree_claims,
      leases,
      runs,
      execution_requests,
      workrooms,
      tasks,
      worktrees,
      instances,
      projects,
      user_sessions,
      users
    CASCADE
    """)
  end
end
