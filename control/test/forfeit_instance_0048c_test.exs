defmodule SymmetryControl.ForfeitInstance0048cTest do
  @moduledoc """
  Goal 0048c: authorized instance loss/revoke settles remaining Runs as forfeited,
  writes one immutable administrative stop per unstopped writer, releases only that
  instance's matching occupancy, and never fabricates WaitStopped evidence.
  """

  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Forfeit
  alias SymmetryControl.Execution.ForfeitLedger
  alias SymmetryControl.Execution.ForfeitWorker
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Worktrees.RunStops
  alias SymmetryControl.Worktrees.WriterLock

  @fixed_base ~U[2026-12-26 00:00:00.000000Z]
  @lease_ttl_seconds 600
  @grace_seconds 480

  setup do
    Clock.put_test_time(@fixed_base)
    on_exit(fn -> Clock.clear_test_time() end)

    alice = user(%{"email" => "forfeit-0048c-#{System.unique_integer([:positive])}@example.com"})
    project_id = project()
    {instance, instance_token} = instance(alice)
    worktree = worktree(instance)

    task =
      task(project_id, alice, %{
        execution_mode: "interactive",
        host_instance_id: instance.id,
        worktree_id: worktree
      })

    room = workroom(project_id, %{task_id: task, max_agent_hops: 3})

    %{
      alice: alice,
      project_id: project_id,
      instance: instance,
      instance_token: instance_token,
      worktree: worktree,
      task: task,
      room: room
    }
  end

  test "revoke forfeits unended Runs, releases matching occupancy, holds Requests, keeps the binding, and rejects old credentials",
       ctx do
    writer = writer_run(ctx, %{task_id: ctx.task})
    readonly = readonly_run(ctx, %{task_id: ctx.task})
    turn = start_turn(writer)

    {:ok, approval} =
      Approvals.request(ctx.room, writer.run_id, instance_credential(ctx.instance), %{
        claim_id: writer.claim_id,
        generation: 1,
        runtime_epoch: 0,
        turn_id: turn.turn_id,
        payload: %{"tool" => "shell"}
      })

    {:ok, live_run_credential} = Accounts.authenticate_run(writer.run_id, writer.run_token)
    {_recall, raw_recall} = recall_token(ctx.alice, ctx.instance)
    binding_before = task_binding(ctx.task)
    other = other_instance_writer(ctx)

    assert :ok = Accounts.revoke_instance(ctx.instance.id, ctx.alice.id)

    readback = readback!(ctx.instance.id)
    assert readback["revoked"] == true
    assert readback["revoke_epoch"] == 1
    assert readback["live_run_ids"] == []
    assert readback["occupied_worktrees"] == []
    assert [forfeit] = readback["forfeits"]
    assert forfeit["revoke_epoch"] == 1
    assert forfeit["authority_user_id"] == ctx.alice.id
    assert forfeit["declared_lost"] == false
    assert forfeit["forfeited_runs"] == 2
    assert forfeit["administrative_stops"] == 1
    assert forfeit["preserved_terminals"] == 0

    assert [admin_stop] = readback["administrative_stops"]
    assert admin_stop["run_id"] == writer.run_id
    assert admin_stop["worktree_id"] == ctx.worktree
    assert admin_stop["revoke_epoch"] == 1

    for run <- [writer, readonly] do
      row = run_row(run.run_id)
      assert row.state == "forfeited"
      assert row.terminal == "forfeit-" <> run.run_id
      assert row.active_turn == nil
      assert row.terminal_body["state"] == "forfeited"
      assert row.terminal_body["transition_id"] == "forfeit-" <> run.run_id
      assert row.terminal_digest == CanonicalJson.sha256(row.terminal_body)
      assert request_state(run.request_id) == "held_for_human"
      refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run.run_id, :binary_id)))
      refute Repo.exists?(from(s in "run_stops_legacy", where: s.run_id == type(^run.run_id, :binary_id)))
    end

    assert approval_status(approval.approval_id) == "expired"

    assert ctx.instance.id
           |> WriterLock.fetch(ctx.worktree)
           |> Map.take([:owner_run_id, :owner_fence, :active_switch_id, :fenced_until_stop_of_run_id]) ==
             %{owner_run_id: nil, owner_fence: nil, active_switch_id: nil, fenced_until_stop_of_run_id: nil}

    assert Repo.exists?(from(s in "run_admin_stops", where: s.run_id == type(^writer.run_id, :binary_id)))
    refute Repo.exists?(from(s in "run_admin_stops", where: s.run_id == type(^readonly.run_id, :binary_id)))

    assert task_binding(ctx.task) == binding_before

    assert {:error, :credential_revoked} = Accounts.authenticate_instance(ctx.instance_token)
    assert {:error, :credential_revoked} = Accounts.authenticate_run(writer.run_id, writer.run_token)
    assert {:error, :credential_revoked} = Accounts.authenticate_recall(raw_recall)

    assert {:error, :credential_revoked} =
             Runs.record_progress(
               writer.run_id,
               %{claim_id: writer.claim_id, generation: 1, runtime_epoch: 0, observed_room_seq: 4},
               live_run_credential
             )

    assert {:error, :credential_revoked} =
             Runs.settle_terminal(
               writer.run_id,
               "late-forfeit-terminal",
               terminal_body(writer, "late-forfeit-terminal", "failed"),
               instance_credential(ctx.instance)
             )

    assert {:error, :no_runnable_request} =
             Admission.admit_next(ctx.room, instance_credential(ctx.instance), %{request_id: writer.request_id})

    assert run_row(other.run.run_id).state == "running"
    assert request_state(other.run.request_id) == "running"
    assert claim_owner(other.instance.id, other.worktree) == Ecto.UUID.dump!(other.run.run_id)
    refute Repo.exists?(from(s in "run_admin_stops", where: s.run_id == type(^other.run.run_id, :binary_id)))
    assert readback!(other.instance.id)["revoked"] == false

    terminal_before = run_row(writer.run_id)
    assert :ok = Accounts.revoke_instance(ctx.instance.id, ctx.alice.id)
    assert recovery_job(ctx.instance.id, 1, false)
    assert {:ok, replay} = Forfeit.forfeit_instance(ctx.instance.id, ctx.alice.id)
    assert replay["outcome"] == "replayed"
    assert replay["revoke_epoch"] == 1
    assert replay["forfeited_runs"] == 2
    assert replay["administrative_stops"] == 1
    assert replay["preserved_terminals"] == 0
    assert run_row(writer.run_id) == terminal_before

    replay_readback = readback!(ctx.instance.id)
    assert length(replay_readback["forfeits"]) == 1
    assert length(replay_readback["administrative_stops"]) == 1
    assert replay_readback["revoke_epoch"] == 1
  end

  test "an active instance cannot be forfeited without a loss declaration and unauthorized callers change nothing",
       ctx do
    writer = writer_run(ctx, %{task_id: ctx.task})
    bob = user(%{"email" => "forfeit-bob-#{System.unique_integer([:positive])}@example.com"})

    assert {:error, :instance_not_revoked} = Forfeit.forfeit_instance(ctx.instance.id, ctx.alice.id)
    assert {:error, :not_found} = Forfeit.forfeit_instance(ctx.instance.id, bob.id, declared_lost: true)
    assert {:error, :not_found} = Accounts.revoke_instance(ctx.instance.id, bob.id)

    assert run_row(writer.run_id).state == "running"
    assert claim_owner(ctx.instance.id, ctx.worktree) == Ecto.UUID.dump!(writer.run_id)
    assert readback!(ctx.instance.id)["revoked"] == false
    assert readback!(ctx.instance.id)["forfeits"] == []
    assert readback!(ctx.instance.id)["administrative_stops"] == []

    assert {:ok, receipt} = Forfeit.forfeit_instance(ctx.instance.id, ctx.alice.id, %{declared_lost: true})
    assert receipt["outcome"] == "accepted"
    assert receipt["declared_lost"] == true
    assert receipt["revoke_epoch"] == 1
    assert receipt["forfeited_runs"] == 1
    assert receipt["administrative_stops"] == 1

    instance_row = Repo.get!(Accounts.Instance, ctx.instance.id)
    assert instance_row.revoked_at
    assert instance_row.revoke_epoch == 1
    assert run_row(writer.run_id).state == "forfeited"
    assert claim_owner(ctx.instance.id, ctx.worktree) == nil
    assert {:error, :credential_revoked} = Accounts.authenticate_instance(ctx.instance_token)

    assert {:ok, replay} = Forfeit.forfeit_instance(ctx.instance.id, ctx.alice.id, declared_lost: true)
    assert replay["outcome"] == "replayed"
    assert replay["declared_lost"] == true
    assert replay["revoke_epoch"] == 1
    assert length(readback!(ctx.instance.id)["administrative_stops"]) == 1

    assert {:error, :stale_revoke_epoch} =
             Forfeit.settle_instance(ctx.instance.id, 2, ctx.alice.id, false)

    assert {:error, :not_found} =
             Forfeit.settle_instance(ctx.instance.id, 1, bob.id, false)
  end

  test "a race with Expire preserves the stored failed terminal and still writes one administrative stop",
       ctx do
    expiry = DateTime.shift(@fixed_base, second: @lease_ttl_seconds)
    run = writer_run(ctx, %{task_id: ctx.task, expires_at: expiry})

    expiry |> DateTime.shift(second: @grace_seconds) |> DateTime.add(1, :microsecond) |> Clock.put_test_time()
    assert Runs.expire_overdue_runs() == 1

    expired = run_row(run.run_id)
    assert expired.state == "failed"
    assert expired.terminal == "expire-" <> run.run_id
    assert request_state(run.request_id) == "held_for_human"
    assert claim_owner(ctx.instance.id, ctx.worktree) == Ecto.UUID.dump!(run.run_id)

    assert :ok = Accounts.revoke_instance(ctx.instance.id, ctx.alice.id)

    after_forfeit = run_row(run.run_id)
    assert after_forfeit == expired
    assert admin_stop_count(run.run_id) == 1
    assert claim_owner(ctx.instance.id, ctx.worktree) == nil

    readback = readback!(ctx.instance.id)
    assert [forfeit] = readback["forfeits"]
    assert forfeit["forfeited_runs"] == 0
    assert forfeit["preserved_terminals"] == 1
    assert forfeit["administrative_stops"] == 1
    assert readback["live_run_ids"] == []
    assert readback["occupied_worktrees"] == []
  end

  test "a preserved terminal on an earlier generation does not hold a Request re-admitted on another instance",
       ctx do
    run = writer_run(ctx, %{task_id: ctx.task})
    transition = "writer-ended-generation-one"

    assert {:ok, {:accepted, _receipt}} =
             Runs.settle_terminal(
               run.run_id,
               transition,
               terminal_body(run, transition, "succeeded"),
               instance_credential(ctx.instance)
             )

    other = other_instance_writer(ctx)
    other_run_id = Ecto.UUID.generate()
    other_claim_id = Ecto.UUID.generate()

    Repo.insert_all("runs", [
      %{
        id: Ecto.UUID.dump!(other_run_id),
        execution_request_id: Ecto.UUID.dump!(run.request_id),
        instance_id: Ecto.UUID.dump!(other.instance.id),
        generation: 2,
        claim_id: Ecto.UUID.dump!(other_claim_id),
        access_mode: "writer",
        epoch_id: 0,
        state: "running"
      }
    ])

    Repo.update_all(
      from(e in "execution_requests", where: e.id == type(^run.request_id, :binary_id)),
      set: [state: "running", current_generation: 2]
    )

    assert :ok = Accounts.revoke_instance(ctx.instance.id, ctx.alice.id)
    assert request_state(run.request_id) == "running"
    assert run_state(other_run_id) == "running"
  end

  test "the durable revocation intent is settled by its recovery worker after a crash before immediate settlement",
       ctx do
    run = writer_run(ctx, %{task_id: ctx.task})
    {:ok, instance_uuid} = Ecto.UUID.dump(ctx.instance.id)
    {:ok, user_uuid} = Ecto.UUID.dump(ctx.alice.id)

    Repo.update_all(
      from(i in "instances", where: i.id == ^instance_uuid),
      set: [revoked_at: @fixed_base, revoke_epoch: 1]
    )

    Repo.transaction(fn ->
      :ok = ForfeitLedger.record_pending!(instance_uuid, 1, user_uuid, false, @fixed_base)
    end)

    assert run_state(run.run_id) == "running"
    assert claim_owner(ctx.instance.id, ctx.worktree) == Ecto.UUID.dump!(run.run_id)
    assert recovery_job(ctx.instance.id, 1, false)

    assert {:error, :instance_revoked} =
             Repo.transaction(fn -> ForfeitLedger.assert_none_pending!(ctx.instance.id) end)

    assert [%{"settled_at" => nil, "forfeited_runs" => 0}] = readback!(ctx.instance.id)["forfeits"]

    job = recovery_job_struct(ctx.instance.id, 1)
    assert :ok = ForfeitWorker.perform(job)
    assert run_state(run.run_id) == "forfeited"
    assert admin_stop_count(run.run_id) == 1
    assert claim_owner(ctx.instance.id, ctx.worktree) == nil

    assert [forfeit] = readback!(ctx.instance.id)["forfeits"]
    assert forfeit["forfeited_runs"] == 1
    assert forfeit["administrative_stops"] == 1
    assert is_binary(forfeit["settled_at"])
    assert Repo.one!(from(f in "instance_forfeits", where: f.instance_id == ^instance_uuid, select: f.settled_at))

    assert :ok = ForfeitWorker.perform(job)
    assert admin_stop_count(run.run_id) == 1
    assert length(readback!(ctx.instance.id)["administrative_stops"]) == 1
  end

  test "re-enrollment completes a pending revocation settlement before touching the instance", ctx do
    run = writer_run(ctx, %{task_id: ctx.task})
    {:ok, instance_uuid} = Ecto.UUID.dump(ctx.instance.id)
    {:ok, user_uuid} = Ecto.UUID.dump(ctx.alice.id)

    Repo.update_all(
      from(i in "instances", where: i.id == ^instance_uuid),
      set: [revoked_at: @fixed_base, revoke_epoch: 1]
    )

    Repo.transaction(fn ->
      :ok = ForfeitLedger.record_pending!(instance_uuid, 1, user_uuid, false, @fixed_base)
    end)

    assert {:error, _reason} = Accounts.re_enroll_instance(ctx.instance.id, "not-a-jwt", %{})
    assert run_state(run.run_id) == "forfeited"
    assert admin_stop_count(run.run_id) == 1
    assert claim_owner(ctx.instance.id, ctx.worktree) == nil
    assert Repo.one!(from(f in "instance_forfeits", where: f.instance_id == ^instance_uuid, select: f.settled_at))
  end

  test "End without Stop preserves its terminal, and forfeit releases the leftover claim with one administrative stop",
       ctx do
    run = writer_run(ctx, %{task_id: ctx.task})
    transition = "writer-ended-no-stop"

    assert {:ok, {:accepted, _receipt}} =
             Runs.settle_terminal(
               run.run_id,
               transition,
               terminal_body(run, transition, "succeeded"),
               instance_credential(ctx.instance)
             )

    before = run_row(run.run_id)
    assert claim_owner(ctx.instance.id, ctx.worktree) == Ecto.UUID.dump!(run.run_id)

    assert :ok = Accounts.revoke_instance(ctx.instance.id, ctx.alice.id)
    assert run_row(run.run_id) == before
    assert admin_stop_count(run.run_id) == 1
    assert claim_owner(ctx.instance.id, ctx.worktree) == nil
  end

  test "legacy stop facts are preserved intact and never receive a second administrative stop", ctx do
    run = writer_run(ctx, %{task_id: ctx.task})
    claim = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    launch_id = "launch-" <> run.run_id
    receipt_id = "rcpt-" <> run.run_id

    legacy = %{
      run_id: Ecto.UUID.dump!(run.run_id),
      launch_id: launch_id,
      receipt_id: receipt_id,
      source: "claim:" <> ctx.worktree,
      worktree_id: Ecto.UUID.dump!(ctx.worktree),
      fence: claim.owner_fence,
      stop_proof: %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "launch_id" => launch_id,
        "receipt_id" => receipt_id
      },
      release_digest: :crypto.hash(:sha256, "legacy-stop-0048c")
    }

    Repo.insert_all("run_stops_legacy", [legacy])
    legacy_before = select_legacy(run.run_id)
    assert length(legacy_before) == 1

    assert :ok = Accounts.revoke_instance(ctx.instance.id, ctx.alice.id)
    assert run_row(run.run_id).state == "forfeited"
    assert select_legacy(run.run_id) == legacy_before
    assert admin_stop_count(run.run_id) == 0
    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run.run_id, :binary_id)))
    assert claim_owner(ctx.instance.id, ctx.worktree) == nil

    readback = readback!(ctx.instance.id)
    assert [forfeit] = readback["forfeits"]
    assert forfeit["forfeited_runs"] == 1
    assert forfeit["administrative_stops"] == 0
    assert forfeit["preserved_terminals"] == 0
    assert readback["administrative_stops"] == []
    assert readback["occupied_worktrees"] == []
  end

  test "real WaitStopped evidence is preserved and replaying an old revoke epoch leaves successor occupancy unchanged",
       ctx do
    run = writer_run(ctx, %{task_id: ctx.task})
    claim = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    proof = %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}

    release_attrs =
      Map.merge(claim.owner_fence, %{
        "run_id" => run.run_id,
        "stop_proof" => proof
      })

    assert {:ok, %{replayed: false}} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), release_attrs)

    transition = "ended-after-real-stop"

    assert {:ok, {:accepted, _receipt}} =
             Runs.settle_terminal(
               run.run_id,
               transition,
               terminal_body(run, transition, "succeeded"),
               instance_credential(ctx.instance)
             )

    stop_before =
      Repo.all(
        from(s in "run_stops",
          where: s.run_id == type(^run.run_id, :binary_id),
          select: %{launch_id: s.launch_id, proof_sha256: s.proof_sha256, accepted_at: s.accepted_at}
        )
      )

    assert length(stop_before) == 1
    terminal_before = run_row(run.run_id)

    assert :ok = Accounts.revoke_instance(ctx.instance.id, ctx.alice.id)
    assert run_row(run.run_id) == terminal_before

    assert Repo.all(
             from(s in "run_stops",
               where: s.run_id == type(^run.run_id, :binary_id),
               select: %{launch_id: s.launch_id, proof_sha256: s.proof_sha256, accepted_at: s.accepted_at}
             )
           ) == stop_before

    assert admin_stop_count(run.run_id) == 0

    readback = readback!(ctx.instance.id)
    assert [forfeit] = readback["forfeits"]
    assert forfeit["administrative_stops"] == 0
    assert forfeit["preserved_terminals"] == 1

    # Simulate a re-enrolled active generation with a successor claim on the same checkout.
    Repo.update_all(
      from(i in "instances", where: i.id == type(^ctx.instance.id, :binary_id)),
      set: [revoked_at: nil]
    )

    successor = writer_run(ctx, %{task_id: ctx.task})
    assert claim_owner(ctx.instance.id, ctx.worktree) == Ecto.UUID.dump!(successor.run_id)
    assert {:error, :instance_not_revoked} = Forfeit.forfeit_instance(ctx.instance.id, ctx.alice.id)

    assert {:ok, replay} = Forfeit.settle_instance(ctx.instance.id, 1, ctx.alice.id, false)
    assert replay["outcome"] == "replayed"
    assert replay["administrative_stops"] == 0
    assert run_row(successor.run_id).state == "running"
    assert claim_owner(ctx.instance.id, ctx.worktree) == Ecto.UUID.dump!(successor.run_id)
    assert admin_stop_count(successor.run_id) == 0
  end

  test "forfeiture is not WaitStopped: switch completion, stop proof, and release replay reject it",
       ctx do
    run = writer_run(ctx, %{task_id: ctx.task})
    claim_before = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    proof = Map.merge(claim_before.owner_fence, %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"})

    assert {:ok, %{switch_id: switch_id}} =
             Switches.initiate(ctx.task, user_credential(ctx.alice), %{
               from_run_id: run.run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    assert :ok = Accounts.revoke_instance(ctx.instance.id, ctx.alice.id)
    assert run_row(run.run_id).state == "forfeited"
    assert admin_stop_count(run.run_id) == 1
    refute RunStops.stopped?(run.run_id)
    assert Repo.exists?(from(s in "run_admin_stops", where: s.run_id == type(^run.run_id, :binary_id)))
    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run.run_id, :binary_id)))
    refute RunStops.stopped?(run.run_id, "launch-" <> run.run_id)

    cleared_claim = WriterLock.fetch(ctx.instance.id, ctx.worktree)

    assert Map.take(cleared_claim, [
             :owner_run_id,
             :owner_fence,
             :active_switch_id,
             :fenced_until_stop_of_run_id
           ]) == %{
             owner_run_id: nil,
             owner_fence: nil,
             active_switch_id: nil,
             fenced_until_stop_of_run_id: nil
           }

    completion = %{
      "schema_version" => "symmetry.v2.switch_completion",
      "switch_id" => switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => run.run_id,
      "outcome" => "completed",
      "stop_proof" => proof,
      "fidelity" => %{
        "converted" => true,
        "installed" => true,
        "loaded" => true,
        "resumed" => nil,
        "seeded_target_session_id" => "target-session-0048c",
        "losses" => %{
          "encrypted_thinking_stripped" => 0,
          "role_flattened" => 0,
          "aborted_partial_tool" => 0,
          "truncated_tool_output" => 0,
          "fallback_constructed_context" => 0
        }
      }
    }

    assert {:error, :credential_revoked} =
             Switches.complete(switch_id, instance_credential(ctx.instance), completion)

    # Isolate the no-WaitStopped rule from credential revocation: the forfeited claim
    # and pending handoff still cannot be satisfied by an OS proof or forged stop proof.
    Repo.update_all(
      from(i in "instances", where: i.id == type(^ctx.instance.id, :binary_id)),
      set: [revoked_at: nil]
    )

    assert {:error, :stop_not_proven} =
             Switches.complete(switch_id, instance_credential(ctx.instance), completion)

    assert handoff_state(switch_id) == "pending"

    stop_receipt = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => run.run_id,
      "stop_proof" => proof,
      "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}
    }

    assert {:error, :ownership_lost} =
             Runs.record_stop_proof(switch_id, stop_receipt, instance_credential(ctx.instance))

    assert handoff_state(switch_id) == "pending"
    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run.run_id, :binary_id)))

    release_attrs =
      Map.merge(claim_before.owner_fence, %{
        "run_id" => run.run_id,
        "owner_run_id" => run.run_id,
        "stop_proof" => proof
      })

    assert {:error, :worktree_claim_not_owned} =
             WriterLock.release!(ctx.worktree, instance_credential(ctx.instance), release_attrs)

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == nil
    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run.run_id, :binary_id)))

    assert {:error, :run_not_active} =
             WriterLock.acquire!(
               ctx.worktree,
               instance_credential(ctx.instance),
               Map.merge(claim_before.owner_fence, %{
                 "run_id" => run.run_id,
                 "claim_id" => run.claim_id,
                 "generation" => 1,
                 "runtime_epoch" => 0
               })
             )

    refute Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and
                   e.target_agent_profile == "claude_code" and e.disposition == "wake"
             )
           )
  end

  test "forfeit clears a switch fence left after real stop proof while preserving the stop and terminal",
       ctx do
    run = writer_run(ctx, %{task_id: ctx.task})
    claim = WriterLock.fetch(ctx.instance.id, ctx.worktree)

    proof =
      Map.merge(claim.owner_fence, %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object"
      })

    assert {:ok, %{switch_id: switch_id}} =
             Switches.initiate(ctx.task, user_credential(ctx.alice), %{
               from_run_id: run.run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => run.run_id,
      "stop_proof" => proof,
      "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}
    }

    assert {:ok, {:accepted, _}} =
             Runs.record_stop_proof(switch_id, stop_body, instance_credential(ctx.instance))

    assert run_row(run.run_id).state == "stopped"
    assert run_row(run.run_id).terminal == "switch-stop-" <> switch_id
    assert request_state(run.request_id) == "done"

    mid_claim = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert mid_claim.owner_run_id == nil
    assert mid_claim.owner_fence == nil
    assert mid_claim.fenced_until_stop_of_run_id == nil
    assert mid_claim.active_switch_id == switch_id

    select_stops = fn ->
      Repo.all(
        from(s in "run_stops",
          where: s.run_id == type(^run.run_id, :binary_id),
          select: %{launch_id: s.launch_id, proof_sha256: s.proof_sha256, accepted_at: s.accepted_at}
        )
      )
    end

    stops_before = select_stops.()
    terminal_before = run_row(run.run_id)

    assert :ok = Accounts.revoke_instance(ctx.instance.id, ctx.alice.id)
    assert run_row(run.run_id) == terminal_before
    assert select_stops.() == stops_before
    assert admin_stop_count(run.run_id) == 0

    cleared = WriterLock.fetch(ctx.instance.id, ctx.worktree)

    assert Map.take(cleared, [
             :owner_run_id,
             :owner_fence,
             :active_switch_id,
             :fenced_until_stop_of_run_id
           ]) == %{
             owner_run_id: nil,
             owner_fence: nil,
             active_switch_id: nil,
             fenced_until_stop_of_run_id: nil
           }

    readback = readback!(ctx.instance.id)
    assert [forfeit] = readback["forfeits"]
    assert forfeit["forfeited_runs"] == 0
    assert forfeit["administrative_stops"] == 0
    assert forfeit["preserved_terminals"] == 1
    assert readback["live_run_ids"] == []
    assert readback["occupied_worktrees"] == []

    Repo.update_all(
      from(i in "instances", where: i.id == type(^ctx.instance.id, :binary_id)),
      set: [revoked_at: nil]
    )

    completion = %{
      "schema_version" => "symmetry.v2.switch_completion",
      "switch_id" => switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => run.run_id,
      "outcome" => "completed",
      "stop_proof" => proof,
      "fidelity" => %{
        "converted" => true,
        "installed" => true,
        "loaded" => true,
        "resumed" => nil,
        "seeded_target_session_id" => "target-session-0048c-stopped",
        "losses" => %{
          "encrypted_thinking_stripped" => 0,
          "role_flattened" => 0,
          "aborted_partial_tool" => 0,
          "truncated_tool_output" => 0,
          "fallback_constructed_context" => 0
        }
      }
    }

    assert {:error, :switch_fence_lost} =
             Switches.complete(switch_id, instance_credential(ctx.instance), completion)

    assert handoff_state(switch_id) == "stop_proven"

    refute Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and
                   e.target_agent_profile == "claude_code" and e.disposition == "wake"
             )
           )
  end

  test "a stored pause target remains blocked after forfeit because Forfeit is not physical stop proof",
       ctx do
    run = writer_run(ctx, %{task_id: ctx.task})
    launch_id = "launch-" <> run.run_id

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^ctx.task, :binary_id)),
      set: [
        pausing_until_stop_of_run_id: Ecto.UUID.dump!(run.run_id),
        pausing_until_stop_of_launch_id: launch_id
      ]
    )

    assert :ok = Accounts.revoke_instance(ctx.instance.id, ctx.alice.id)

    stored =
      Repo.one!(
        from(t in "tasks",
          where: t.id == type(^ctx.task, :binary_id),
          select: %{
            pausing_until_stop_of_run_id: t.pausing_until_stop_of_run_id,
            pausing_until_stop_of_launch_id: t.pausing_until_stop_of_launch_id
          }
        )
      )

    task = %{stored | pausing_until_stop_of_run_id: Ecto.UUID.load!(stored.pausing_until_stop_of_run_id)}
    assert RunStops.pause_blocked?(task)
    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run.run_id, :binary_id)))
  end

  defp writer_run(ctx, attrs) do
    defaults = %{
      task_id: ctx.task,
      access_mode: "writer",
      expires_at: DateTime.shift(@fixed_base, second: @lease_ttl_seconds)
    }

    run = run(ctx.instance, ctx.alice, ctx.room, Map.merge(defaults, Map.new(attrs)))
    claim(ctx.instance, ctx.worktree, run)
    run
  end

  defp readonly_run(ctx, attrs) do
    run(ctx.instance, ctx.alice, ctx.room, Map.merge(%{task_id: ctx.task, access_mode: "readonly"}, Map.new(attrs)))
  end

  defp other_instance_writer(ctx) do
    other_user = user(%{"email" => "forfeit-other-#{System.unique_integer([:positive])}@example.com"})
    {instance, _token} = instance(other_user)
    worktree = worktree(instance)
    task = task(ctx.project_id, other_user, %{host_instance_id: instance.id, worktree_id: worktree})
    room = workroom(ctx.project_id, %{task_id: task})
    run = run(instance, other_user, room, %{task_id: task, access_mode: "writer"})
    claim(instance, worktree, run)
    %{instance: instance, worktree: worktree, task: task, room: room, run: run}
  end

  defp terminal_body(run, transition, state) do
    %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "generation" => run.generation,
      "claim_id" => run.claim_id,
      "transition_id" => transition,
      "state" => state,
      "runtime_epoch" => run.runtime_epoch
    }
  end

  defp readback!(instance_id) do
    assert {:ok, readback} = Forfeit.readback(instance_id)
    readback
  end

  defp run_row(run_id) do
    Repo.one!(
      from(r in "runs",
        where: r.id == type(^run_id, :binary_id),
        select: %{
          state: r.state,
          terminal: r.terminal_transition_id,
          terminal_body: r.terminal_body,
          terminal_digest: r.terminal_body_sha256,
          terminal_accepted_at: r.terminal_accepted_at,
          active_turn: r.active_turn_id
        }
      )
    )
  end

  defp run_state(run_id) do
    Repo.one!(from(r in "runs", where: r.id == type(^run_id, :binary_id), select: r.state))
  end

  defp request_state(request_id) do
    Repo.one!(from(e in "execution_requests", where: e.id == type(^request_id, :binary_id), select: e.state))
  end

  defp approval_status(approval_id) do
    Repo.one!(from(a in "approval_requests", where: a.id == type(^approval_id, :binary_id), select: a.status))
  end

  defp claim_owner(instance_id, worktree_id) do
    Repo.one!(
      from(c in "worktree_claims",
        where: c.instance_id == type(^instance_id, :binary_id) and c.worktree_id == type(^worktree_id, :binary_id),
        select: c.owner_run_id
      )
    )
  end

  defp task_binding(task_id) do
    Repo.one!(
      from(t in "tasks",
        where: t.id == type(^task_id, :binary_id),
        select: %{host_instance_id: t.host_instance_id, worktree_id: t.worktree_id}
      )
    )
  end

  defp admin_stop_count(run_id) do
    Repo.aggregate(from(s in "run_admin_stops", where: s.run_id == type(^run_id, :binary_id)), :count)
  end

  defp recovery_job(instance_id, revoke_epoch, declared_lost?) do
    Enum.any?(
      Repo.all(
        from(j in Oban.Job,
          where: j.worker == "SymmetryControl.Execution.ForfeitWorker",
          select: j.args
        )
      ),
      &(&1["instance_id"] == instance_id and &1["revoke_epoch"] == revoke_epoch and
          &1["declared_lost"] == declared_lost?)
    )
  end

  defp recovery_job_struct(instance_id, revoke_epoch) do
    Enum.find(
      Repo.all(from(j in Oban.Job, where: j.worker == "SymmetryControl.Execution.ForfeitWorker")),
      &(&1.args["instance_id"] == instance_id and &1.args["revoke_epoch"] == revoke_epoch)
    )
  end

  defp select_legacy(run_id) do
    Repo.all(
      from(s in "run_stops_legacy",
        where: s.run_id == type(^run_id, :binary_id),
        order_by: [asc: s.launch_id, asc: s.receipt_id, asc: s.source],
        select: %{
          launch_id: s.launch_id,
          receipt_id: s.receipt_id,
          source: s.source,
          worktree_id: s.worktree_id,
          fence: s.fence,
          stop_proof: s.stop_proof,
          release_digest: s.release_digest
        }
      )
    )
  end

  defp handoff_state(switch_id) do
    Repo.one!(
      from(h in "agent_switch_handoffs",
        where: h.switch_id == type(^switch_id, :binary_id),
        select: h.state
      )
    )
  end
end
