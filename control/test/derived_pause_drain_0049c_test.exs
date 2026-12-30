defmodule SymmetryControl.DerivedPauseDrain0049cTest do
  @moduledoc """
  Goal 0049c: derived pause, occupancy and drain predicates, history retirement
  boundary, and heartbeat reconciliation. All rows are committed on PostgreSQL
  18 through public production seams; assertions read the shared SQL views and
  the authority surfaces that consume them.
  """

  use SymmetryControl.AuthCase, async: false

  import Ecto.Query
  import SymmetryControl.AutomationFixtures
  import SymmetryControl.GraphFixtures
  import SymmetryControl.Occupancy0049bHelpers

  alias SymmetryControl.Accounts
  alias SymmetryControl.Clock
  alias SymmetryControl.Contracts
  alias SymmetryControl.Gdd
  alias SymmetryControl.Predicates
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Worktrees
  alias SymmetryControl.Worktrees.RunStops
  alias SymmetryControl.Worktrees.WriterLock

  setup do
    :ok = SymmetryControl.StoreTestSupport.reset_store!()
    on_exit(fn -> Clock.clear_test_time() end)
    :ok
  end

  defp bound_task!(ctx, attrs \\ %{}) do
    bundle_id = bundle_revision()
    %{task: task_id, room: room_id} = create_task!(ctx, Map.put_new(attrs, :execution_mode, "gdd"))

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task_id, :binary_id)),
      set: [
        active_bundle_revision_id: UUID.dump!(bundle_id),
        check_policy_sha256: Gdd.Intents.default_check_policy_sha256()
      ]
    )

    bind_task!(ctx, task_id)
    %{task_id: task_id, room_id: room_id, bundle_id: bundle_id}
  end

  defp admit_writer!(ctx, task_id, room_id, opts \\ []) do
    request_id =
      Admission.insert_request!(%{
        workroom_id: room_id,
        task_id: task_id,
        kind: Keyword.get(opts, :kind, "gdd_stage"),
        stage: Keyword.get(opts, :stage, "implement"),
        disposition: Keyword.get(opts, :disposition, "stage"),
        access_mode: "writer",
        target_agent_profile: "codex",
        cause_event_seq: Keyword.get(opts, :cause_event_seq, System.unique_integer([:positive])),
        epoch_id: 0,
        state: "pending"
      })

    claim_id = uuid7()

    assert {:ok, admitted} =
             Admission.admit_next(room_id, instance_credential(ctx.alice_instance), %{
               request_id: request_id,
               claim_id: claim_id,
               local_worktree_id: ctx.local_worktree_id
             })

    assert admitted["run_id"] |> run_row() |> Map.fetch!(:admission_worktree_id) == ctx.worktree_id

    %{
      run_id: admitted["run_id"],
      claim_id: claim_id,
      run_token: admitted["run_token"],
      task_id: task_id,
      room_id: room_id,
      local_worktree_id: ctx.local_worktree_id
    }
  end

  defp release_body(ctx, writer) do
    %{
      "schema_version" => "symmetry.v2.worktree_release",
      "local_worktree_id" => ctx.local_worktree_id,
      "stop_proof" => %{
        "run_id" => writer.run_id,
        "claim_id" => writer.claim_id,
        "os_mechanism" => "linux_process_group",
        "wait_stopped" => true
      }
    }
  end

  defp stop_writer!(ctx, writer) do
    assert {:ok, %{outcome: "released"}} =
             Worktrees.release(release_body(ctx, writer), instance_credential(ctx.alice_instance))
  end

  defp settle_writer!(ctx, writer, state) do
    transition_id = "term-" <> Ecto.UUID.generate()

    assert {:ok, {:accepted, _}} =
             Runs.settle_terminal(
               writer.run_id,
               transition_id,
               %{
                 "schema_version" => "symmetry.v2.terminal_transition",
                 "transition_id" => transition_id,
                 "claim_id" => writer.claim_id,
                 "state" => state,
                 "outcome" => %{"exit_code" => 0}
               },
               instance_credential(ctx.alice_instance)
             )
  end

  defp pause!(ctx, task_id, expected_driver, expected_mode) do
    assert {:ok, receipt} =
             Driver.pause_take_over(task_id, user_credential(ctx.alice), %{
               expected_driver_revision: expected_driver,
               expected_mode_generation: expected_mode
             })

    receipt
  end

  defp resume!(ctx, task_id, expected_driver, expected_mode) do
    Gdd.resume_gdd(task_id, user_credential(ctx.alice), %{
      expected_driver_revision: expected_driver,
      expected_mode_generation: expected_mode
    })
  end

  defp prelaunch_transition_id(run_id) do
    "prelaunch-" <>
      (:sha256 |> :crypto.hash(run_id) |> Base.encode16(case: :lower) |> binary_part(0, 32))
  end

  defp switch_completion_body(switch_id, proof) do
    %{
      "schema_version" => "symmetry.v2.switch_completion",
      "switch_id" => switch_id,
      "outcome" => "completed",
      "stop_proof" => proof,
      "fidelity" => %{
        "converted" => true,
        "installed" => true,
        "loaded" => true,
        "resumed" => nil,
        "seeded_target_session_id" => "target-session-0049c",
        "losses" => %{
          "encrypted_thinking_stripped" => 0,
          "role_flattened" => 0,
          "aborted_partial_tool" => 0,
          "truncated_tool_output" => 0,
          "fallback_constructed_context" => 0
        }
      }
    }
  end

  defp switch_stop_receipt(switch_id, proof) do
    %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => switch_id,
      "stop_proof" => proof,
      "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}
    }
  end

  defp handoff_state(switch_id) do
    Repo.one!(
      from(h in "agent_switch_handoffs",
        where: h.switch_id == type(^switch_id, :binary_id),
        select: h.state
      )
    )
  end

  test "derived pause is satisfied only by the current writer's real stop, and resume requires no live writer or effects" do
    ctx = world()
    %{task_id: task_id, room_id: room_id} = bound_task!(ctx)
    writer = admit_writer!(ctx, task_id, room_id)

    refute Predicates.pause_satisfied?(task_id)
    assert Predicates.occupied?(ctx.alice_instance.id, ctx.worktree_id)
    assert [%{task_id: ^task_id, run_id: run_id}] = Predicates.pausing_tasks()
    assert run_id == writer.run_id

    receipt = pause!(ctx, task_id, 1, 1)
    assert receipt.pausing == true
    assert receipt.mode_generation == 2
    assert receipt.driver_revision == 2

    assert {:error, :unproven_stop} = resume!(ctx, task_id, 2, 2)

    stop_writer!(ctx, writer)
    assert Predicates.pause_satisfied?(task_id)
    refute Predicates.occupied?(ctx.alice_instance.id, ctx.worktree_id)
    # The Run is stopping with a live lease until terminal settlement; stop is not
    # terminal settlement and a live writer still blocks resume.
    assert {:error, :unproven_stop} = resume!(ctx, task_id, 2, 2)

    settle_writer!(ctx, writer, "stopped")
    assert {:ok, resumed} = resume!(ctx, task_id, 2, 2)
    assert resumed.mode_generation == 3

    # A second writer of the same Task over time is not satisfied by the older Run's
    # accepted stop fact. Derived pause names the successor, not any stored target.
    successor = admit_writer!(ctx, task_id, room_id)
    refute Predicates.pause_satisfied?(task_id)
    assert [%{task_id: ^task_id, run_id: successor_run}] = Predicates.pausing_tasks()
    assert successor_run == successor.run_id

    successor_pause = pause!(ctx, task_id, 3, 3)
    assert successor_pause.pausing == true
    assert {:error, :unproven_stop} = resume!(ctx, task_id, 4, 4)

    stop_writer!(ctx, successor)
    assert Predicates.pause_satisfied?(task_id)
    settle_writer!(ctx, successor, "stopped")
    assert {:ok, resumed_again} = resume!(ctx, task_id, 4, 4)
    assert resumed_again.mode_generation == 5

    # The pause target columns no longer exist in the Control schema.
    assert [] =
             Repo.query!(
               """
               SELECT column_name
                 FROM information_schema.columns
                WHERE table_schema = current_schema()
                  AND table_name = 'tasks'
                  AND column_name IN ('pausing_until_stop_of_run_id', 'pausing_until_stop_of_launch_id')
               """,
               []
             ).rows
  end

  test "pause after a real stop reaches the same derived result as pause before stop" do
    ctx = world()
    %{task_id: task_id, room_id: room_id} = bound_task!(ctx)
    writer = admit_writer!(ctx, task_id, room_id)

    stop_writer!(ctx, writer)
    assert Predicates.pause_satisfied?(task_id)

    # Pause after the stop fact is already present: no stored target is selected.
    receipt = pause!(ctx, task_id, 1, 1)
    assert receipt.pausing == false
    # Resume still requires the stopped writer to leave the live set.
    assert {:error, :unproven_stop} = resume!(ctx, task_id, 2, 2)

    settle_writer!(ctx, writer, "stopped")
    assert {:ok, _resumed} = resume!(ctx, task_id, 2, 2)
  end

  test "terminal End and Expire without Stop keep the derived pause barrier and occupancy" do
    ctx = world()
    %{task_id: task_id, room_id: room_id} = bound_task!(ctx)
    writer = admit_writer!(ctx, task_id, room_id)
    claim_before = claim_row(ctx.alice_instance.id, ctx.worktree_id)

    settle_writer!(ctx, writer, "failed")
    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^writer.run_id, :binary_id)))
    refute Predicates.live?(writer.run_id)
    refute Predicates.pause_satisfied?(task_id)
    assert Predicates.occupied?(ctx.alice_instance.id, ctx.worktree_id)
    assert claim_row(ctx.alice_instance.id, ctx.worktree_id).owner_run_id == writer.run_id
    assert claim_row(ctx.alice_instance.id, ctx.worktree_id) == claim_before

    assert Predicates.pausing_tasks() == [
             %{
               task_id: task_id,
               host_instance_id: ctx.alice_instance.id,
               run_id: writer.run_id,
               run_instance_id: ctx.alice_instance.id
             }
           ]

    refute Predicates.control_drained?()

    # Expire is also not Stop: it ends a second Run without clearing occupancy.
    expired_ctx = world()
    expired_task = bound_task!(expired_ctx)
    expired = admit_writer!(expired_ctx, expired_task.task_id, expired_task.room_id)
    now = DateTime.utc_now()
    Clock.put_test_time(now)

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^expired.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(now, second: -1_000)]
    )

    assert {:ok, :expired} = Runs.expire_run(expired.run_id)

    assert Repo.one!(
             from(r in "runs", where: r.id == type(^expired.run_id, :binary_id), select: r.terminal_transition_id)
           ) == "expire-" <> expired.run_id

    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^expired.run_id, :binary_id)))
    refute Predicates.pause_satisfied?(expired_task.task_id)
    assert Predicates.occupied?(expired_ctx.alice_instance.id, expired_ctx.worktree_id)
    refute Predicates.live?(expired.run_id)
  end

  test "Forfeit clears derived occupancy and pause without creating WaitStopped or switch proof" do
    ctx = world()
    %{task_id: task_id, room_id: room_id} = bound_task!(ctx)
    writer = admit_writer!(ctx, task_id, room_id)

    refute Predicates.pause_satisfied?(task_id)
    assert Predicates.occupied?(ctx.alice_instance.id, ctx.worktree_id)

    assert :ok = Accounts.revoke_instance(ctx.alice_instance.id, ctx.alice.id)

    assert Predicates.pause_satisfied?(task_id)
    assert Predicates.resume_allowed?(task_id)
    refute Predicates.occupied?(ctx.alice_instance.id, ctx.worktree_id)
    assert Predicates.pausing_tasks() == []
    assert Predicates.control_drained?()
    assert Repo.exists?(from(s in "run_admin_stops", where: s.run_id == type(^writer.run_id, :binary_id)))
    refute RunStops.stopped?(writer.run_id)
    refute RunStops.no_launch_stopped?(writer.run_id)
    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^writer.run_id, :binary_id)))
    refute Repo.exists?(from(s in "run_no_launch_stops", where: s.run_id == type(^writer.run_id, :binary_id)))
  end

  test "NoLaunchStop clears derived occupancy and pause without seeding release replay or a switch" do
    ctx = world()
    %{task_id: task_id, room_id: room_id} = bound_task!(ctx)
    writer = admit_writer!(ctx, task_id, room_id)
    refute Predicates.pause_satisfied?(task_id)
    transition_id = prelaunch_transition_id(writer.run_id)

    assert {:ok, {:accepted, _}} =
             Runs.settle_terminal(
               writer.run_id,
               transition_id,
               %{
                 "schema_version" => "symmetry.v2.terminal_transition",
                 "transition_id" => transition_id,
                 "claim_id" => writer.claim_id,
                 "state" => "failed",
                 "outcome" => %{"exit_code" => 0}
               },
               instance_credential(ctx.alice_instance)
             )

    assert {:ok, %{released: true, replayed: false}} =
             WriterLock.no_launch_stop!(
               ctx.worktree_id,
               instance_credential(ctx.alice_instance),
               %{
                 "schema_version" => "symmetry.v2.no_launch_stop",
                 "local_worktree_id" => ctx.local_worktree_id,
                 "run_id" => writer.run_id,
                 "claim_id" => writer.claim_id
               }
             )

    assert Predicates.pause_satisfied?(task_id)
    assert Predicates.resume_allowed?(task_id)
    refute Predicates.occupied?(ctx.alice_instance.id, ctx.worktree_id)
    assert claim_row(ctx.alice_instance.id, ctx.worktree_id).owner_run_id == nil
    assert RunStops.no_launch_stopped?(writer.run_id)
    refute RunStops.stopped?(writer.run_id)
    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^writer.run_id, :binary_id)))
    assert Repo.exists?(from(s in "run_no_launch_stops", where: s.run_id == type(^writer.run_id, :binary_id)))

    assert {:error, :worktree_claim_not_found} =
             Worktrees.release(release_body(ctx, writer), instance_credential(ctx.alice_instance))

    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^writer.run_id, :binary_id)))
    before_handoffs = Repo.aggregate(from(h in "agent_switch_handoffs"), :count)

    assert {:error, :run_not_active} =
             Switches.initiate(task_id, user_credential(ctx.alice), %{
               from_run_id: writer.run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    assert Repo.aggregate(from(h in "agent_switch_handoffs"), :count) == before_handoffs
  end

  test "Forfeit never satisfies switch I4 or release replay for its forfeited writer" do
    ctx = world()
    %{task_id: task_id, room_id: room_id} = bound_task!(ctx)
    writer = admit_writer!(ctx, task_id, room_id)

    assert {:ok, %{switch_id: switch_id}} =
             Switches.initiate(task_id, user_credential(ctx.alice), %{
               from_run_id: writer.run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    assert :ok = Accounts.revoke_instance(ctx.alice_instance.id, ctx.alice.id)
    assert run_row(writer.run_id).state == "forfeited"
    assert Repo.exists?(from(a in "run_admin_stops", where: a.run_id == type(^writer.run_id, :binary_id)))
    refute RunStops.stopped?(writer.run_id)
    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^writer.run_id, :binary_id)))
    claim = claim_row(ctx.alice_instance.id, ctx.worktree_id)
    assert claim.owner_run_id == nil
    assert claim.owner_fence == nil
    assert claim.active_switch_id == nil
    assert claim.fenced_until_stop_of_run_id == nil
    proof = release_body(ctx, writer)["stop_proof"]

    assert {:error, :credential_revoked} =
             Switches.complete(
               switch_id,
               instance_credential(ctx.alice_instance),
               switch_completion_body(switch_id, proof)
             )

    Repo.update_all(
      from(i in "instances", where: i.id == type(^ctx.alice_instance.id, :binary_id)),
      set: [revoked_at: nil]
    )

    assert {:error, :stop_not_proven} =
             Switches.complete(
               switch_id,
               instance_credential(ctx.alice_instance),
               switch_completion_body(switch_id, proof)
             )

    assert {:error, :ownership_lost} =
             Runs.record_stop_proof(
               switch_id,
               switch_stop_receipt(switch_id, proof),
               instance_credential(ctx.alice_instance)
             )

    assert handoff_state(switch_id) == "pending"

    assert {:error, :worktree_claim_not_found} =
             Worktrees.release(release_body(ctx, writer), instance_credential(ctx.alice_instance))

    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^writer.run_id, :binary_id)))
    refute RunStops.stopped?(writer.run_id)
  end

  test "the five shared SQL views agree with Predicates and Gdd authority" do
    ctx = world()
    %{task_id: task_id, room_id: room_id, bundle_id: bundle_id} = bound_task!(ctx)
    writer = admit_writer!(ctx, task_id, room_id)

    live_sql =
      Repo.query!("SELECT run_id::text FROM protocol_live_runs WHERE run_id = $1::uuid", [UUID.dump!(writer.run_id)]).rows

    assert live_sql == [[writer.run_id]]

    occupied_sql =
      Repo.query!(
        "SELECT instance_id::text, worktree_id::text, owner_run_id::text FROM protocol_occupied_worktrees WHERE owner_run_id = $1::uuid",
        [UUID.dump!(writer.run_id)]
      ).rows

    assert occupied_sql == [[ctx.alice_instance.id, ctx.worktree_id, writer.run_id]]

    pause_sql =
      Repo.query!("SELECT task_id::text FROM protocol_pause_satisfied_tasks WHERE task_id = $1::uuid", [
        UUID.dump!(task_id)
      ]).rows

    assert pause_sql == []

    resume_sql =
      Repo.query!("SELECT task_id::text FROM protocol_resume_allowed_tasks WHERE task_id = $1::uuid", [
        UUID.dump!(task_id)
      ]).rows

    assert resume_sql == []

    # A task with no writer but an unresolved GDD or PR effect is not resume_allowed.
    %{task: effect_task_id, room: effect_room_id} = create_task!(ctx, %{title: "effect task", execution_mode: "gdd"})
    effect_run = run(ctx.alice_instance, %{task_id: UUID.dump!(effect_task_id), access_mode: "readonly"})

    Repo.update_all(
      from(r in "runs", where: r.id == type(^effect_run.run_id, :binary_id)),
      set: [state: "succeeded"]
    )

    assert Predicates.pause_satisfied?(effect_task_id)
    assert Predicates.resume_allowed?(effect_task_id)

    assert Repo.query!("SELECT task_id::text FROM protocol_resume_allowed_tasks WHERE task_id = $1::uuid", [
             UUID.dump!(effect_task_id)
           ]).rows == [[effect_task_id]]

    intent_id = UUID.dump!(Ecto.UUID.generate())
    now = DateTime.utc_now()

    Repo.insert_all("gdd_stage_intents", [
      %{
        id: intent_id,
        task_id: UUID.dump!(effect_task_id),
        mode_generation: 1,
        stage: "review",
        subject_commit_oid: String.duplicate("c", 40),
        contract_rev: 1,
        check_policy_sha256: :binary.copy(<<7>>, 32),
        bundle_revision_id: UUID.dump!(bundle_id),
        admitted_instance_id: UUID.dump!(ctx.alice_instance.id),
        admitted_run_id: UUID.dump!(effect_run.run_id),
        action_key: "gdd:stage:review:0049c:#{Ecto.UUID.generate()}",
        state: "dispatch_admitted",
        inserted_at: now,
        updated_at: now
      }
    ])

    refute Predicates.resume_allowed?(effect_task_id)

    assert Repo.query!("SELECT task_id::text FROM protocol_resume_allowed_tasks WHERE task_id = $1::uuid", [
             UUID.dump!(effect_task_id)
           ]).rows == []

    assert Predicates.unresolved_effects?(effect_task_id)

    repo_id = repository(ctx.project_id, %{full_name: "acme/0049c", external_id: "repo-0049c"})

    Repo.insert_all("pr_review_requests", [
      %{
        id: UUID.dump!(Ecto.UUID.generate()),
        repository_id: UUID.dump!(repo_id),
        task_id: UUID.dump!(effect_task_id),
        provider: "github",
        pr_number: 49,
        base_oid: String.duplicate("d", 40),
        head_oid: String.duplicate("e", 40),
        is_draft: false,
        trigger_policy_rev: 1,
        semantic_key: "0049c-pr-1",
        action_key: "prreview:submit:0049c:1",
        mode_generation: 1,
        assigned_poster_instance_id: UUID.dump!(ctx.alice_instance.id),
        admitted_instance_id: UUID.dump!(ctx.alice_instance.id),
        state: "dispatch_admitted",
        runner_profile: "tool_free_api_v1",
        review_body: "0049c fixture.",
        reviewed_head_oid: String.duplicate("e", 40),
        inserted_at: now,
        updated_at: now
      }
    ])

    Repo.insert_all("worktree_relay_transfers", [
      %{
        id: UUID.dump!(Ecto.UUID.generate()),
        task_id: UUID.dump!(effect_task_id),
        workroom_id: UUID.dump!(effect_room_id),
        source_instance_id: UUID.dump!(ctx.alice_instance.id),
        source_worktree_id: UUID.dump!(ctx.worktree_id),
        target_instance_id: UUID.dump!(ctx.alice_instance.id),
        candidate_oid: String.duplicate("a", 40),
        file_manifest_sha256: String.duplicate("b", 64),
        state: "reserved",
        consented_by_user_id: UUID.dump!(ctx.alice.id),
        consented_at: now,
        expires_at: DateTime.shift(now, hour: 1),
        verified_target_worktree_id: UUID.dump!(ctx.worktree_id)
      }
    ])

    assert Repo.query!(
             "SELECT live_runs, occupied_worktrees, open_claims, pausing_tasks, active_switch_handoffs, active_relay_transfers, unsettled_gdd_intents, unsettled_pr_reviews, control_drained FROM protocol_drain_residuals"
           ).rows == [[1, 1, 1, 1, 0, 1, 1, 1, false]]

    assert Predicates.drain_residuals() == %{
             live_runs: 1,
             occupied_worktrees: 1,
             open_claims: 1,
             pausing_tasks: 1,
             active_switch_handoffs: 0,
             active_relay_transfers: 1,
             unsettled_gdd_intents: 1,
             unsettled_pr_reviews: 1,
             control_drained: false
           }

    Repo.update_all(from(g in "gdd_stage_intents", where: g.id == ^intent_id), set: [state: "succeeded"])

    Repo.update_all(
      from(t in "worktree_relay_transfers", where: t.task_id == type(^effect_task_id, :binary_id)),
      set: [state: "transferred"]
    )

    refute Predicates.resume_allowed?(effect_task_id)

    assert Repo.query!("SELECT task_id::text FROM protocol_resume_allowed_tasks WHERE task_id = $1::uuid", [
             UUID.dump!(effect_task_id)
           ]).rows == []

    Repo.update_all(from(p in "pr_review_requests", where: p.task_id == type(^effect_task_id, :binary_id)),
      set: [state: "aborted_before_send"]
    )

    assert Predicates.resume_allowed?(effect_task_id)

    # Live requires an active state and a live lease; expired active rows leave live.
    live_run = SymmetryControl.AuthFixtures.run(ctx.alice_instance)
    assert Predicates.live?(live_run.run_id)

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^live_run.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(now, hour: -1)]
    )

    refute Predicates.live?(live_run.run_id)

    assert Repo.query!("SELECT run_id::text FROM protocol_live_runs WHERE run_id = $1::uuid", [
             UUID.dump!(live_run.run_id)
           ]).rows == []

    residuals = Predicates.drain_residuals()
    assert residuals.live_runs == 1
    assert residuals.occupied_worktrees == 1
    assert residuals.open_claims == 1
    assert residuals.pausing_tasks == 1
    assert residuals.active_switch_handoffs == 0
    assert residuals.active_relay_transfers == 0
    assert residuals.unsettled_gdd_intents == 0
    assert residuals.unsettled_pr_reviews == 0
    refute residuals.control_drained
    refute Predicates.control_drained?()

    stop_writer!(ctx, writer)
    settle_writer!(ctx, writer, "stopped")
    assert Predicates.control_drained?()

    assert Predicates.drain_residuals() == %{
             live_runs: 0,
             occupied_worktrees: 0,
             open_claims: 0,
             pausing_tasks: 0,
             active_switch_handoffs: 0,
             active_relay_transfers: 0,
             unsettled_gdd_intents: 0,
             unsettled_pr_reviews: 0,
             control_drained: true
           }
  end

  test "heartbeat records typed reconcile requests on divergence, resolves on agreement, and never mutates claims or stop facts" do
    ctx = world()
    %{task_id: task_id, room_id: room_id} = bound_task!(ctx)
    writer = admit_writer!(ctx, task_id, room_id)
    claim_before = claim_row(ctx.alice_instance.id, ctx.worktree_id)
    instance_cred = instance_credential(ctx.alice_instance)

    ack = heartbeat!(ctx, instance_cred, "unclaimed", nil)
    assert_ack_schema!(ack)

    assert [
             %{
               local_worktree_id: local_id,
               reason: "control_occupied_daemon_unclaimed",
               authoritative_owner_run_id: owner,
               reported_owner_run_id: nil
             }
           ] = ack[:reconcile]

    assert local_id == ctx.local_worktree_id
    assert owner == writer.run_id

    assert open_reconcile(ctx) == %{
             reason: "control_occupied_daemon_unclaimed",
             authoritative: writer.run_id,
             reported: nil
           }

    # The report never clears, creates or stops anything.
    assert claim_row(ctx.alice_instance.id, ctx.worktree_id) == claim_before
    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^writer.run_id, :binary_id)))
    refute Predicates.pause_satisfied?(task_id)
    assert Predicates.occupied?(ctx.alice_instance.id, ctx.worktree_id)

    agreement = heartbeat!(ctx, instance_cred, "writer", writer.run_id)
    assert_ack_schema!(agreement)
    refute Map.has_key?(agreement, :reconcile)
    assert open_reconcile(ctx) == nil
    assert claim_row(ctx.alice_instance.id, ctx.worktree_id) == claim_before

    wrong_owner = Ecto.UUID.generate()
    mismatch = heartbeat!(ctx, instance_cred, "writer", wrong_owner)
    assert_ack_schema!(mismatch)

    assert [%{reason: "owner_mismatch", authoritative_owner_run_id: ^owner, reported_owner_run_id: ^wrong_owner}] =
             mismatch[:reconcile]

    assert owner == writer.run_id
    assert claim_row(ctx.alice_instance.id, ctx.worktree_id) == claim_before

    resolved = heartbeat!(ctx, instance_cred, "writer", writer.run_id)
    refute Map.has_key?(resolved, :reconcile)
    assert open_reconcile(ctx) == nil

    # Stop commits on Control while the daemon still holds the stopped local lock
    # and reports writer (pending local ACK). Heartbeat requests journal replay and
    # clears no Control or local state.
    stop_writer!(ctx, writer)
    assert Predicates.pause_satisfied?(task_id)
    refute Predicates.occupied?(ctx.alice_instance.id, ctx.worktree_id)
    stops_before = Repo.aggregate(from(s in "run_stops", where: s.run_id == type(^writer.run_id, :binary_id)), :count)

    pending_ack = heartbeat!(ctx, instance_cred, "writer", writer.run_id)
    assert_ack_schema!(pending_ack)

    assert [
             %{
               reason: "daemon_claimed_control_unoccupied",
               authoritative_owner_run_id: nil,
               reported_owner_run_id: ^owner
             }
           ] = pending_ack[:reconcile]

    assert owner == writer.run_id

    assert Repo.aggregate(from(s in "run_stops", where: s.run_id == type(^writer.run_id, :binary_id)), :count) ==
             stops_before

    assert claim_row(ctx.alice_instance.id, ctx.worktree_id).owner_run_id == nil

    final = heartbeat!(ctx, instance_cred, "unclaimed", nil)
    refute Map.has_key?(final, :reconcile)
    assert open_reconcile(ctx) == nil
  end

  test "heartbeat resolves reconcile requests for unreported worktrees once Control occupancy clears" do
    ctx = world()
    extra_local = sha256("worktree-extra-" <> Integer.to_string(System.unique_integer([:positive])))

    extra_worktree =
      register_worktree!(ctx.alice_instance, ctx.alice_instance_token, extra_local, "/srv/symmetry-0049c/extra")

    extra_ctx = Map.merge(ctx, %{local_worktree_id: extra_local, worktree_id: extra_worktree})
    %{task_id: task_id, room_id: room_id} = bound_task!(extra_ctx)
    writer = admit_writer!(extra_ctx, task_id, room_id)
    instance_cred = instance_credential(ctx.alice_instance)

    ack = heartbeat!(ctx, instance_cred, "unclaimed", nil)
    assert_ack_schema!(ack)

    assert [
             %{
               local_worktree_id: ^extra_local,
               reason: "control_occupied_daemon_unclaimed",
               authoritative_owner_run_id: owner,
               reported_owner_run_id: nil
             }
           ] = ack[:reconcile]

    assert owner == writer.run_id
    assert open_reconcile(ctx, extra_worktree)

    stop_writer!(extra_ctx, writer)
    resolved = heartbeat!(ctx, instance_cred, "unclaimed", nil)
    assert_ack_schema!(resolved)
    refute Map.has_key?(resolved, :reconcile)
    assert open_reconcile(ctx, extra_worktree) == nil
  end

  test "heartbeat caps reconcile ack entries at the contract limit" do
    ctx = world()
    now = DateTime.utc_now()
    instance_bin = UUID.dump!(ctx.alice_instance.id)

    rows =
      for index <- 1..65 do
        id = UUID.dump!(Ecto.UUID.generate())
        local = sha256("reconcile-cap-#{index}-" <> Integer.to_string(System.unique_integer([:positive])))

        %{
          id: id,
          instance_id: instance_bin,
          git_dir_fs_id: "git-#{local}",
          toplevel_fs_id: "top-#{local}",
          git_common_dir_fs_id: "common-#{local}",
          local_worktree_id: local,
          inserted_at: now,
          updated_at: now
        }
      end

    Repo.insert_all("worktrees", rows)

    worktrees =
      Enum.map(rows, fn row ->
        %{
          "local_worktree_id" => row.local_worktree_id,
          "claim" => %{"state" => "writer", "owner_run_id" => Ecto.UUID.generate()},
          "read_only" => %{"head" => String.duplicate("a", 40), "dirty" => false, "changed_paths" => 0}
        }
      end)

    body = heartbeat_body(ctx, worktrees)
    assert {:ok, ack} = Worktrees.heartbeat(body, instance_credential(ctx.alice_instance))
    assert length(ack[:reconcile]) == 64
    assert_ack_schema!(ack)

    assert Repo.aggregate(
             from(q in "worktree_reconcile_requests",
               where:
                 q.instance_id == type(^ctx.alice_instance.id, :binary_id) and
                   is_nil(q.resolved_at)
             ),
             :count
           ) == 65
  end

  defp heartbeat!(ctx, credential, state, owner_run_id) do
    claim =
      if state == "writer" do
        %{"state" => "writer", "owner_run_id" => owner_run_id}
      else
        %{"state" => "unclaimed", "owner_run_id" => nil}
      end

    worktrees = [
      %{
        "local_worktree_id" => ctx.local_worktree_id,
        "claim" => claim,
        "read_only" => %{
          "head" => String.duplicate("a", 40),
          "dirty" => false,
          "changed_paths" => 0
        }
      }
    ]

    body = heartbeat_body(ctx, worktrees)
    assert {:ok, _} = Contracts.decode(:worktree_heartbeat, Jason.encode!(body))
    assert {:ok, ack} = Worktrees.heartbeat(body, credential)
    ack
  end

  defp heartbeat_body(ctx, worktrees) do
    body = %{
      "schema_version" => "symmetry.v2.worktree_heartbeat",
      "instance_id" => ctx.alice_instance.id,
      "generated_at" => DateTime.to_iso8601(DateTime.utc_now()),
      "worktrees" => worktrees,
      "harnesses" => [],
      "harness" => %{
        "drift" => %{
          "missing" => [],
          "modified" => [],
          "untracked" => [],
          "pending_approval" => [],
          "merge_required" => []
        },
        "pending_merge_proposals" => 0
      }
    }

    body
  end

  defp assert_ack_schema!(ack) do
    payload = Map.put(ack, "schema_version", "symmetry.v2.worktree_heartbeat_ack")
    assert {:ok, _} = Contracts.decode(:worktree_heartbeat_ack, Jason.encode!(payload))
  end

  defp open_reconcile(ctx, worktree_id \\ nil) do
    target_worktree = worktree_id || ctx.worktree_id

    from(q in "worktree_reconcile_requests",
      where:
        q.instance_id == type(^ctx.alice_instance.id, :binary_id) and
          q.worktree_id == type(^target_worktree, :binary_id) and
          is_nil(q.resolved_at),
      select: %{
        reason: q.reason,
        authoritative: q.authoritative_owner_run_id,
        reported: q.reported_owner_run_id
      }
    )
    |> Repo.one()
    |> case do
      nil -> nil
      row -> %{row | authoritative: UUID.string(row.authoritative), reported: UUID.string(row.reported)}
    end
  end
end
