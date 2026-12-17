defmodule SymmetryControlWeb.WorkroomProjectionIsolationTest do
  @moduledoc """
  Proves the live `run:turn_started` fence verification runs inside the ordered projection
  read without ever entering PostgreSQL's `READ ONLY` transaction mode.

  Drives `Query.ordered_projection_snapshot/3`, the production snapshot taken outside any
  caller transaction, on a real (non-sandbox-transaction) connection so the `SET TRANSACTION`
  statements are the ones exercised: the sandbox-derived nested path skipped them and masked a
  channel crash where `Fence.verify_stream!/3` issued `FOR KEY SHARE` inside `READ ONLY`.
  """

  use ExUnit.Case, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Query

  setup do
    :ok = Sandbox.checkout(Repo, sandbox: false)

    on_exit(fn ->
      :ok = Sandbox.checkout(Repo, sandbox: false)
      cleanup_database!()
      Sandbox.checkin(Repo)
    end)

    alice = user(%{"email" => "projection-#{System.unique_integer([:positive])}@example.com"})
    project = project()
    {instance, _token} = instance(alice)
    worktree = worktree(instance)
    task = task(project, alice, %{host_instance_id: instance.id, worktree_id: worktree})
    room = workroom(project, %{task_id: task})
    run = run(instance, alice, room, %{task_id: task})
    turn_id = "turn-" <> Ecto.UUID.generate()

    Repo.update_all(
      from(r in "runs", where: r.id == type(^run.run_id, :binary_id)),
      set: [active_turn_id: turn_id, state: "running"]
    )

    %{room: room, run: run, turn_id: turn_id, credential: run_credential(run)}
  end

  test "a plain ordered read really is READ ONLY and rejects FOR KEY SHARE", ctx do
    error =
      assert_raise Postgrex.Error, fn ->
        Query.ordered_projection_snapshot(ctx.room, fn _version ->
          Fence.verify_stream!(ctx.run.run_id, ctx.credential,
            workroom_id: ctx.room,
            turn_id: ctx.turn_id
          )
        end)
      end

    assert error.postgres.code == :read_only_sql_transaction
    assert error.postgres.message =~ "read-only transaction"
  end

  test "a row-locking ordered read verifies the live turn under REPEATABLE READ READ WRITE", ctx do
    assert {:ok, observed} =
             Query.ordered_projection_snapshot(
               ctx.room,
               fn version ->
                 {isolation, read_only} = transaction_mode()

                 {:ok, run} =
                   Fence.verify_stream!(ctx.run.run_id, ctx.credential,
                     fence: %{
                       claim_id: ctx.run.claim_id,
                       generation: ctx.run.generation,
                       runtime_epoch: 0
                     },
                     workroom_id: ctx.room,
                     turn_id: ctx.turn_id
                   )

                 %{version: version, isolation: isolation, read_only: read_only, run_id: run.id}
               end,
               row_locks: true
             )

    assert observed.isolation == "repeatable read"
    assert observed.read_only == "off"
    assert observed.run_id == ctx.run.run_id
    assert is_integer(observed.version) and observed.version > 0
  end

  defp transaction_mode do
    %{rows: [[isolation, read_only]]} =
      Repo.query!("SELECT current_setting('transaction_isolation'), current_setting('transaction_read_only')")

    {isolation, read_only}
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
