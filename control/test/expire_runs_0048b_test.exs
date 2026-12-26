defmodule SymmetryControl.ExpireRuns0048bTest do
  @moduledoc """
  Goal 0048b: Renew on a live Run lease and Oban expiry settlement strictly
  after `lease_expires_at + 480 s`.
  """

  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Runs.ExpiryWorker
  alias SymmetryControl.Worktrees

  @fixed_base ~U[2026-12-26 12:00:00.000000Z]
  @lease_ttl_seconds 600
  @grace_seconds 480

  setup do
    Clock.put_test_time(@fixed_base)
    on_exit(fn -> Clock.clear_test_time() end)

    alice = user(%{"email" => "expire-0048b-#{System.unique_integer([:positive])}@example.com"})
    project_id = project()
    {instance, _token} = instance(alice)
    worktree = worktree(instance)

    task =
      task(project_id, alice, %{
        execution_mode: "interactive",
        host_instance_id: instance.id,
        worktree_id: worktree
      })

    room = workroom(project_id, %{task_id: task, max_agent_hops: 3})

    %{
      base: @fixed_base,
      alice: alice,
      project_id: project_id,
      instance: instance,
      worktree: worktree,
      task: task,
      room: room
    }
  end

  test "Renew extends a live lease by 600s from the step clock, keeps progress monotonic, and rejects strictly after expiry",
       ctx do
    expiry = DateTime.shift(ctx.base, second: @lease_ttl_seconds)
    run = readonly_run(ctx, expires_at: expiry)
    credential = run_credential(run)

    Clock.put_test_time(DateTime.shift(ctx.base, second: 595))

    assert {:ok, receipt} =
             Runs.record_progress(
               run.run_id,
               %{claim_id: run.claim_id, generation: 1, runtime_epoch: 0, observed_room_seq: 7},
               credential
             )

    assert receipt["run_id"] == run.run_id
    assert receipt["observed_room_seq"] == 7
    renewed_expiry = DateTime.shift(ctx.base, second: 595 + @lease_ttl_seconds)
    assert receipt_expiry(receipt) == renewed_expiry
    assert lease_expiry(run.run_id) == renewed_expiry
    assert advisory_progress(run.run_id) == 7

    # A lower observed sequence must not move advisory progress backwards, while the lease still renews.
    Clock.put_test_time(DateTime.shift(ctx.base, second: 601))

    assert {:ok, %{"observed_room_seq" => 3}} =
             Runs.record_progress(
               run.run_id,
               %{claim_id: run.claim_id, generation: 1, runtime_epoch: 0, observed_room_seq: 3},
               credential
             )

    assert advisory_progress(run.run_id) == 7
    assert lease_expiry(run.run_id) == DateTime.shift(ctx.base, second: 601 + @lease_ttl_seconds)

    # Renewal at the inclusive expiry boundary succeeds and extends from that clock.
    Clock.put_test_time(renewed_expiry)

    assert {:ok, boundary_receipt} =
             Runs.record_progress(
               run.run_id,
               %{claim_id: run.claim_id, generation: 1, runtime_epoch: 0, observed_room_seq: 8},
               credential
             )

    boundary_expiry = DateTime.shift(renewed_expiry, second: @lease_ttl_seconds)
    assert receipt_expiry(boundary_receipt) == boundary_expiry
    assert lease_expiry(run.run_id) == boundary_expiry
    assert advisory_progress(run.run_id) == 8

    # Strictly after expiry is rejected and never extends the lease or progress.
    Clock.put_test_time(DateTime.add(boundary_expiry, 1, :microsecond))

    assert {:error, :lease_expired} =
             Runs.record_progress(
               run.run_id,
               %{claim_id: run.claim_id, generation: 1, runtime_epoch: 0, observed_room_seq: 9},
               credential
             )

    assert lease_expiry(run.run_id) == boundary_expiry
    assert advisory_progress(run.run_id) == 8
  end

  test "heartbeat never renews a Run lease", ctx do
    expiry = DateTime.shift(ctx.base, second: @lease_ttl_seconds)
    run = readonly_run(ctx, expires_at: expiry)
    Clock.put_test_time(DateTime.shift(ctx.base, second: 300))

    attrs = %{
      "instance_id" => ctx.instance.id,
      "generated_at" => DateTime.to_iso8601(Clock.now()),
      "worktrees" => [],
      "harness" => %{},
      "harnesses" => []
    }

    assert {:ok, _ack} = Worktrees.heartbeat(attrs, instance_credential(ctx.instance))
    assert lease_expiry(run.run_id) == expiry
  end

  test "a terminal accepted at exact grace wins and still replays after grace", ctx do
    expiry = DateTime.shift(ctx.base, second: @lease_ttl_seconds)
    run = writer_run(ctx, expires_at: expiry)
    transition = "grace-terminal"
    body = terminal_body(run, transition, "succeeded")

    Clock.put_test_time(DateTime.shift(expiry, second: @grace_seconds))

    assert {:ok, {:accepted, _receipt}} =
             Runs.settle_terminal(run.run_id, transition, body, instance_credential(ctx.instance))

    Clock.put_test_time(DateTime.shift(expiry, second: @grace_seconds + 3_600))
    assert Runs.expire_overdue_runs() == 0
    assert {:ok, :already_settled} = Runs.expire_run(run.run_id)
    assert {:ok, {:replayed, receipt}} =
             Runs.settle_terminal(run.run_id, transition, body, instance_credential(ctx.instance))
    assert receipt["state"] == "succeeded"
    assert run_state(run.run_id) == %{state: "succeeded", terminal: transition, active_turn: nil}
  end

  test "reaper ends a writer Run exactly once strictly after lease + 480s, holds its Request and retains occupancy",
       ctx do
    expiry = DateTime.shift(ctx.base, second: @lease_ttl_seconds)
    run = writer_run(ctx, expires_at: expiry)
    claim_id = run.run_id
    assert claim_owner(ctx.worktree) == Ecto.UUID.dump!(claim_id)

    # Exact grace boundary is still live for a terminal; reaper must not fire.
    Clock.put_test_time(DateTime.shift(expiry, second: @grace_seconds))
    assert Runs.expire_overdue_runs() == 0
    assert {:ok, :not_expired} = Runs.expire_run(run.run_id)
    assert run_state(run.run_id).state == "running"
    assert lease_expiry(run.run_id) == expiry

    # Strictly after grace the reaper ends the Run once.
    Clock.put_test_time(DateTime.add(expiry, @grace_seconds, :second) |> DateTime.add(1, :microsecond))
    assert Runs.expire_overdue_runs() == 1
    assert Runs.expire_overdue_runs() == 0

    assert run_state(run.run_id) == %{state: "failed", terminal: "expire-" <> run.run_id, active_turn: nil}

    expected_digest =
      CanonicalJson.sha256(%{
        "schema_version" => "symmetry.v2.terminal_transition",
        "generation" => run.generation,
        "claim_id" => run.claim_id,
        "transition_id" => "expire-" <> run.run_id,
        "state" => "failed",
        "runtime_epoch" => run.runtime_epoch
      })

    assert terminal_digest(run.run_id) == expected_digest
    assert request_state(run.request_id) == "held_for_human"
    assert {:ok, :already_settled} = Runs.expire_run(run.run_id)

    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run.run_id, :binary_id)))
    assert claim_owner(ctx.worktree) == Ecto.UUID.dump!(run.run_id)
    assert lease_expiry(run.run_id) == expiry

    # No automatic requeue: the held request cannot be admitted again.
    assert {:error, :no_runnable_request} =
             SymmetryControl.Workrooms.Admission.admit_next(ctx.room, instance_credential(ctx.instance), %{
               request_id: run.request_id
             })

    # Once ended by expiry, a late Daemon End is terminal_already_settled; Renew cannot revive it.
    transition = "late-end"
    body = terminal_body(run, transition, "failed")
    assert {:error, :terminal_already_settled} = Runs.settle_terminal(run.run_id, transition, body, instance_credential(ctx.instance))

    assert {:error, :terminal_already_settled} =
             Runs.record_progress(
               run.run_id,
               %{claim_id: run.claim_id, generation: 1, runtime_epoch: 0, observed_room_seq: 9},
               run_credential(run)
             )

    assert lease_expiry(run.run_id) == expiry
    assert advisory_progress(run.run_id) == 0
  end

  test "terminal past grace is refused until the reaper ends the Run, then reports terminal_already_settled", ctx do
    expiry = DateTime.shift(ctx.base, second: @lease_ttl_seconds)
    run = readonly_run(ctx, expires_at: expiry)
    transition = "past-grace-end"
    body = terminal_body(run, transition, "failed")

    Clock.put_test_time(DateTime.add(expiry, @grace_seconds, :second) |> DateTime.add(1, :microsecond))
    assert {:error, :terminal_grace_expired} = Runs.settle_terminal(run.run_id, transition, body, instance_credential(ctx.instance))
    assert run_state(run.run_id).state == "running"

    assert Runs.expire_overdue_runs() == 1
    assert run_state(run.run_id).state == "failed"
    assert {:error, :terminal_already_settled} = Runs.settle_terminal(run.run_id, transition, body, instance_credential(ctx.instance))
  end

  test "ExpiryWorker perform invokes the reaper", ctx do
    expiry = DateTime.shift(ctx.base, second: @lease_ttl_seconds)
    run = readonly_run(ctx, expires_at: expiry)
    Clock.put_test_time(DateTime.add(expiry, @grace_seconds, :second) |> DateTime.add(1, :microsecond))

    assert :ok = ExpiryWorker.perform(%Oban.Job{})
    assert run_state(run.run_id).state == "failed"
    assert request_state(run.request_id) == "held_for_human"
  end

  defp readonly_run(ctx, attrs) do
    run(ctx.instance, ctx.alice, ctx.room, Map.merge(%{task_id: ctx.task, access_mode: "readonly"}, Map.new(attrs)))
  end

  defp writer_run(ctx, attrs) do
    run = run(ctx.instance, ctx.alice, ctx.room, Map.merge(%{task_id: ctx.task, access_mode: "writer"}, Map.new(attrs)))
    claim(ctx.instance, ctx.worktree, run)
    run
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

  defp receipt_expiry(receipt) do
    {:ok, expiry, 0} = DateTime.from_iso8601(receipt["lease_expires_at"])
    expiry
  end

  defp lease_expiry(run_id) do
    Repo.one!(from(l in "leases", where: l.run_id == type(^run_id, :binary_id), select: l.expires_at))
  end

  defp advisory_progress(run_id) do
    Repo.one!(from(r in "runs", where: r.id == type(^run_id, :binary_id), select: r.advisory_progress_seq))
  end

  defp terminal_digest(run_id) do
    Repo.one!(from(r in "runs", where: r.id == type(^run_id, :binary_id), select: r.terminal_body_sha256))
  end

  defp request_state(request_id) do
    Repo.one!(from(e in "execution_requests", where: e.id == type(^request_id, :binary_id), select: e.state))
  end

  defp claim_owner(worktree_id) do
    Repo.one!(from(c in "worktree_claims", where: c.worktree_id == type(^worktree_id, :binary_id), select: c.owner_run_id))
  end

  defp run_state(run_id) do
    Repo.one!(
      from(r in "runs",
        where: r.id == type(^run_id, :binary_id),
        select: %{state: r.state, terminal: r.terminal_transition_id, active_turn: r.active_turn_id}
      )
    )
  end
end
