defmodule SymmetryControl.ExpireRuns0048bConcurrencyTest do
  @moduledoc """
  Real PostgreSQL connection races for Goal 0048b: Renew vs expiry settlement and
  terminal End vs expiry settlement serialize through the locked Run boundary.
  Each process sets its own test Clock so both conditions can be observed at once.
  """

  use ExUnit.Case, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Clock
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs

  @fixed_base ~U[2026-12-26 12:00:00.000000Z]
  @lease_ttl_seconds 600
  @grace_seconds 480

  setup do
    :ok = Sandbox.checkout(Repo, sandbox: false)
    Clock.put_test_time(@fixed_base)

    alice = user(%{"email" => "expire-0048b-conc-#{System.unique_integer([:positive])}@example.com"})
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

    ctx = %{
      base: @fixed_base,
      alice: alice,
      project_id: project_id,
      instance: instance,
      worktree: worktree,
      task: task,
      room: room
    }

    on_exit(fn ->
      Clock.clear_test_time()
      :ok = Sandbox.checkout(Repo, sandbox: false)
      cleanup_committed_rows(ctx)
      Sandbox.checkin(Repo)
    end)

    {:ok, ctx}
  end

  test "concurrent Renew and expiry settlement serialize with one consistent winner", ctx do
    expiry = DateTime.shift(ctx.base, second: @lease_ttl_seconds)
    run = readonly_run(ctx, expires_at: expiry)
    credential = run_credential(run)

    results =
      run_concurrent_connections([
        fn ->
          Clock.put_test_time(expiry)

          Runs.record_progress(
            run.run_id,
            %{claim_id: run.claim_id, generation: 1, runtime_epoch: 0, observed_room_seq: 11},
            credential
          )
        end,
        fn ->
          Clock.put_test_time(DateTime.add(expiry, @grace_seconds, :second) |> DateTime.add(1, :microsecond))
          Runs.expire_run(run.run_id)
        end
      ])

    assert [renew_result, expire_result] = results

    state = run_state(run.run_id)
    request = request_state(run.request_id)

    case {renew_result, expire_result} do
      {{:ok, _receipt}, {:ok, :not_expired}} ->
        assert state == %{state: "running", terminal: nil, active_turn: nil}
        assert request == "running"
        assert lease_expiry(run.run_id) == DateTime.shift(expiry, second: @lease_ttl_seconds)
        assert advisory_progress(run.run_id) == 11

      {{:error, :terminal_already_settled}, {:ok, :expired}} ->
        assert state == %{state: "failed", terminal: "expire-" <> run.run_id, active_turn: nil}
        assert request == "held_for_human"
        assert lease_expiry(run.run_id) == expiry
        assert advisory_progress(run.run_id) == 0

      other ->
        flunk("unexpected Renew/expire race outcome: #{inspect(other)}")
    end

  end

  test "concurrent terminal End within grace and expiry settlement serialize with one consistent winner", ctx do
    expiry = DateTime.shift(ctx.base, second: @lease_ttl_seconds)
    run = readonly_run(ctx, expires_at: expiry)
    credential = run_credential(run)
    transition = "race-terminal"

    body = %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "generation" => run.generation,
      "claim_id" => run.claim_id,
      "transition_id" => transition,
      "state" => "succeeded",
      "runtime_epoch" => run.runtime_epoch
    }

    results =
      run_concurrent_connections([
        fn ->
          Clock.put_test_time(DateTime.shift(expiry, second: @grace_seconds))
          Runs.settle_terminal(run.run_id, transition, body, credential)
        end,
        fn ->
          Clock.put_test_time(DateTime.add(expiry, @grace_seconds, :second) |> DateTime.add(1, :microsecond))
          Runs.expire_run(run.run_id)
        end
      ])

    assert [terminal_result, expire_result] = results
    state = run_state(run.run_id)
    request = request_state(run.request_id)

    case {terminal_result, expire_result} do
      {{:ok, {:accepted, _receipt}}, {:ok, :already_settled}} ->
        assert state == %{state: "succeeded", terminal: transition, active_turn: nil}
        assert request == "done"

      {{:error, :terminal_already_settled}, {:ok, :expired}} ->
        assert state == %{state: "failed", terminal: "expire-" <> run.run_id, active_turn: nil}
        assert request == "held_for_human"

      other ->
        flunk("unexpected terminal/expire race outcome: #{inspect(other)}")
    end
  end

  defp readonly_run(ctx, attrs) do
    run(ctx.instance, ctx.alice, ctx.room, Map.merge(%{task_id: ctx.task, access_mode: "readonly"}, Map.new(attrs)))
  end

  defp run_concurrent_connections(funs) do
    parent = self()

    tasks =
      for fun <- funs do
        Task.async(fn ->
          :ok = Sandbox.checkout(Repo, sandbox: false)
          send(parent, {:ready, self()})

          receive do
            :go -> :ok
          after
            5_000 -> :timeout
          end

          fun.()
        end)
      end

    for task <- tasks do
      pid = task.pid
      assert_receive {:ready, ^pid}, 5_000
    end

    for task <- tasks, do: send(task.pid, :go)
    Enum.map(tasks, &Task.await(&1, 15_000))
  end

  defp cleanup_committed_rows(ctx) do
    dump = &Ecto.UUID.dump!/1
    workroom = dump.(ctx.room)
    worktree = dump.(ctx.worktree)
    task = dump.(ctx.task)
    instance = dump.(ctx.instance.id)
    project = dump.(ctx.project_id)
    user = dump.(ctx.alice.id)

    Repo.query!(
      "DELETE FROM approval_requests WHERE run_id IN (SELECT r.id FROM runs r JOIN execution_requests e ON e.id = r.execution_request_id WHERE e.workroom_id = $1)",
      [workroom]
    )

    Repo.query!(
      "DELETE FROM run_stops WHERE run_id IN (SELECT r.id FROM runs r JOIN execution_requests e ON e.id = r.execution_request_id WHERE e.workroom_id = $1)",
      [workroom]
    )

    Repo.query!(
      "DELETE FROM leases WHERE run_id IN (SELECT r.id FROM runs r JOIN execution_requests e ON e.id = r.execution_request_id WHERE e.workroom_id = $1)",
      [workroom]
    )

    Repo.query!(
      "DELETE FROM runs WHERE execution_request_id IN (SELECT id FROM execution_requests WHERE workroom_id = $1)",
      [workroom]
    )

    Repo.query!("DELETE FROM execution_requests WHERE workroom_id = $1", [workroom])
    Repo.query!("DELETE FROM room_events WHERE workroom_id = $1", [workroom])
    Repo.query!("DELETE FROM workrooms WHERE id = $1", [workroom])
    Repo.query!("DELETE FROM tasks WHERE id = $1", [task])
    Repo.query!("DELETE FROM worktree_claims WHERE worktree_id = $1", [worktree])
    Repo.query!("DELETE FROM worktrees WHERE id = $1", [worktree])
    Repo.query!("DELETE FROM instance_harness_status WHERE instance_id = $1", [instance])
    Repo.query!("DELETE FROM instances WHERE id = $1", [instance])
    Repo.query!("DELETE FROM projects WHERE id = $1", [project])
    Repo.query!("DELETE FROM users WHERE id = $1", [user])
    :ok
  end

  defp lease_expiry(run_id) do
    Repo.one!(from(l in "leases", where: l.run_id == type(^run_id, :binary_id), select: l.expires_at))
  end

  defp advisory_progress(run_id) do
    Repo.one!(from(r in "runs", where: r.id == type(^run_id, :binary_id), select: r.advisory_progress_seq))
  end

  defp request_state(request_id) do
    Repo.one!(from(e in "execution_requests", where: e.id == type(^request_id, :binary_id), select: e.state))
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
