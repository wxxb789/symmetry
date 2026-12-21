defmodule SymmetryControl.CutoverConcurrencyTest do
  use ExUnit.Case, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Cutover
  alias SymmetryControl.CutoverTestSupport
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Worktrees.WriterLock

  @local_id String.duplicate("a", 64)

  setup do
    raw_checkout!()
    CutoverTestSupport.reset_store!()

    on_exit(fn ->
      raw_checkout!()
      CutoverTestSupport.reset_store!()
      Sandbox.checkin(Repo)
    end)

    :ok
  end

  defp raw_checkout! do
    case Sandbox.checkout(Repo, sandbox: false) do
      :ok -> :ok
      {:already, _owner} -> :ok
    end
  end

  defp raw_task(fun) do
    Task.async(fn ->
      raw_checkout!()

      try do
        fun.()
      after
        Sandbox.checkin(Repo)
      end
    end)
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

  defp collect_repo_queries!(acc \\ []) do
    receive do
      {:repo_query, query} -> collect_repo_queries!([to_string(query) | acc])
    after
      0 -> acc
    end
  end

  defp assert_repeatable_read_queries!(min_count) do
    queries = collect_repo_queries!()

    rr_count =
      Enum.count(queries, &String.contains?(&1, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ"))

    assert rr_count >= min_count,
           "expected at least #{min_count} REPEATABLE READ inventory attempts, saw #{rr_count} in #{inspect(queries)}"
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

    %{user: user, instance: instance, worktree_id: worktree_id, task_id: task_id, room: room, request_id: request_id}
  end

  test "production Admission holds drain FOR SHARE and blocks enter_drain until commit; inventory observes admitted run and claim" do
    ctx = admission_fixture()
    parent = self()

    blocker =
      raw_task(fn ->
        Repo.transaction(fn ->
          _ =
            Repo.one!(
              from(t in "tasks",
                where: t.id == type(^ctx.task_id, :binary_id),
                select: t.id,
                lock: "FOR UPDATE"
              )
            )

          send(parent, {:blocker_held, pg_backend_pid()})

          receive do
            :release -> :ok
          after
            5_000 -> Repo.rollback(:timeout)
          end
        end)
      end)

    assert_receive {:blocker_held, blocker_pid}, 5_000

    admission =
      raw_task(fn ->
        send(parent, {:admission_started, pg_backend_pid()})
        result = Admission.admit_next(ctx.room, instance_credential(ctx.instance), %{request_id: ctx.request_id})
        send(parent, {:admission_result, result})
        result
      end)

    assert_receive {:admission_started, admission_pid}, 5_000

    assert wait_for_blocker!(blocker_pid, admission_pid),
           "expected production Admission to acquire drain FOR SHARE before blocking on the task row"

    refute_received {:admission_result, _}

    drain =
      raw_task(fn ->
        send(parent, {:drain_started, pg_backend_pid()})
        result = Cutover.enter_drain(user_credential(ctx.user))
        send(parent, {:drain_result, result})
        result
      end)

    assert_receive {:drain_started, drain_pid}, 5_000

    assert wait_for_blocker!(admission_pid, drain_pid),
           "expected Admission FOR SHARE on cutover_drain_state to block enter_drain FOR UPDATE"

    refute_received {:drain_result, _}
    refute_received {:admission_result, _}

    send(blocker.pid, :release)
    assert {:ok, :ok} = Task.await(blocker, 5_000)
    assert {:ok, admitted} = Task.await(admission, 5_000)
    assert {:ok, %{"state" => "draining"}} = Task.await(drain, 5_000)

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
      raw_task(fn ->
        Repo.transaction(fn ->
          _ = Repo.one!(from(s in "cutover_drain_state", where: s.id == 1, select: s.id, lock: "FOR UPDATE"))
          send(parent, {:blocker_held, pg_backend_pid()})

          receive do
            :release -> :ok
          after
            5_000 -> Repo.rollback(:timeout)
          end
        end)
      end)

    assert_receive {:blocker_held, blocker_pid}, 5_000

    drain_task =
      raw_task(fn ->
        send(parent, {:drain_pid, pg_backend_pid()})
        result = Cutover.enter_drain(user_credential(ctx.user))
        send(parent, {:drain_result, result})
        result
      end)

    assert_receive {:drain_pid, drain_pid}, 5_000
    assert wait_for_blocker!(blocker_pid, drain_pid), "expected enter_drain FOR UPDATE to queue behind blocker"
    refute_received {:drain_result, _}

    admission_task =
      raw_task(fn ->
        send(parent, {:admission_pid, pg_backend_pid()})
        result = Admission.admit_next(ctx.room, instance_credential(ctx.instance), %{request_id: ctx.request_id})
        send(parent, {:admission_result, result})
        result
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
      raw_task(fn ->
        Repo.transaction(fn ->
          _ = Repo.one!(from(s in "cutover_drain_state", where: s.id == 1, select: s.id, lock: "FOR UPDATE"))
          send(parent, {:blocker_held, pg_backend_pid()})

          receive do
            :release -> :ok
          after
            5_000 -> Repo.rollback(:timeout)
          end
        end)
      end)

    assert_receive {:blocker_held, blocker_pid}, 5_000

    drain_task =
      raw_task(fn ->
        send(parent, {:drain_pid, pg_backend_pid()})
        result = Cutover.enter_drain(user_credential(alice))
        send(parent, {:drain_result, result})
        result
      end)

    assert_receive {:drain_pid, drain_pid}, 5_000
    assert wait_for_blocker!(blocker_pid, drain_pid)
    refute_received {:drain_result, _}

    claim_task =
      raw_task(fn ->
        send(parent, {:claim_pid, pg_backend_pid()})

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

  test "active drain persists across a fresh database session, exit restores the guard, and re-entry advances identity" do
    alice = user()
    assert {:ok, first} = Cutover.enter_drain(user_credential(alice))
    drain_id = first["drain_id"]
    epoch = first["drain_epoch"]

    fresh_check = fn ->
      raw_task(fn ->
        {Cutover.drain_status(user_credential(alice)),
         Repo.transaction(fn -> Cutover.verify_not_draining!() end)}
      end)
      |> Task.await(5_000)
    end

    {status, guard} = fresh_check.()
    assert {:ok, %{"state" => "draining", "drain_id" => ^drain_id, "drain_epoch" => ^epoch}} = status
    assert guard == {:error, :cutover_drain_active}

    assert {:ok, exited} = Cutover.exit_drain(user_credential(alice), %{"drain_id" => drain_id})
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

  test "active drain persists across a real Repo supervisor restart and keeps admission and writer claims blocked" do
    alice = user()
    {instance, _token} = instance(alice)
    project_id = project()
    worktree_id = worktree(instance, %{local_worktree_id: @local_id})
    task_id = task(project_id, alice, %{host_instance_id: instance.id, worktree_id: worktree_id})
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

    run_fx = run(instance, alice, room, %{task_id: task_id, target_agent_profile: "codex"})

    assert {:ok, entered} = Cutover.enter_drain(user_credential(alice))
    drain_id = entered["drain_id"]
    drain_epoch = entered["drain_epoch"]

    on_exit(fn ->
      if Process.whereis(SymmetryControl.Repo) == nil do
        case Supervisor.restart_child(SymmetryControl.Supervisor, SymmetryControl.Repo) do
          {:ok, _pid} -> :ok
          {:error, _reason} -> :ok
        end
      end

      _ = Sandbox.mode(Repo, :manual)
    end)

    assert :ok = Supervisor.terminate_child(SymmetryControl.Supervisor, SymmetryControl.Repo)

    assert {:ok, repo_pid} = Supervisor.restart_child(SymmetryControl.Supervisor, SymmetryControl.Repo)
    assert is_pid(repo_pid)
    assert :ok = Sandbox.mode(Repo, :manual)
    raw_checkout!()

    assert {:ok,
            %{
              "state" => "draining",
              "drain_id" => ^drain_id,
              "drain_epoch" => ^drain_epoch
            }} = Cutover.drain_status(user_credential(alice))

    assert {:error, :cutover_drain_active} =
             Admission.admit_next(room, instance_credential(instance), %{request_id: request_id})

    assert {:error, :cutover_drain_active} =
             WriterLock.acquire!(worktree_id, instance_credential(instance), %{
               run_id: run_fx.run_id,
               claim_id: run_fx.claim_id,
               generation: 1,
               runtime_epoch: 0,
               owner_session_id: "session-" <> run_fx.run_id,
               launch_id: "launch-" <> run_fx.run_id,
               receipt_id: "rcpt-" <> run_fx.run_id
             })

    assert {:ok, inventory} = Cutover.inventory(user_credential(alice))
    assert inventory["drain_id"] == drain_id
    assert inventory["drain_epoch"] == drain_epoch
    assert Enum.any?(inventory["residuals"]["active_runs"], &(&1["run_id"] == run_fx.run_id))
  end

  test "inventory runs under REPEATABLE READ and retries 40001 after concurrent drain exit or re-entry" do
    alice = user()
    parent = self()

    handler_id = "cutover-rr-#{System.unique_integer([:positive])}"

    :telemetry.attach(
      handler_id,
      [:symmetry_control, :repo, :query],
      fn _event, _measurements, metadata, _config ->
        send(parent, {:repo_query, metadata[:query]})
      end,
      nil
    )

    on_exit(fn -> :telemetry.detach(handler_id) end)

    assert {:ok, first} = Cutover.enter_drain(user_credential(alice))
    first_id = first["drain_id"]

    exit_locker =
      raw_task(fn ->
        Repo.transaction(fn ->
          _ = Repo.one!(from(s in "cutover_drain_state", where: s.id == 1, select: s.id, lock: "FOR UPDATE"))

          assert {:ok, %{"state" => "inactive"}} =
                   Cutover.exit_drain(user_credential(alice), %{"drain_id" => first_id})

          send(parent, {:exit_uncommitted, pg_backend_pid()})

          receive do
            :commit -> :ok
          after
            5_000 -> Repo.rollback(:timeout)
          end

          :committed
        end)
      end)

    assert_receive {:exit_uncommitted, exit_locker_pid}, 5_000

    inventory_exit =
      raw_task(fn ->
        send(parent, {:inventory_started, :exit, pg_backend_pid()})
        result = Cutover.inventory(user_credential(alice))
        send(parent, {:inventory_result, :exit, result})
        result
      end)

    assert_receive {:inventory_started, :exit, inventory_exit_pid}, 5_000

    assert wait_for_blocker!(exit_locker_pid, inventory_exit_pid),
           "expected inventory RR FOR SHARE to block on the uncommitted drain exit"

    refute_received {:inventory_result, :exit, _}

    send(exit_locker.pid, :commit)
    assert {:ok, :committed} = Task.await(exit_locker, 5_000)
    assert {:error, :cutover_drain_inactive} = Task.await(inventory_exit, 5_000)

    assert_repeatable_read_queries!(2)

    assert {:ok, second} = Cutover.enter_drain(user_credential(alice))
    second_id = second["drain_id"]

    reentry_locker =
      raw_task(fn ->
        Repo.transaction(fn ->
          _ = Repo.one!(from(s in "cutover_drain_state", where: s.id == 1, select: s.id, lock: "FOR UPDATE"))

          assert {:ok, %{"state" => "inactive"}} =
                   Cutover.exit_drain(user_credential(alice), %{"drain_id" => second_id})

          assert {:ok, %{"state" => "draining", "drain_id" => third_id}} =
                   Cutover.enter_drain(user_credential(alice), %{"reason" => "re-entry race"})

          send(parent, {:reentry_uncommitted, pg_backend_pid(), third_id})

          receive do
            :commit -> :ok
          after
            5_000 -> Repo.rollback(:timeout)
          end

          :committed
        end)
      end)

    assert_receive {:reentry_uncommitted, reentry_locker_pid, third_id}, 5_000

    inventory_reentry =
      raw_task(fn ->
        send(parent, {:inventory_started, :reentry, pg_backend_pid()})
        result = Cutover.inventory(user_credential(alice))
        send(parent, {:inventory_result, :reentry, result})
        result
      end)

    assert_receive {:inventory_started, :reentry, inventory_reentry_pid}, 5_000

    assert wait_for_blocker!(reentry_locker_pid, inventory_reentry_pid),
           "expected inventory RR FOR SHARE to block on the uncommitted re-entry"

    refute_received {:inventory_result, :reentry, _}

    send(reentry_locker.pid, :commit)
    assert {:ok, :committed} = Task.await(reentry_locker, 5_000)

    assert {:ok, inventory} = Task.await(inventory_reentry, 5_000)
    assert inventory["drain_id"] == third_id
    assert inventory["drain_epoch"] == second["drain_epoch"] + 1
    assert inventory["control_drained"] == true

    assert_repeatable_read_queries!(2)
  end
end
