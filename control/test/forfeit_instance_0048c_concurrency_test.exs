defmodule SymmetryControl.ForfeitInstance0048cConcurrencyTest do
  @moduledoc """
  Real PostgreSQL connection races for Goal 0048c: Expire/Forfeit and End/Forfeit
  serialize through the locked Run boundary to one terminal and one administrative
  stop, and concurrent revoke/forfeit replay produces one ledger fact.
  """

  use ExUnit.Case, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Accounts
  alias SymmetryControl.Clock
  alias SymmetryControl.Execution.Forfeit
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs

  @fixed_base ~U[2026-12-26 00:00:00.000000Z]
  @lease_ttl_seconds 600
  @grace_seconds 480

  setup do
    :ok = Sandbox.checkout(Repo, sandbox: false)
    Clock.put_test_time(@fixed_base)

    alice = user(%{"email" => "forfeit-0048c-conc-#{System.unique_integer([:positive])}@example.com"})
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

  test "concurrent Expire and Forfeit serialize to one terminal and one administrative stop", ctx do
    expiry = DateTime.shift(@fixed_base, second: @lease_ttl_seconds)
    run = writer_run(ctx, expires_at: expiry)

    results =
      run_concurrent_connections([
        fn ->
          expiry |> DateTime.shift(second: @grace_seconds) |> DateTime.add(1, :microsecond) |> Clock.put_test_time()
          Runs.expire_run(run.run_id)
        end,
        fn ->
          Clock.put_test_time(expiry)
          Accounts.revoke_instance(ctx.instance.id, ctx.alice.id)
        end
      ])

    assert [expire_result, revoke_result] = results
    assert revoke_result == :ok
    assert admin_stop_count(run.run_id) == 1
    assert claim_owner(ctx.instance.id, ctx.worktree) == nil
    assert request_state(run.request_id) == "held_for_human"

    ledger = single_forfeit(ctx.instance.id)
    row = run_row(run.run_id)

    case expire_result do
      {:ok, :expired} ->
        assert row.state == "failed"
        assert row.terminal == "expire-" <> run.run_id
        assert ledger["preserved_terminals"] == 1
        assert ledger["forfeited_runs"] == 0
        assert ledger["administrative_stops"] == 1

      {:ok, :already_settled} ->
        assert row.state == "forfeited"
        assert row.terminal == "forfeit-" <> run.run_id
        assert ledger["preserved_terminals"] == 0
        assert ledger["forfeited_runs"] == 1
        assert ledger["administrative_stops"] == 1

      other ->
        flunk("unexpected Expire/Forfeit race outcome: #{inspect(other)}")
    end
  end

  test "concurrent End and Forfeit serialize with one terminal and one administrative stop", ctx do
    run = writer_run(ctx)
    credential = run_credential(run)
    transition = "race-forfeit-end"
    body = terminal_body(run, transition, "succeeded")

    results =
      run_concurrent_connections([
        fn ->
          Clock.put_test_time(@fixed_base)
          Runs.settle_terminal(run.run_id, transition, body, credential)
        end,
        fn ->
          Clock.put_test_time(@fixed_base)
          Accounts.revoke_instance(ctx.instance.id, ctx.alice.id)
        end
      ])

    assert [terminal_result, revoke_result] = results
    assert revoke_result == :ok
    assert admin_stop_count(run.run_id) == 1
    assert claim_owner(ctx.instance.id, ctx.worktree) == nil
    ledger = single_forfeit(ctx.instance.id)
    row = run_row(run.run_id)

    case terminal_result do
      {:ok, {:accepted, _receipt}} ->
        assert row.state == "succeeded"
        assert row.terminal == transition
        assert request_state(run.request_id) == "done"
        assert ledger["preserved_terminals"] == 1
        assert ledger["forfeited_runs"] == 0
        assert ledger["administrative_stops"] == 1

      {:error, :credential_revoked} ->
        assert row.state == "forfeited"
        assert row.terminal == "forfeit-" <> run.run_id
        assert request_state(run.request_id) == "held_for_human"
        assert ledger["preserved_terminals"] == 0
        assert ledger["forfeited_runs"] == 1
        assert ledger["administrative_stops"] == 1

      other ->
        flunk("unexpected End/Forfeit race outcome: #{inspect(other)}")
    end
  end

  test "concurrent identical revoke/forfeit commands yield one ledger and one administrative stop", ctx do
    run = writer_run(ctx)

    results =
      run_concurrent_connections([
        fn -> Accounts.revoke_instance(ctx.instance.id, ctx.alice.id) end,
        fn -> Accounts.revoke_instance(ctx.instance.id, ctx.alice.id) end
      ])

    assert results == [:ok, :ok]
    assert run_row(run.run_id).state == "forfeited"
    assert admin_stop_count(run.run_id) == 1
    assert claim_owner(ctx.instance.id, ctx.worktree) == nil
    assert length(forfeit_rows(ctx.instance.id)) == 1
    assert single_forfeit(ctx.instance.id)["forfeited_runs"] == 1
    assert single_forfeit(ctx.instance.id)["administrative_stops"] == 1
  end

  defp writer_run(ctx, attrs \\ %{}) do
    defaults = %{
      task_id: ctx.task,
      access_mode: "writer",
      expires_at: DateTime.shift(@fixed_base, second: @lease_ttl_seconds)
    }

    run = run(ctx.instance, ctx.alice, ctx.room, Map.merge(defaults, Map.new(attrs)))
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

  defp single_forfeit(instance_id) do
    assert [forfeit] = forfeit_rows(instance_id)
    forfeit
  end

  defp forfeit_rows(instance_id) do
    {:ok, readback} = Forfeit.readback(instance_id)
    readback["forfeits"]
  end

  defp admin_stop_count(run_id) do
    Repo.aggregate(from(s in "run_admin_stops", where: s.run_id == type(^run_id, :binary_id)), :count)
  end

  defp claim_owner(instance_id, worktree_id) do
    Repo.one!(
      from(c in "worktree_claims",
        where: c.instance_id == type(^instance_id, :binary_id) and c.worktree_id == type(^worktree_id, :binary_id),
        select: c.owner_run_id
      )
    )
  end

  defp request_state(request_id) do
    Repo.one!(from(e in "execution_requests", where: e.id == type(^request_id, :binary_id), select: e.state))
  end

  defp run_row(run_id) do
    Repo.one!(
      from(r in "runs",
        where: r.id == type(^run_id, :binary_id),
        select: %{state: r.state, terminal: r.terminal_transition_id}
      )
    )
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
      "DELETE FROM approval_requests WHERE workroom_id = $1",
      [workroom]
    )

    Repo.query!("DELETE FROM run_admin_stops WHERE instance_id = $1", [instance])
    Repo.query!("DELETE FROM instance_forfeits WHERE instance_id = $1", [instance])

    Repo.query!(
      "DELETE FROM oban_jobs WHERE worker = 'SymmetryControl.Execution.ForfeitWorker' AND args->>'instance_id' = $1",
      [
        ctx.instance.id
      ]
    )

    Repo.query!(
      "DELETE FROM run_stops_legacy WHERE run_id IN (SELECT r.id FROM runs r JOIN execution_requests e ON e.id = r.execution_request_id WHERE e.workroom_id = $1)",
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
    Repo.query!("DELETE FROM worktree_claims WHERE instance_id = $1", [instance])
    Repo.query!("DELETE FROM worktrees WHERE id = $1", [worktree])
    Repo.query!("DELETE FROM instance_harness_status WHERE instance_id = $1", [instance])
    Repo.query!("DELETE FROM instances WHERE id = $1", [instance])
    Repo.query!("DELETE FROM projects WHERE id = $1", [project])
    Repo.query!("DELETE FROM users WHERE id = $1", [user])
    :ok
  end
end
