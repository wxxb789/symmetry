defmodule SymmetryControl.Workrooms.DriverStageIntentsTest do
  @moduledoc """
  Goal 0034d: executable driver-seat CAS, admission binding, and single-effect coverage.

  Cases drive the production `Workrooms.Driver`, `Workrooms.Command`, `Gdd.Intents`,
  `Worktrees.WriterLock`, and `Worktrees.RunStops` seams on PostgreSQL 18. Every case
  asserts persisted task, intent, claim, stop, and execution-request rows plus one
  counting external-effect fixture, never diagnostic text.
  """

  use SymmetryControl.DataCase, async: false
  use ExUnitProperties

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Gdd
  alias SymmetryControl.Gdd.Intents
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Worktrees.RunStops
  alias SymmetryControl.Worktrees.WriterLock

  @subject "0123456789abcdef0123456789abcdef01234567"
  @other_subject "89abcdef0123456789abcdef0123456789abcdef"
  @policy :binary.copy(<<9>>, 32)
  @local_worktree_id "wt-goal-0034d"
  @proof %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}

  setup do
    alice = user(%{"email" => "alice@example.com"})
    bob = user(%{"email" => "bob@example.com"})
    carol = user(%{"email" => "carol@example.com"})
    project = project()
    {instance, _token} = instance(alice)
    {spare_instance, _spare_token} = instance(alice)
    task = task(project, alice, %{execution_mode: "gdd", mode_generation: 1})
    worktree_id = worktree(instance, %{local_worktree_id: @local_worktree_id})
    bundle_id = bundle_revision()

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task, :binary_id)),
      set: [
        check_policy_sha256: @policy,
        active_bundle_revision_id: Ecto.UUID.dump!(bundle_id),
        worktree_id: Ecto.UUID.dump!(worktree_id),
        host_instance_id: Ecto.UUID.dump!(instance.id)
      ]
    )

    room = workroom(project, %{task_id: task})

    %{
      alice: alice,
      bob: bob,
      carol: carol,
      project: project,
      instance: instance,
      spare_instance: spare_instance,
      task: task,
      worktree_id: worktree_id,
      room: room,
      bundle_id: bundle_id
    }
  end

  test "take driver requires the current seat pair and every successful transfer advances the revision", ctx do
    assert driver_state(ctx) == {ctx.alice.id, 1, 1, "gdd"}

    assert {:ok, first} =
             Driver.take_driver(ctx.task, user_credential(ctx.bob), %{
               expected_driver_user_id: ctx.alice.id,
               expected_driver_revision: 1
             })

    assert first.driver_revision == 2
    assert first.event["payload"]["previous_driver_user_id"] == ctx.alice.id
    assert first.event["payload"]["driver_user_id"] == ctx.bob.id

    # Must-fail: a stale revision and a stale seat holder both leave the revision unchanged.
    assert {:error, :driver_revision_mismatch} =
             Driver.take_driver(ctx.task, user_credential(ctx.alice), %{
               expected_driver_user_id: ctx.alice.id,
               expected_driver_revision: 1
             })

    assert {:error, :driver_revision_mismatch} =
             Driver.take_driver(ctx.task, user_credential(ctx.carol), %{
               expected_driver_user_id: ctx.alice.id,
               expected_driver_revision: 2
             })

    assert driver_state(ctx) == {ctx.bob.id, 2, 1, "gdd"}
    assert Enum.map(driver_events(ctx), & &1["driver_revision"]) == [2]

    # Same-holder retry is a natural replay: no revision change and no second receipt.
    assert {:ok, replay} =
             Driver.take_driver(ctx.task, user_credential(ctx.bob), %{
               expected_driver_user_id: ctx.bob.id,
               expected_driver_revision: 2
             })

    assert replay.replayed == true
    assert replay.driver_revision == 2
    assert replay.event == nil
    assert driver_state(ctx) == {ctx.bob.id, 2, 1, "gdd"}
    assert Enum.map(driver_events(ctx), & &1["driver_revision"]) == [2]

    assert {:ok, second} =
             Driver.take_driver(ctx.task, user_credential(ctx.carol), %{
               expected_driver_user_id: ctx.bob.id,
               expected_driver_revision: 2
             })

    assert second.driver_revision == 3
    assert driver_state(ctx) == {ctx.carol.id, 3, 1, "gdd"}
    assert Enum.map(driver_events(ctx), & &1["driver_revision"]) == [2, 3]
  end

  test "pause and take over requires the current revision and generation, and resume continues the revision chain", ctx do
    assert {:error, :driver_revision_mismatch} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 0,
               expected_mode_generation: 1
             })

    assert {:error, :mode_generation_mismatch} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 1,
               expected_mode_generation: 2
             })

    assert driver_state(ctx) == {ctx.alice.id, 1, 1, "gdd"}
    assert driver_events(ctx) == []

    client_command_id = "pause-takeover-#{System.unique_integer([:positive])}"

    takeover_attrs = %{
      expected_driver_revision: 1,
      expected_mode_generation: 1,
      client_command_id: client_command_id
    }

    assert {:ok, takeover} = Driver.pause_take_over(ctx.task, user_credential(ctx.bob), takeover_attrs)
    assert takeover.driver_revision == 2
    assert takeover.mode_generation == 2
    assert takeover.pausing == false
    assert driver_state(ctx) == {ctx.bob.id, 2, 2, "interactive"}

    assert {:ok, takeover_replay} = Driver.pause_take_over(ctx.task, user_credential(ctx.bob), takeover_attrs)
    assert takeover_replay.replayed == true
    assert takeover_replay.driver_revision == 2
    assert takeover_replay.mode_generation == 2
    assert takeover_replay.fenced_effects == takeover.fenced_effects
    assert driver_state(ctx) == {ctx.bob.id, 2, 2, "interactive"}

    assert {:ok, resumed} =
             Gdd.resume_gdd(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })

    assert resumed.driver_revision == 3
    assert resumed.mode_generation == 3
    assert resumed.first_stage == "implement"
    assert driver_state(ctx) == {ctx.bob.id, 3, 3, "gdd"}

    assert Repo.one!(
             from(e in "execution_requests",
               where:
                 e.id == type(^resumed.execution_request_id, :binary_id) and
                   e.stage == "implement" and e.state == "pending",
               select: count(e.id)
             )
           ) == 1

    assert Enum.map(driver_events(ctx), & &1["driver_revision"]) == [2, 3]
    assert Enum.map(driver_events(ctx), & &1["mode_generation"]) == [2, 3]
    assert Enum.map(driver_events(ctx), & &1["execution_mode"]) == ["interactive", "gdd"]
  end

  test "viewing the room and posting presence never changes ownership", ctx do
    before = driver_state(ctx)

    assert {:ok, projection} = Query.room_state_projection(ctx.room)
    assert projection["driver"]["user_id"] == ctx.alice.id
    assert projection["driver"]["revision"] == 1

    assert {:ok, _message} =
             Messages.post_message(ctx.room, user_credential(ctx.bob), %{
               body: "watching, not driving",
               client_msg_id: "view-0034d"
             })

    assert {:ok, after_view} = Query.room_state_projection(ctx.room)
    assert after_view["driver"] == projection["driver"]
    assert Intents.for_task(ctx.task) == []
    assert driver_state(ctx) == before
    assert driver_events(ctx) == []
  end

  test "admission binds the stored tuple and canonical action key", ctx do
    assert {:ok, intent, :created} = create_intent(ctx, "review")

    assert intent.mode_generation == 1
    assert intent.contract_rev == 1
    assert intent.check_policy_sha256 == @policy
    assert intent.bundle_revision_id == ctx.bundle_id
    assert intent.subject_commit_oid == @subject
    assert intent.action_key == canonical_action_key(ctx, "review", @subject, 1)

    # A caller-supplied key that is not the server-derived canonical key is rejected.
    assert {:error, :action_key_mismatch} =
             ctx
             |> intent_attrs("review", @subject)
             |> Map.put(:action_key, "gdd:stage:review:deadbeef")
             |> Gdd.create_intent(instance_credential(ctx.instance))

    # Exact rebinding replays; a different subject under the same generation is frozen out.
    assert {:ok, replayed, :replayed} = create_intent(ctx, "review")
    assert replayed.id == intent.id
    assert {:error, :subject_frozen} = create_intent(ctx, "review", subject: @other_subject)

    matching_run = stage_run(ctx, "gdd_stage", "review")
    wrong_subject_run = stage_run(ctx, "gdd_stage", "review", subject: @other_subject)
    wrong_bundle_run = stage_run(ctx, "gdd_stage", "review")

    Repo.update_all(from(r in "runs", where: r.id == type(^wrong_bundle_run.run_id, :binary_id)),
      set: [bundle_revision_id: nil]
    )

    assert {:error, :ownership_lost} = admit(intent, ctx.instance.id, wrong_subject_run)
    assert {:error, :ownership_lost} = admit(intent, ctx.instance.id, wrong_bundle_run)
    assert intent_state(intent) == {"pending", nil, nil}

    assert {:ok, admitted, :admitted} = admit(intent, ctx.instance.id, matching_run, fence: fence(matching_run))
    assert admitted.id == intent.id
    assert intent_state(intent) == {"dispatch_admitted", ctx.instance.id, matching_run.run_id}

    assert {:ok, same, :replay_readback_only} =
             admit(intent, ctx.instance.id, matching_run, fence: fence(matching_run))

    assert same.id == intent.id
    assert intent_state(intent) == {"dispatch_admitted", ctx.instance.id, matching_run.run_id}

    second_run = stage_run(ctx, "gdd_stage", "review")
    assert {:error, :ownership_lost} = admit(intent, ctx.instance.id, second_run)
    assert intent_state(intent) == {"dispatch_admitted", ctx.instance.id, matching_run.run_id}
  end

  test "takeover before admission supersedes pending work and after admission cannot cancel the admitted intent", ctx do
    pending = create_intent!(ctx, "review")
    gates_run = stage_run(ctx, "gate_check", "gates")
    admitted = create_intent!(ctx, "gates")

    assert {:ok, admitted_intent, :admitted} =
             admit(admitted, ctx.instance.id, gates_run, fence: fence(gates_run))

    assert admitted_intent.state == "dispatch_admitted"

    assert {:ok, takeover} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    assert takeover.mode_generation == 2
    assert intent_state(pending) == {"superseded", nil, nil}
    assert intent_state(admitted) == {"potentially_issued", ctx.instance.id, gates_run.run_id}
    assert Intents.unresolved?(ctx.task)

    # Superseded pending work can never be admitted.
    assert {:error, :not_pending} = admit(pending, ctx.instance.id, stage_run(ctx, "gdd_stage", "review"))

    # Resume stays blocked while the admitted effect is unresolved.
    assert {:error, :unresolved_intents} =
             Gdd.resume_gdd(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })

    # The admitted effect is not cancellable: destination readback still settles it.
    proof = %{"passed" => true, "outcome" => "passed", "verified_head_oid" => @subject}

    assert {:ok, reconciled, :accepted} =
             Gdd.reconcile_intent(admitted.id, ctx.instance.id, "already_issued", proof)

    assert reconciled.state == "already_issued"
    assert intent_state(admitted) == {"already_issued", ctx.instance.id, gates_run.run_id}

    assert {:ok, _replayed, :replayed} =
             Gdd.reconcile_intent(admitted.id, ctx.instance.id, "already_issued", proof)

    assert {:error, :unauthorized} =
             Gdd.reconcile_intent(admitted.id, ctx.spare_instance.id, "already_issued", proof)

    assert intent_state(admitted) == {"already_issued", ctx.instance.id, gates_run.run_id}
    refute Intents.unresolved?(ctx.task)

    assert {:ok, resumed} =
             Gdd.resume_gdd(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })

    assert resumed.mode_generation == 3
    assert resumed.driver_revision == 3
  end

  test "must-fail: stale driver commands and stale-generation admission issue no external effect", ctx do
    counter = :counters.new(1, [:atomics])
    pending = create_intent!(ctx, "review")

    assert {:error, :driver_revision_mismatch} =
             Driver.take_driver(ctx.task, user_credential(ctx.bob), %{
               expected_driver_user_id: ctx.alice.id,
               expected_driver_revision: 7
             })

    assert {:error, :mode_generation_mismatch} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 1,
               expected_mode_generation: 5
             })

    assert driver_state(ctx) == {ctx.alice.id, 1, 1, "gdd"}
    assert driver_events(ctx) == []

    assert {:ok, _takeover} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    assert intent_state(pending) == {"superseded", nil, nil}

    # The generation advances to a fresh GDD generation; the fenced intent stays stale.
    assert {:ok, resumed} =
             Gdd.resume_gdd(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })

    assert driver_state(ctx) == {ctx.bob.id, 3, 3, "gdd"}
    assert resumed.mode_generation == 3

    stale_run = stage_run(ctx, "gdd_stage", "review")
    assert {:error, :not_pending} = dispatch(pending, ctx.instance.id, stale_run, counter)
    assert :counters.get(counter, 1) == 0
    assert intent_state(pending) == {"superseded", nil, nil}
  end

  test "must-fail: an admitted intent never issues a second effect for another run or a retried receipt", ctx do
    counter = :counters.new(1, [:atomics])
    intent = create_intent!(ctx, "simplify")
    first_run = stage_run(ctx, "gdd_stage", "simplify")
    other_run = stage_run(ctx, "gdd_stage", "simplify")

    assert {:ok, _admitted, :admitted} =
             dispatch(intent, ctx.instance.id, first_run, counter, fence: fence(first_run))

    assert :counters.get(counter, 1) == 1
    assert intent_state(intent) == {"dispatch_admitted", ctx.instance.id, first_run.run_id}

    # Crash/retry: the same admitted run repeats as readback-only, never a second send.
    assert {:ok, _intent, :replay_readback_only} =
             dispatch(intent, ctx.instance.id, first_run, counter, fence: fence(first_run))

    assert :counters.get(counter, 1) == 1

    # Another live run of the same instance can never take the admitted intent over, even
    # when it presents its own valid run fence.
    assert {:error, :ownership_lost} =
             dispatch(intent, ctx.instance.id, other_run, counter, fence: fence(other_run))

    # The mandatory fence is not bypassed by a bare retry.
    assert {:error, :ownership_lost} = dispatch(intent, ctx.instance.id, first_run, counter)

    assert :counters.get(counter, 1) == 1
    assert intent_state(intent) == {"dispatch_admitted", ctx.instance.id, first_run.run_id}

    proof = %{"passed" => true, "outcome" => "passed", "verified_head_oid" => @subject}

    assert {:ok, _intent, :accepted} =
             Gdd.reconcile_intent(intent.id, ctx.instance.id, "already_issued", proof)

    assert {:ok, _intent, :replayed} =
             Gdd.reconcile_intent(intent.id, ctx.instance.id, "already_issued", proof)

    assert {:error, :not_reconcilable} =
             Gdd.reconcile_intent(intent.id, ctx.instance.id, "failed", %{"outcome" => "failed"})

    assert :counters.get(counter, 1) == 1
    assert intent_state(intent) == {"already_issued", ctx.instance.id, first_run.run_id}
  end

  @tag timeout: 240_000
  test "generated retry and readback sequences keep exactly one external effect per intent", ctx do
    check all(
            actions <-
              list_of(member_of([:retry, :fence_retry, :unfenced, :other_run, :found, :unknown]),
                min_length: 1,
                max_length: 6
              ),
            max_runs: 20
          ) do
      # Every generated case owns a fresh task so StreamData's shrink replays cannot
      # collide with an earlier case's canonical action key.
      wctx = fresh_task(ctx)
      counter = :counters.new(1, [:atomics])
      intent = create_intent!(wctx, "simplify")
      first_run = stage_run(wctx, "gdd_stage", "simplify")
      other_run = stage_run(wctx, "gdd_stage", "simplify")

      assert {:ok, _admitted, :admitted} =
               dispatch(intent, ctx.instance.id, first_run, counter, fence: fence(first_run))

      assert :counters.get(counter, 1) == 1

      proof = %{"passed" => true, "outcome" => "passed", "verified_head_oid" => @subject}

      settled? =
        Enum.reduce(actions, false, fn action, settled? ->
          case {action, settled?} do
            {:retry, false} ->
              assert {:ok, _intent, :replay_readback_only} =
                       dispatch(intent, ctx.instance.id, first_run, counter, fence: fence(first_run))

              false

            {:retry, true} ->
              assert {:error, :not_pending} =
                       dispatch(intent, ctx.instance.id, first_run, counter, fence: fence(first_run))

              true

            {:fence_retry, false} ->
              assert {:ok, _intent, :replay_readback_only} =
                       dispatch(intent, ctx.instance.id, first_run, counter, fence: fence(first_run))

              false

            {:fence_retry, true} ->
              assert {:error, :not_pending} =
                       dispatch(intent, ctx.instance.id, first_run, counter, fence: fence(first_run))

              true

            {:unfenced, false} ->
              assert {:error, :ownership_lost} = dispatch(intent, ctx.instance.id, first_run, counter)
              false

            {:unfenced, true} ->
              assert {:error, :not_pending} = dispatch(intent, ctx.instance.id, first_run, counter)
              true

            {:other_run, false} ->
              assert {:error, :ownership_lost} =
                       dispatch(intent, ctx.instance.id, other_run, counter, fence: fence(other_run))

              false

            {:other_run, true} ->
              assert {:error, :not_pending} =
                       dispatch(intent, ctx.instance.id, other_run, counter, fence: fence(other_run))

              true

            {:found, false} ->
              assert {:ok, _intent, :accepted} =
                       Gdd.reconcile_intent(intent.id, ctx.instance.id, "already_issued", proof)

              true

            {:found, true} ->
              assert {:ok, _intent, :replayed} =
                       Gdd.reconcile_intent(intent.id, ctx.instance.id, "already_issued", proof)

              true

            {:unknown, false} ->
              assert {:ok, _intent, :replayed} =
                       Gdd.reconcile_intent(intent.id, ctx.instance.id, "unknown_needs_readback", %{})

              false

            {:unknown, true} ->
              assert {:error, :not_reconcilable} =
                       Gdd.reconcile_intent(intent.id, ctx.instance.id, "unknown_needs_readback", %{})

              true
          end
        end)

      assert :counters.get(counter, 1) == 1
      assert {state, instance_id, run_id} = intent_state(intent)
      assert instance_id == ctx.instance.id
      assert run_id == first_run.run_id
      assert state in ["dispatch_admitted", "already_issued"]
      assert settled? == (state == "already_issued")
    end
  end

  test "an immutable stop is bound to one launch and no other launch or run opens the pause barrier", ctx do
    run_one = stage_run(ctx, "gdd_stage", "implement", access_mode: "writer")
    run_two = stage_run(ctx, "gdd_stage", "implement", access_mode: "writer")
    credential = instance_credential(ctx.instance)

    # Launch A of run one stops and records an immutable (run, launch) fact.
    fence_a = launch_fence(run_one, "a")
    assert {:ok, %{acquired: true}} = claim(ctx, credential, run_one, fence_a)
    assert {:ok, %{replayed: false}} = release(ctx, credential, run_one, fence_a)
    assert RunStops.stopped?(run_one.run_id, fence_a["launch_id"])
    stops_after_a = stop_rows(run_one.run_id)
    assert Enum.map(stops_after_a, &elem(&1, 0)) == [fence_a["launch_id"]]

    # Launch B of the same run and launch C of a different run stop as well.
    fence_b = launch_fence(run_one, "b")
    assert {:ok, %{acquired: true}} = claim(ctx, credential, run_one, fence_b)
    assert {:ok, %{replayed: false}} = release(ctx, credential, run_one, fence_b)

    fence_c = launch_fence(run_two, "c")
    assert {:ok, %{acquired: true}} = claim(ctx, credential, run_two, fence_c)
    assert {:ok, %{replayed: false}} = release(ctx, credential, run_two, fence_c)

    assert RunStops.stopped?(run_one.run_id, fence_a["launch_id"])
    assert RunStops.stopped?(run_one.run_id, fence_b["launch_id"])
    assert RunStops.stopped?(run_two.run_id, fence_c["launch_id"])

    # A fresh launch D of run one owns the claim when the driver pauses.
    fence_d = launch_fence(run_one, "d")
    assert {:ok, %{acquired: true}} = claim(ctx, credential, run_one, fence_d)

    assert {:ok, takeover} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    assert takeover.pausing == true
    assert pausing_target(ctx) == {run_one.run_id, fence_d["launch_id"]}
    assert RunStops.pause_blocked?(locked_task(ctx))

    # Every earlier stop names the same run or another run, so none opens the barrier.
    refute RunStops.stopped?(run_one.run_id, fence_d["launch_id"])

    assert {:error, :unproven_stop} =
             Gdd.resume_gdd(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 2
             })

    stops_before_d = stop_rows(run_one.run_id) ++ stop_rows(run_two.run_id)

    # Replaying a settled launch with a different proof conflicts and mutates no fact.
    changed_proof = put_in(release_attrs(run_one, fence_a), ["stop_proof", "os_mechanism"], "linux_process_group")
    assert {:error, :idempotency_conflict} = WriterLock.release!(ctx.worktree_id, credential, changed_proof)
    assert stop_rows(run_one.run_id) ++ stop_rows(run_two.run_id) == stops_before_d

    # Only the launch named by the pause target opens the barrier.
    assert {:ok, %{replayed: false}} = release(ctx, credential, run_one, fence_d)
    assert RunStops.stopped?(run_one.run_id, fence_d["launch_id"])
    refute RunStops.pause_blocked?(locked_task(ctx))

    stops = stop_rows(run_one.run_id)
    assert Enum.map(stops, &elem(&1, 0)) == Enum.sort([fence_a["launch_id"], fence_b["launch_id"], fence_d["launch_id"]])

    assert {:ok, %{replayed: true}} = release(ctx, credential, run_one, fence_a)
    assert stop_rows(run_one.run_id) == stops
  end

  # ---------------------------------------------------------------------------
  # Read models
  # ---------------------------------------------------------------------------

  defp driver_state(ctx) do
    from(t in "tasks",
      where: t.id == type(^ctx.task, :binary_id),
      select: {t.driver_user_id, t.driver_revision, t.mode_generation, t.execution_mode}
    )
    |> Repo.one!()
    |> then(fn {user_id, revision, generation, mode} -> {UUID.string(user_id), revision, generation, mode} end)
  end

  defp locked_task(ctx) do
    from(t in "tasks",
      where: t.id == type(^ctx.task, :binary_id),
      select: %{
        pausing_until_stop_of_run_id: t.pausing_until_stop_of_run_id,
        pausing_until_stop_of_launch_id: t.pausing_until_stop_of_launch_id
      }
    )
    |> Repo.one!()
    |> Map.update!(:pausing_until_stop_of_run_id, &UUID.string/1)
  end

  defp pausing_target(ctx) do
    task = locked_task(ctx)
    {task.pausing_until_stop_of_run_id, task.pausing_until_stop_of_launch_id}
  end

  defp driver_events(ctx) do
    Repo.all(
      from(e in "room_events",
        where: e.workroom_id == type(^ctx.room, :binary_id) and e.kind == "driver_changed",
        order_by: [asc: e.seq],
        select: e.payload
      )
    )
  end

  defp intent_state(intent) do
    from(g in "gdd_stage_intents",
      where: g.id == type(^intent.id, :binary_id),
      select: {g.state, g.admitted_instance_id, g.admitted_run_id}
    )
    |> Repo.one!()
    |> then(fn {state, instance_id, run_id} -> {state, UUID.string(instance_id), UUID.string(run_id)} end)
  end

  defp stop_rows(run_id) do
    Repo.all(
      from(s in "run_stops",
        where: s.run_id == type(^run_id, :binary_id),
        order_by: [asc: s.launch_id],
        select: {s.launch_id, s.proof_sha256, s.accepted_at, s.worktree_id}
      )
    )
  end

  # ---------------------------------------------------------------------------
  # Fixtures
  # ---------------------------------------------------------------------------

  defp intent_attrs(ctx, stage, subject) do
    %{
      task_id: ctx.task,
      mode_generation: 1,
      stage: stage,
      subject_commit_oid: subject,
      contract_rev: 1,
      check_policy_sha256: @policy,
      bundle_revision_id: ctx.bundle_id
    }
  end

  defp create_intent(ctx, stage, opts \\ []) do
    subject = Keyword.get(opts, :subject, @subject)
    Gdd.create_intent(intent_attrs(ctx, stage, subject), instance_credential(ctx.instance))
  end

  defp create_intent!(ctx, stage, opts \\ []) do
    {:ok, intent, :created} = create_intent(ctx, stage, opts)
    intent
  end

  defp canonical_action_key(ctx, stage, subject, contract_rev) do
    Intents.action_key(%{
      task_id: ctx.task,
      mode_generation: 1,
      contract_rev: contract_rev,
      check_policy_sha256: @policy,
      bundle_revision_id: ctx.bundle_id,
      subject_commit_oid: subject,
      stage: stage
    })
  end

  defp stage_run(ctx, kind, stage, opts \\ []) do
    instance = Keyword.get(opts, :instance, ctx.instance)
    subject = Keyword.get(opts, :subject, @subject)
    access_mode = Keyword.get(opts, :access_mode, "readonly")

    fx =
      run(instance, ctx.alice, ctx.room, %{
        task_id: ctx.task,
        kind: kind,
        disposition: "stage",
        access_mode: access_mode
      })

    Repo.update_all(
      from(e in "execution_requests", where: e.id == type(^fx.request_id, :binary_id)),
      set: [stage: stage]
    )

    Repo.update_all(
      from(r in "runs", where: r.id == type(^fx.run_id, :binary_id)),
      set: [subject_commit_oid: subject, bundle_revision_id: Ecto.UUID.dump!(ctx.bundle_id)]
    )

    fx
  end

  defp fence(run) do
    %{claim_id: run.claim_id, generation: run.generation, runtime_epoch: run.runtime_epoch}
  end

  defp admit(intent, instance_id, run, opts \\ []) do
    Intents.admit(intent.id, instance_id, run.run_id, opts)
  end

  # The counting fixture stands in for the daemon's external-effect provider: only a
  # first admission may call it, so a replay, a second run, or a readback cannot add one.
  defp dispatch(intent, instance_id, run, counter, opts \\ []) do
    case admit(intent, instance_id, run, opts) do
      {:ok, admitted, :admitted} ->
        :counters.add(counter, 1, 1)
        {:ok, admitted, :admitted}

      other ->
        other
    end
  end

  defp launch_fence(run, tag) do
    %{
      "claim_id" => run.claim_id,
      "generation" => run.generation,
      "runtime_epoch" => run.runtime_epoch,
      "owner_session_id" => run.harness_session_id,
      "launch_id" => "launch-#{tag}-#{run.run_id}",
      "receipt_id" => "rcpt-#{tag}-#{run.run_id}"
    }
  end

  defp claim(ctx, credential, run, fence) do
    WriterLock.acquire!(ctx.worktree_id, credential, Map.put(fence, "run_id", run.run_id))
  end

  defp release(ctx, credential, run, fence) do
    WriterLock.release!(ctx.worktree_id, credential, release_attrs(run, fence))
  end

  defp release_attrs(run, fence) do
    %{
      "local_worktree_id" => @local_worktree_id,
      "run_id" => run.run_id,
      "owner_run_id" => run.run_id,
      "owner_session_id" => fence["owner_session_id"],
      "claim_id" => fence["claim_id"],
      "generation" => fence["generation"],
      "runtime_epoch" => fence["runtime_epoch"],
      "launch_id" => fence["launch_id"],
      "receipt_id" => fence["receipt_id"],
      "stop_proof" => Map.merge(@proof, %{"launch_id" => fence["launch_id"], "receipt_id" => fence["receipt_id"]})
    }
  end

  defp fresh_task(ctx) do
    task = task(ctx.project, ctx.alice, %{execution_mode: "gdd", mode_generation: 1})

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task, :binary_id)),
      set: [
        check_policy_sha256: @policy,
        active_bundle_revision_id: Ecto.UUID.dump!(ctx.bundle_id),
        host_instance_id: Ecto.UUID.dump!(ctx.instance.id)
      ]
    )

    Map.merge(ctx, %{task: task, room: workroom(ctx.project, %{task_id: task})})
  end
end
