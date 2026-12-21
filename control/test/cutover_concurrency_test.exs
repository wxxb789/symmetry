defmodule SymmetryControl.CutoverConcurrencyTest do
  use ExUnit.Case, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Cutover
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Worktrees.WriterLock

  @local_id String.duplicate("a", 64)

  setup do
    :ok = Sandbox.checkout(Repo, sandbox: false)

    on_exit(fn ->
      :ok = Sandbox.checkout(Repo, sandbox: false)

      Repo.query!("""
      UPDATE cutover_drain_state
      SET state = 'inactive',
          drain_id = NULL,
          drain_epoch = 0,
          state_version = 0,
          reason = NULL,
          entered_by_user_id = NULL,
          entered_at = NULL,
          exited_by_user_id = NULL,
          exited_at = NULL,
          updated_at = now()
      WHERE id = 1
      """)

      Repo.query!("""
      TRUNCATE TABLE
        user_inbox_items,
        pr_review_requests,
        webhook_deliveries,
        automation_triggers,
        oban_jobs,
        run_commands,
        workroom_mutation_receipts,
        agent_switch_handoffs,
        worktree_claims,
        leases,
        runs,
        execution_requests,
        room_events,
        workrooms,
        task_contract_revisions,
        tasks,
        worktrees,
        repositories,
        projects,
        instances,
        enrollment_receipts
      CASCADE
      """)

      Sandbox.checkin(Repo)
    end)

    :ok
  end

  defp pg_backend_pid do
    Repo.one!(from(a in fragment("SELECT pg_backend_pid() AS pid"), select: a.pid))
  end

  defp wait_for_blocker!(holder_pid, blocked_pid, attempts \\ 150)
  defp wait_for_blocker!(_holder_pid, _blocked_pid, 0), do: false

  defp wait_for_blocker!(holder_pid, blocked_pid, attempts) do
    waiting? =
      Repo.one!(
        from(a in fragment("SELECT ? = ANY(pg_blocking_pids(?)) AS blocked", ^holder_pid, ^blocked_pid),
          select: a.blocked
        )
      )

    if waiting? do
      true
    else
      Process.sleep(20)
      wait_for_blocker!(holder_pid, blocked_pid, attempts - 1)
    end
  end

  defp wait_for_blocked!(blocked_pid, attempts \\ 150)
  defp wait_for_blocked!(_blocked_pid, 0), do: false

  defp wait_for_blocked!(blocked_pid, attempts) do
    waiting? =
      Repo.one!(
        from(a in fragment("SELECT COALESCE(array_length(pg_blocking_pids(?), 1), 0) > 0 AS blocked", ^blocked_pid),
          select: a.blocked
        )
      )

    if waiting? do
      true
    else
      Process.sleep(20)
      wait_for_blocked!(blocked_pid, attempts - 1)
    end
  end

  defp table_count!(table) do
    %{rows: [[count]]} = Repo.query!("SELECT count(*) FROM #{table}")
    count
  end

  defp admission_fixture do
    user = user()
    {instance, _token} = instance(user)
    project_id = project()
    worktree_id = worktree(instance, %{local_worktree_id: @local_id})
    task_id = task(project_id, user, %{host_instance_id: instance.id, worktree_id: worktree_id})
    room = workroom(project_id, %{task_id: task_id, max_agent_hops: 3})

    request_id =
      Admission.insert_request!(%{
        workroom_id: room,
        task_id: task_id,
        kind: "chat_turn",
        disposition: "wake",
        access_mode: "writer",
        target_agent_profile: "codex",
        cause_event_seq: 1,
        epoch_id: 0,
        state: "pending"
      })

    %{user: user, instance: instance, worktree_id: worktree_id, room: room, request_id: request_id}
  end

  test "admission holding FOR SHARE blocks enter_drain until commit and its active run is visible to inventory" do
    ctx = admission_fixture()
    parent = self()

    holder =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Repo.transaction(fn ->
            :ok = Cutover.verify_not_draining!()
            holder_pid = pg_backend_pid()
            send(parent, {:share_held, holder_pid})

            receive do
              :run_admission -> :ok
            after
              5_000 -> Repo.rollback(:timeout)
            end

            admitted = Admission.admit_next(ctx.room, instance_credential(ctx.instance), %{request_id: ctx.request_id})
            send(parent, {:admission_result, admitted})

            receive do
              :commit -> :ok
            after
              5_000 -> Repo.rollback(:timeout)
            end

            case admitted do
              {:ok, _} -> :admitted
              {:error, reason} -> Repo.rollback(reason)
            end
          end)
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:share_held, holder_pid}, 5_000
    send(holder.pid, :run_admission)
    assert_receive {:admission_result, {:ok, admitted}}, 5_000

    drain_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          drain_pid = pg_backend_pid()
          send(parent, {:drain_waiting, drain_pid})
          Cutover.enter_drain(user_credential(ctx.user))
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:drain_waiting, drain_pid}, 5_000
    assert wait_for_blocker!(holder_pid, drain_pid), "expected admission FOR SHARE to block enter_drain FOR UPDATE"
    refute_received {:drain_result, _}

    send(holder.pid, :commit)
    assert {:ok, :admitted} = Task.await(holder, 5_000)

    assert {:ok, %{"state" => "draining"}} = Task.await(drain_task, 5_000)

    assert {:ok, inventory} = Cutover.inventory(user_credential(ctx.user))
    assert inventory["control_drained"] == false
    assert Enum.any?(inventory["residuals"]["active_runs"], &(&1["run_id"] == admitted["run_id"]))

    assert Enum.any?(inventory["residuals"]["worktree_claims"], fn claim ->
             claim["instance_id"] == ctx.instance.id and claim["worktree_id"] == ctx.worktree_id
           end)
  end

  test "enter_drain queued before admission commits first and rolls the admission back with zero mutations" do
    ctx = admission_fixture()
    parent = self()

    blocker =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Repo.transaction(fn ->
            _id = Repo.one!(from(s in "cutover_drain_state", where: s.id == 1, select: s.id, lock: "FOR UPDATE"))
            blocker_pid = pg_backend_pid()
            send(parent, {:blocker_held, blocker_pid})

            receive do
              :release -> :ok
            after
              5_000 -> Repo.rollback(:timeout)
            end
          end)
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:blocker_held, blocker_pid}, 5_000

    drain_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          drain_pid = pg_backend_pid()
          send(parent, {:drain_pid, drain_pid})
          result = Cutover.enter_drain(user_credential(ctx.user))
          send(parent, {:drain_result, result})
          result
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:drain_pid, drain_pid}, 5_000
    assert wait_for_blocker!(blocker_pid, drain_pid), "expected enter_drain FOR UPDATE to queue behind blocker"
    refute_received {:drain_result, _}

    admission_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          admission_pid = pg_backend_pid()
          send(parent, {:admission_pid, admission_pid})
          result = Admission.admit_next(ctx.room, instance_credential(ctx.instance), %{request_id: ctx.request_id})
          send(parent, {:admission_result, result})
          result
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:admission_pid, admission_pid}, 5_000
    assert wait_for_blocked!(admission_pid), "expected admission FOR SHARE to queue behind drain activation"
    refute_received {:admission_result, _}
    refute_received {:drain_result, _}

    send(blocker.pid, :release)
    assert {:ok, :ok} = Task.await(blocker, 5_000)

    assert {:ok, %{"state" => "draining"}} = Task.await(drain_task, 5_000)
    assert {:error, :cutover_drain_active} = Task.await(admission_task, 5_000)

    assert table_count!("runs") == 0
    assert table_count!("leases") == 0
    assert table_count!("worktree_claims") == 0

    assert Repo.one!(
             from(e in "execution_requests",
               where: e.id == type(^ctx.request_id, :binary_id),
               select: e.state
             )
           ) == "pending"

    assert {:ok, inventory} = Cutover.inventory(user_credential(ctx.user))
    assert inventory["control_drained"] == true
    assert inventory["residuals"]["active_runs"] == []
    assert inventory["residuals"]["worktree_claims"] == []
  end

  test "enter_drain queued before a writer claim blocks acquisition with zero claim rows" do
    alice = user()
    {instance, _token} = instance(alice)
    project_id = project()
    worktree_id = worktree(instance, %{local_worktree_id: @local_id})
    task_id = task(project_id, alice, %{host_instance_id: instance.id, worktree_id: worktree_id})
    room = workroom(project_id, %{task_id: task_id, max_agent_hops: 3})
    run = run(instance, alice, room, %{task_id: task_id, target_agent_profile: "codex"})
    parent = self()

    blocker =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Repo.transaction(fn ->
            _id = Repo.one!(from(s in "cutover_drain_state", where: s.id == 1, select: s.id, lock: "FOR UPDATE"))
            blocker_pid = pg_backend_pid()
            send(parent, {:blocker_held, blocker_pid})

            receive do
              :release -> :ok
            after
              5_000 -> Repo.rollback(:timeout)
            end
          end)
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:blocker_held, blocker_pid}, 5_000

    drain_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          drain_pid = pg_backend_pid()
          send(parent, {:drain_pid, drain_pid})
          Cutover.enter_drain(user_credential(alice))
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:drain_pid, drain_pid}, 5_000
    assert wait_for_blocker!(blocker_pid, drain_pid)
    refute_received {:drain_result, _}

    claim_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          claim_pid = pg_backend_pid()
          send(parent, {:claim_pid, claim_pid})

          result =
            WriterLock.acquire!(worktree_id, instance_credential(instance), %{
              run_id: run.run_id,
              claim_id: run.claim_id,
              generation: 1,
              runtime_epoch: 0,
              owner_session_id: "session-" <> run.run_id,
              launch_id: "launch-" <> run.run_id,
              receipt_id: "rcpt-" <> run.run_id
            })

          send(parent, {:claim_result, result})
          result
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:claim_pid, claim_pid}, 5_000
    assert wait_for_blocked!(claim_pid)
    refute_received {:claim_result, _}

    send(blocker.pid, :release)
    assert {:ok, :ok} = Task.await(blocker, 5_000)
    assert {:ok, %{"state" => "draining"}} = Task.await(drain_task, 5_000)
    assert {:error, :cutover_drain_active} = Task.await(claim_task, 5_000)

    assert table_count!("worktree_claims") == 0
    assert {:ok, inventory} = Cutover.inventory(user_credential(alice))
    assert inventory["residuals"]["worktree_claims"] == []
    assert inventory["control_drained"] == false
    assert [%{"run_id" => run_id}] = inventory["residuals"]["active_runs"]
    assert run_id == run.run_id
  end

  test "FOR SHARE guard directly blocks enter_drain FOR UPDATE under pg_blocking_pids" do
    alice = user()
    parent = self()

    holder =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          Repo.transaction(fn ->
            :ok = Cutover.verify_not_draining!()
            holder_pid = pg_backend_pid()
            send(parent, {:share_holder, holder_pid})

            receive do
              :release -> :ok
            after
              5_000 -> Repo.rollback(:timeout)
            end
          end)
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:share_holder, holder_pid}, 5_000

    drain_task =
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          drain_pid = pg_backend_pid()
          send(parent, {:drain_for_update, drain_pid})
          result = Cutover.enter_drain(user_credential(alice))
          send(parent, {:drain_result, result})
          result
        after
          Sandbox.checkin(Repo)
        end
      end)

    assert_receive {:drain_for_update, drain_pid}, 5_000
    assert wait_for_blocker!(holder_pid, drain_pid), "expected FOR SHARE holder to block drain FOR UPDATE"
    refute_received {:drain_result, _}

    send(holder.pid, :release)
    assert {:ok, :ok} = Task.await(holder, 5_000)
    assert {:ok, %{"state" => "draining"}} = Task.await(drain_task, 5_000)
  end

  test "active drain persists across a fresh database session, exit restores the guard, and re-entry advances identity" do
    alice = user()
    assert {:ok, first} = Cutover.enter_drain(user_credential(alice))
    drain_id = first["drain_id"]
    epoch = first["drain_epoch"]

    fresh_check = fn ->
      Task.async(fn ->
        :ok = Sandbox.checkout(Repo, sandbox: false)

        try do
          {Cutover.drain_status(user_credential(alice)), Repo.transaction(fn -> Cutover.verify_not_draining!() end)}
        after
          Sandbox.checkin(Repo)
        end
      end)
      |> Task.await(5_000)
    end

    {status, guard} = fresh_check.()
    assert {:ok, %{"state" => "draining", "drain_id" => ^drain_id, "drain_epoch" => ^epoch}} = status
    assert guard == {:error, :cutover_drain_active}

    assert {:ok, exited} = Cutover.exit_drain(user_credential(alice))
    assert exited["state"] == "inactive"

    {inactive_status, active_guard} = fresh_check.()
    assert {:ok, %{"state" => "inactive"}} = inactive_status
    assert active_guard == {:ok, :ok}

    assert {:ok, second} = Cutover.enter_drain(user_credential(alice))
    assert second["drain_id"] != drain_id
    assert second["drain_epoch"] == epoch + 1

    {second_status, second_guard} = fresh_check.()
    assert {:ok, %{"state" => "draining", "drain_id" => second_id, "drain_epoch" => second_epoch}} = second_status
    assert second_id == second["drain_id"]
    assert second_epoch == second["drain_epoch"]
    assert second_guard == {:error, :cutover_drain_active}
  end
end
